package control

import (
	"fmt"
	"slices"
)

// Updating a service that has one copy.
//
// Such a service has no other copy to answer while one is replaced, so stopping
// it first means nobody is served until the new one is ready, and for good if
// the new one never is. Instead the new version is started beside it as a
// stand-in, under the first id the replica count does not use. Requests move to
// the stand-in once it is ready, the copy itself is replaced as in any other
// rollout, and the stand-in goes when that one is ready.
//
// The service is always the same allocation that way. Everything keyed by the id
// of a replica, such as its backoff and what a lost node still runs, means what
// it meant before, and losing a stand-in never loses anything else.

// updatesBeside reports whether a workload is updated through a stand-in. One
// with durable data has a single writer, and node_loss "wait" is how a goal says
// that its work must never run twice at once.
func (g Goal) updatesBeside() bool {
	w := g.Workload
	return w.Replicas == 1 && w.Schedule == nil && w.Runtime == nil &&
		!w.HasDurableData() && w.NodeLoss != NodeLossWait
}

// current reports whether an allocation is what the goal asks for, where the
// goal allows it to be.
func current(goal Goal, world World, allocation *Allocation) bool {
	node := world.Nodes[allocation.Node]
	return node != nil && allocation.runs(goal.Workload) && nodeAllowed(goal.Constraints, *node)
}

// theCopy returns the allocation that is the service, or nil while there is
// none.
func theCopy(goal Goal, world World) *Allocation {
	return world.Allocations[AllocationID(goal.Workload.Name, 0)]
}

// standIn returns the stand-in that covers for the copy, or nil. It is one only
// for as long as the copy is not both up to date and serving. After that, or once
// the goal has moved on to another version, it is one copy too many.
func standIn(goal Goal, world World) *Allocation {
	if !goal.updatesBeside() {
		return nil
	}
	beside := world.Allocations[AllocationID(goal.Workload.Name, goal.Workload.Replicas)]
	if beside == nil || !current(goal, world, beside) {
		return nil
	}
	if own := theCopy(goal, world); own != nil && current(goal, world, own) && own.ReadyAt(world.Now()) {
		return nil
	}
	return beside
}

// needsStandIn reports whether the copy is outdated and still running, with
// nothing else there to take over from it.
func needsStandIn(goal Goal, world World) bool {
	own := theCopy(goal, world)
	if !goal.updatesBeside() || own == nil || own.Phase != AllocationRunning || current(goal, world, own) {
		return false
	}
	for _, allocation := range world.Allocations {
		if allocation.Workload == goal.Workload.Name && allocation.ID != own.ID {
			return false
		}
	}
	return true
}

// standInNode picks the node a stand-in would run on, or says why there is none.
func standInNode(goal Goal, world World) (*Node, error) {
	if limits := world.limits; limits != nil {
		if err := limits.checkCeilings(world, ClusterCommitment{
			Allocations: 1, Resources: goal.Workload.Resources,
		}); err != nil {
			return nil, err
		}
	}
	return selectNear(goal, world, nil, nil, DomainOccupancy(world, goal.Workload.Name))
}

// selectNear is selectNode, preferring a node that already runs the workload if
// it is updated beside itself. A gateway serves only the copies on its own node,
// and a name in public DNS points at one gateway, so an update must not wander
// off to whichever node has more memory free.
func selectNear(goal Goal, world World, reserved map[string]Resources,
	reservedBudget map[string]Budget, occupancy map[string]int) (*Node, error) {

	if goal.updatesBeside() {
		for _, id := range sortedNames(world.Allocations) {
			held := world.Allocations[id]
			if held.Workload != goal.Workload.Name || world.Nodes[held.Node] == nil {
				continue
			}
			near := world
			near.Nodes = map[string]*Node{held.Node: world.Nodes[held.Node]}
			if node, err := selectNode(goal, near, reserved, reservedBudget, occupancy); err == nil {
				return node, nil
			}
		}
	}
	return selectNode(goal, world, reserved, reservedBudget, occupancy)
}

// checkFitsInstead reports why a new copy could not be placed even with this one
// gone.
func checkFitsInstead(goal Goal, world World, allocation *Allocation) error {
	without := cloneWorld(world)
	delete(without.Allocations, allocation.ID)
	if node := without.Nodes[allocation.Node]; node != nil {
		node.Used = node.Used.Subtract(allocation.Resources)
	}
	_, err := selectNode(goal, without, nil, nil, DomainOccupancy(without, goal.Workload.Name))
	return err
}

// checkLastCopy refuses to stop the only copy that serves while a stand-in is
// there, or could be. Where none fits, stopping first is the only way to update
// at all. Emptying a cordoned node is not an update and is left alone.
func checkLastCopy(goal Goal, world World, allocation *Allocation) error {
	if !goal.updatesBeside() || !allocation.ReadyAt(world.Now()) || servingAllocations(goal, world) > 1 {
		return nil
	}
	if node := world.Nodes[allocation.Node]; node == nil || node.Cordoned {
		return nil
	}
	for _, id := range sortedNames(world.Allocations) {
		if next := world.Allocations[id]; next != allocation && current(goal, world, next) {
			return fmt.Errorf("%q keeps serving until %q is ready", allocation.ID, id)
		}
	}
	if _, err := standInNode(goal, world); err == nil {
		return fmt.Errorf("%q keeps serving until a new copy runs beside it", allocation.ID)
	}
	return nil
}

// superseded lists the serving copies that nobody needs any more, because as many
// as the goal asks for are up to date and serve. They get no more requests and no
// name, and are then retired.
//
// The goal can move on while a stand-in has just taken over. Then neither is up to
// date, and one of the two is enough. It is the stand-in that stays: requests go
// to it already, and the copy is what is replaced next.
func superseded(goal Goal, world World) map[string]bool {
	if goal.Workload.Schedule != nil {
		return nil
	}
	// Shared names are rendered for every goal as it was accepted. One that is
	// being rolled back means another image.
	goal, _, _ = CompensatedGoal(goal, world)
	now := world.Now()
	var serving, wanted []*Allocation
	for _, id := range sortedNames(world.Allocations) {
		allocation := world.Allocations[id]
		if allocation.Workload != goal.Workload.Name || !allocation.ReadyAt(now) {
			continue
		}
		serving = append(serving, allocation)
		if current(goal, world, allocation) && !allocation.Draining && !allocation.Exhausted() {
			wanted = append(wanted, allocation)
		}
	}
	desired := desiredReplicas(goal, world)
	if desired < 1 || len(serving) <= desired {
		return nil
	}
	byReplica := func(a, b *Allocation) int { return a.Replica - b.Replica }
	if len(wanted) == 0 && goal.updatesBeside() {
		wanted = []*Allocation{slices.MaxFunc(serving, byReplica)}
	}
	if len(wanted) < desired {
		return nil
	}
	// The replicas themselves come before a stand-in, or a copy beyond the count.
	slices.SortStableFunc(wanted, byReplica)
	kept := make(map[string]bool, desired)
	for _, allocation := range wanted[:desired] {
		kept[allocation.ID] = true
	}
	leaving := make(map[string]bool)
	for _, allocation := range serving {
		if !kept[allocation.ID] {
			leaving[allocation.ID] = true
		}
	}
	return leaving
}

// withoutSuperseded returns the world as those who send requests should see it.
func withoutSuperseded(world World, goals ...Goal) World {
	leaving := make(map[string]bool)
	for _, goal := range goals {
		for id := range superseded(goal, world) {
			leaving[id] = true
		}
	}
	if len(leaving) == 0 {
		return world
	}
	kept := make(map[string]*Allocation, len(world.Allocations))
	for id, allocation := range world.Allocations {
		if !leaving[id] {
			kept[id] = allocation
		}
	}
	world.Allocations = kept
	return world
}

// checkRelieved refuses to stop a superseded copy that is still being sent
// requests: by a gateway that was not given the new list of copies, or through a
// name some node still answers with the old one.
//
// A node out of contact is not waited for. Its gateway forwards only to its own
// copies, and those cannot be stopped either.
func checkRelieved(goal Goal, world World, allocation *Allocation) error {
	if !superseded(goal, world)[allocation.ID] {
		return nil
	}
	answers := func(id string) bool { return world.Nodes[id] != nil && world.Nodes[id].Healthy }
	for _, host := range sortedNames(world.Routes) {
		route := world.Routes[host]
		if route.Workload != goal.Workload.Name {
			continue
		}
		if slices.ContainsFunc(route.Leftover, answers) {
			return fmt.Errorf("%q is still served for %q by a gateway the route has left", allocation.ID, host)
		}
		now := snapshotRoute(world, WorkloadPorts([]Goal{goal}), &goal, *route)
		if answers(route.Node) && route.Fingerprint != now.Fingerprint() {
			return fmt.Errorf("the gateway on node %q may still send requests for %q to %q",
				route.Node, host, allocation.ID)
		}
	}
	for _, id := range sortedNames(world.Nodes) {
		node := world.Nodes[id]
		if !node.Healthy || node.ResolverMissing || node.ZoneFingerprint == "" {
			continue
		}
		if node.ZoneFingerprint != nodeZone(goal, world, id).Fingerprint() {
			return fmt.Errorf("node %q may still answer with the address of %q", id, allocation.ID)
		}
	}
	return nil
}
