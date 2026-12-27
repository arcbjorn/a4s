package control

import (
	"cmp"
	"fmt"
	"slices"
	"strconv"
	"strings"
)

// Replicas that differ from each other.
//
// Most services have copies of which one is as good as the other. Two kinds of workload do not:
// one that runs on every node, where each copy belongs to its node, and one whose copies keep
// data, where each has volumes of its own. The number of a copy is what tells them apart. It is
// in the name of the allocation, so everything keyed by that, such as a backoff or what a lost
// node still runs, belongs to this copy alone.
//
// Which number belongs to which node, and which volume to which number, is worked out from the
// world by the functions here. The agent and the kernel both call them, so neither has to believe
// the other.

// StartOrderByReplica starts a replica for the first time once those before it are ready.
const StartOrderByReplica = "by_replica"

// everyNode reports whether a workload has one copy on each node it is allowed on.
func (g Goal) everyNode() bool {
	return g.Workload.Placement != nil && g.Workload.Placement.EveryNode
}

// sized returns the goal with the number of copies it wants now, if that depends on the nodes.
//
// A node that does not answer, or that is taken out of service, is not counted. Its copy stays
// where it is and is no reason to hold back what happens on the others. That the node is gone is
// said about the node. There is always one copy to wait for, because a goal without any is one
// that leaves.
func (g Goal) sized(world World) Goal {
	if g.everyNode() && !g.leaving() {
		g.Workload.Replicas = 0
		for _, node := range world.Nodes {
			if node.Schedulable() && nodeAllowed(g.Constraints, *node) {
				g.Workload.Replicas++
			}
		}
		g.Workload.Replicas = max(1, g.Workload.Replicas)
	}
	return g
}

// Sized returns the goal as the agents and the kernel work with it in this world, see Effective.
func (g Goal) Sized(world World) Goal { return g.Effective().sized(world) }

// NodesFor lists the nodes that a goal is allowed on, whatever state they are in.
func NodesFor(goal Goal, world World) []string {
	var nodes []string
	for _, id := range sortedNames(world.Nodes) {
		if node := world.Nodes[id]; !node.Absent && nodeAllowed(goal.Constraints, *node) {
			nodes = append(nodes, id)
		}
	}
	return nodes
}

// keepsItsPlace reports whether a copy belongs to the node it is on for as long as the goal
// allows that node, whatever state the node is in.
func keepsItsPlace(goal Goal, world World, allocation *Allocation) bool {
	node := world.Nodes[allocation.Node]
	if !goal.everyNode() || goal.leaving() || node == nil || node.Absent || !nodeAllowed(goal.Constraints, *node) {
		return false
	}
	// A goal that had several copies before can have two on one node. The first that has not
	// stopped stays.
	for _, other := range world.Allocations {
		if other.Workload != allocation.Workload || other.Node != allocation.Node || other.ID == allocation.ID {
			continue
		}
		if stopped := allocation.Phase == AllocationStopped; stopped == (other.Phase == AllocationStopped) && other.Replica < allocation.Replica ||
			stopped && other.Phase != AllocationStopped {
			return false
		}
	}
	return true
}

// counts reports whether a copy is one of those that the goal wants now. On every node, one that is
// out of service has a copy that nobody asks for, see sized.
func counts(goal Goal, world World, allocation *Allocation) bool {
	return !goal.everyNode() || world.Nodes[allocation.Node].Schedulable() && keepsItsPlace(goal, world, allocation)
}

// servingWithout counts the copies that serve once one of them is gone.
func servingWithout(goal Goal, world World, allocation *Allocation) int {
	serving := servingAllocations(goal, world)
	if allocation.ReadyAt(world.Now()) && counts(goal, world, allocation) {
		serving--
	}
	return serving
}

// mayReturn reports whether a copy that was given up on can be counted on again. On every node that
// is so as long as no other one is there. The node may still be out of service because of this copy.
func mayReturn(goal Goal, world World, left *Allocation) bool {
	if !goal.everyNode() {
		return hasPlace(goal, world, left.Replica)
	}
	node := world.Nodes[left.Node]
	if goal.leaving() || node == nil || node.Absent || !nodeAllowed(goal.Constraints, *node) {
		return false
	}
	for _, held := range world.Allocations {
		if held.Workload == left.Workload && held.Node == left.Node {
			return false
		}
	}
	return true
}

// hasPlace reports whether the goal wants a copy with this number.
func hasPlace(goal Goal, world World, replica int) bool {
	if !goal.everyNode() {
		return replica < authorizedReplicas(goal, world)
	}
	if held := world.Allocations[AllocationID(goal.Workload.Name, replica)]; held != nil {
		return keepsItsPlace(goal, world, held)
	}
	for _, free := range placesByNode(goal, world) {
		if free == replica {
			return true
		}
	}
	return false
}

// placesByNode returns the number of the copy that each node without one is to have, for a
// workload that runs on every node.
//
// A node gets the number whose volumes it holds, so that a copy finds its data again. Otherwise
// it is the lowest one that nobody has and that has no data anywhere. Starting one copy does not
// change what the others are called.
func placesByNode(goal Goal, world World) map[string]int {
	if !goal.everyNode() || goal.leaving() {
		return nil
	}
	served, taken := make(map[string]bool), make(map[int]bool)
	for _, allocation := range world.Allocations {
		if allocation.Workload == goal.Workload.Name {
			served[allocation.Node], taken[allocation.Replica] = true, true
		}
	}
	// The data of a copy that is not there now, by the node that has it.
	kept := make(map[string]int)
	for _, name := range sortedNames(world.Volumes) {
		for _, ref := range goal.Workload.Volumes {
			replica, own := ref.replica(name)
			if !own || taken[replica] {
				continue
			}
			taken[replica] = true
			if home := world.Volumes[name].Node; !served[home] {
				if _, already := kept[home]; !already {
					kept[home] = replica
				}
			}
		}
	}
	places, next := make(map[string]int), 0
	for _, id := range sortedNames(world.Nodes) {
		node := world.Nodes[id]
		if served[id] || !node.Schedulable() || !nodeAllowed(goal.Constraints, *node) {
			continue
		}
		if replica, already := kept[id]; already {
			places[id] = replica
			continue
		}
		for taken[next] {
			next++
		}
		places[id], taken[next] = next, true
	}
	return places
}

// replicaNumbers lists the copies that a service wants now, by number.
func replicaNumbers(goal Goal, world World) []int {
	if !goal.everyNode() {
		numbers := make([]int, max(0, desiredReplicas(goal, world)))
		for i := range numbers {
			numbers[i] = i
		}
		return numbers
	}
	var numbers []int
	for _, allocation := range world.Allocations {
		if allocation.Workload == goal.Workload.Name && keepsItsPlace(goal, world, allocation) {
			numbers = append(numbers, allocation.Replica)
		}
	}
	for _, free := range placesByNode(goal, world) {
		numbers = append(numbers, free)
	}
	slices.Sort(numbers)
	return numbers
}

// checkTurn says what a replica waits for that starts for the first time. One that has data has
// been there before, and holding it back because another one is broken would only make it two.
func checkTurn(goal Goal, world World, replica int) error {
	if goal.Workload.StartOrder != StartOrderByReplica || slices.ContainsFunc(goal.Workload.volumesOf(replica),
		func(ref VolumeRef) bool { return !ref.Shared && world.Volumes[ref.Name] != nil }) {
		return nil
	}
	for before := range replica {
		id := AllocationID(goal.Workload.Name, before)
		if held := world.Allocations[id]; held == nil || !held.ReadyAt(world.Now()) {
			return fmt.Errorf("replica %d starts once %q is ready", replica, id)
		}
	}
	return nil
}

// checkPlace refuses a copy on another node than the one its number belongs to.
func checkPlace(goal Goal, world World, action Action) error {
	if !goal.everyNode() {
		return nil
	}
	if wanted, open := placesByNode(goal, world)[action.Node]; !open || wanted != action.Replica {
		return fmt.Errorf("replica %d of workload %q does not belong on node %q", action.Replica, goal.Workload.Name, action.Node)
	}
	return nil
}

// ---- volumes

// Volume is the name of the volume that a copy has of this one. The first copy has it under the
// name in the goal. So a workload that had one copy keeps its data when it gets more of them, and
// when it goes back to one.
func (r VolumeRef) Volume(replica int) string {
	if !r.Each || replica == 0 {
		return r.Name
	}
	return r.Name + "-" + strconv.Itoa(replica)
}

// replica tells which copy a volume of this name belongs to, if it is one that the goal means.
func (r VolumeRef) replica(volume string) (int, bool) {
	if r.Shared {
		return 0, false
	}
	if volume == r.Name {
		return 0, true
	}
	number, numbered := strings.CutPrefix(volume, r.Name+"-")
	if !r.Each || !numbered {
		return 0, false
	}
	replica, err := strconv.Atoi(number)
	// Only as it is written here, or two names would lead to one copy.
	return replica, err == nil && replica > 0 && strconv.Itoa(replica) == number
}

// Declared is the name of the volume in the goal, which is also what containers mount it by.
func (r VolumeRef) Declared() string { return cmp.Or(r.As, r.Name) }

// of returns the reference as one copy has it.
func (r VolumeRef) of(replica int) VolumeRef {
	if name := r.Volume(replica); name != r.Name {
		r.Name, r.As = name, r.Name
	}
	r.Each = false
	return r
}

// volumesOf lists the volumes of one copy.
func (w WorkloadSpec) volumesOf(replica int) []VolumeRef {
	if !slices.ContainsFunc(w.Volumes, func(ref VolumeRef) bool { return ref.Each }) {
		return w.Volumes
	}
	refs := make([]VolumeRef, len(w.Volumes))
	for i, ref := range w.Volumes {
		refs[i] = ref.of(replica)
	}
	return refs
}

// ownVolumes reports whether each copy has volumes of its own.
func (w WorkloadSpec) ownVolumes() bool {
	return slices.ContainsFunc(w.Volumes, func(ref VolumeRef) bool { return ref.Each })
}

// replicaTitle is what a message calls the owner of a volume.
func (w WorkloadSpec) replicaTitle(replica int) string {
	if !w.ownVolumes() {
		return w.Name
	}
	return AllocationID(w.Name, replica)
}

// existingVolumes lists the volumes there are of a goal, those of all its copies, and those that
// it only reads.
func existingVolumes(goal Goal, world World) []string {
	var names []string
	for _, ref := range goal.Workload.Volumes {
		if !ref.Each {
			if world.Volumes[ref.Name] != nil {
				names = append(names, ref.Name)
			}
			continue
		}
		for _, name := range sortedNames(world.Volumes) {
			if _, own := ref.replica(name); own {
				names = append(names, name)
			}
		}
	}
	return names
}

// sameVolume reports whether two goals mean one volume. With one for each copy, the names they
// can have count, and not only those there are now.
func sameVolume(a, b VolumeRef) bool {
	_, ofA := a.replica(b.Name)
	_, ofB := b.replica(a.Name)
	return !a.Shared && !b.Shared && (ofA || ofB)
}

// held remembers who has written to a volume.
func (v *Volume) held(workload string) {
	if !slices.Contains(v.Held, workload) {
		v.Held = append(slices.Clone(v.Held), workload)
	}
}

// checkFamily refuses a volume with the data of somebody else for a replica. The goal names only the
// first one, and the others follow from that. So another one counts only if whoever wrote to it
// also wrote to the first, as after a workload got another name.
func checkFamily(goal Goal, world World, replica int) error {
	for _, ref := range goal.Workload.volumesOf(replica) {
		volume, first := world.Volumes[ref.Name], world.Volumes[ref.As]
		if ref.As == "" || volume == nil || len(volume.Held) == 0 || slices.Contains(volume.Held, goal.Workload.Name) {
			continue
		}
		if first == nil || !slices.ContainsFunc(volume.Held, func(workload string) bool { return slices.Contains(first.Held, workload) }) {
			return fmt.Errorf("volume %q, which replica %d would get, has the data of workload %q; choose another name than %q",
				ref.Name, replica, volume.Held[len(volume.Held)-1], ref.As)
		}
	}
	return nil
}

// names reports whether a name is one that a service gives to a single replica.
func (s ServiceAlias) names(workload, name string) bool {
	label, below := strings.CutSuffix(name, "."+s.Name)
	if s.Replicas == "" || !below {
		return false
	}
	return slices.ContainsFunc([]string{s.Replicas, workload}, func(base string) bool {
		_, _, ok := SplitReplicaName(label + "." + base)
		return ok
	})
}

// maxNames is how many names a workload can have that it shares with others.
const maxNames = 16

// validateNames checks the names that a workload shares with others.
func validateNames(w WorkloadSpec) error {
	if len(w.Names) > maxNames {
		return fmt.Errorf("a workload has at most %d names", maxNames)
	}
	for index, name := range w.Names {
		if len(name) > 253 || !domainPattern.MatchString(name) || !strings.HasSuffix(name, "."+ClusterDomain) {
			return fmt.Errorf("name %q must be below %s", name, ClusterDomain)
		}
		if slices.Contains(w.Names[:index], name) || slices.ContainsFunc(w.Services, func(own ServiceAlias) bool {
			return own.Name == name || own.names(w.Name, name)
		}) {
			return fmt.Errorf("the workload has the name %q twice", name)
		}
	}
	return nil
}

// sharedServices lists what the names lead to that workloads share.
func sharedServices(directory map[string]Service, goals []Goal) map[string]Service {
	shared := make(map[string]Service)
	for _, goal := range goals {
		for _, name := range goal.Workload.Names {
			service := shared[name]
			service.Name = name
			service.Endpoints = append(service.Endpoints, directory[goal.Workload.Name].Endpoints...)
			shared[name] = service
		}
	}
	return shared
}

// validateReplicas checks what is about copies that differ from each other.
func validateReplicas(w WorkloadSpec) error {
	every := w.Placement != nil && w.Placement.EveryNode
	switch {
	case w.StartOrder != "" && w.StartOrder != StartOrderByReplica:
		return fmt.Errorf("start_order must be %q or left out, not %q", StartOrderByReplica, w.StartOrder)
	case w.StartOrder != "" && (!w.ownVolumes() || every):
		return fmt.Errorf("start_order is for a workload with a volume for each replica, and not one on every node")
	case !every:
		return nil
	case w.Replicas != 1:
		return fmt.Errorf("a workload on every node has one replica on each; set replicas to 1")
	case w.Placement.MaxPerDomain != 0:
		return fmt.Errorf("a workload on every node cannot have max_per_domain")
	case w.Schedule != nil || w.Runtime != nil || w.Engine != "":
		return fmt.Errorf("every_node is for a service, and not for a job, an agent runtime or a database engine")
	case w.NodeLoss == NodeLossReplace:
		return fmt.Errorf("a replica on every node belongs to its node, so node_loss cannot be %q", NodeLossReplace)
	case w.Replace == ReplaceStartFirst:
		return fmt.Errorf("a node has one replica of a workload on every node, so replace cannot be %q", ReplaceStartFirst)
	}
	return nil
}

// ---- names

// ReplicaName is the name under which one copy is reached, below the one of its workload.
func ReplicaName(workload string, replica int) string {
	return AllocationID(workload, replica) + "." + workload
}

// SplitReplicaName returns the workload and the allocation that a name leads to. The allocation is
// empty for the name of a whole workload.
func SplitReplicaName(name string) (workload, allocation string, ok bool) {
	allocation, workload, both := strings.Cut(name, ".")
	if !both {
		return name, "", name != ""
	}
	number, own := strings.CutPrefix(allocation, workload+"-")
	if replica, err := strconv.Atoi(number); !own || err != nil || replica < 0 || strconv.Itoa(replica) != number {
		return "", "", false
	}
	return workload, allocation, true
}

// replicaServices lists the copies that have a name of their own: those that keep data. One has it
// for as long as it runs, ready or not. Copies that form a cluster have to find each other before
// any of them is ready.
func replicaServices(world World, goals []Goal, ports map[string]int) map[string]Service {
	own := make(map[string]bool)
	for _, goal := range goals {
		if goal.Workload.ownVolumes() {
			own[goal.Workload.Name] = true
		}
	}
	if len(own) == 0 {
		return nil
	}
	services := make(map[string]Service)
	for _, allocation := range world.Allocations {
		port := ports[allocation.Workload]
		if !own[allocation.Workload] || allocation.Phase != AllocationRunning || allocation.Address == "" || port <= 0 {
			continue
		}
		name := ReplicaName(allocation.Workload, allocation.Replica)
		services[name] = Service{Name: name, Endpoints: []Endpoint{{
			Allocation: allocation.ID, Node: allocation.Node, Address: allocation.Address, Port: allocation.servedPort(port),
		}}}
	}
	return services
}
