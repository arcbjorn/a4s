package control

import (
	"cmp"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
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
	return w.Replicas == 1 && !g.everyNode() && w.Schedule == nil && w.Runtime == nil &&
		!w.HasDurableData() && w.NodeLoss != NodeLossWait && w.Replace != ReplaceStopFirst
}

// current reports whether an allocation is what the goal asks for, where the
// goal allows it to be.
func current(goal Goal, world World, allocation *Allocation) bool {
	node := world.Nodes[allocation.Node]
	return node != nil && allocation.runs(goal.Workload) && nodeAllowed(goal.Constraints, *node)
}

// Current reports whether a replica runs the version of a goal that is asked for now.
func Current(goal Goal, world World, allocation *Allocation) bool {
	return current(goal.Sized(world), world, allocation)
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
// it is updated beside itself. A name in public DNS points at one gateway, which may
// reach no copy on another node, or only over a long way. So an update must not
// wander off to whichever node has more memory free.
func selectNear(goal Goal, world World, reserved map[string]Resources,
	reservedBudget map[string]Budget, occupancy map[string]int) (*Node, error) {

	if goal.updatesBeside() {
		for _, id := range sortedNames(world.Allocations) {
			held := world.Allocations[id]
			if held.Workload != goal.Workload.Name || world.Nodes[held.Node] == nil ||
				checkServedFrom(goal, world, held.Node) != nil {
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

// takesOver returns when the requests move to a stand-in that serves, if that is yet to
// come. An image on trial has to serve for a while first: one that starts, answers, and
// then ends would take the service with it if the copy from before were gone.
func takesOver(goal Goal, world World) (time.Time, bool) {
	now := world.Now()
	own, beside := theCopy(goal, world), standIn(goal, world)
	if !goal.OnTrial() || beside == nil || !beside.ReadyAt(now) ||
		own == nil || !own.ReadyAt(now) || own.Image == goal.Workload.Image {
		return time.Time{}, false
	}
	if node := world.Nodes[own.Node]; node == nil || node.Cordoned {
		return time.Time{}, false
	}
	at := now.Add(min(provenAfter, goal.Update.TrialTime()/2) - beside.ReadyFor(now))
	return at, at.After(now)
}

// provenAfter is how long a stand-in serves at most before it takes over.
const provenAfter = time.Minute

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

// superseded lists the serving copies that get no more requests and no name,
// because they are retired next. Those are the ones that nobody needs any more,
// once as many as the goal asks for are up to date and serve. Until then it is
// one at a time, see outgoing.
//
// The goal can move on while a stand-in has just taken over. Then neither is up to
// date, and one of the two is enough. It is the stand-in that stays: requests go
// to it already, and the copy is what is replaced next. But if only one of them runs
// an image that the goal still wants, or that did not fail before, that one stays.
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
	next := func() map[string]bool {
		if allocation := outgoing(goal, world); allocation != nil {
			return map[string]bool{allocation.ID: true}
		}
		return nil
	}
	desired := desiredReplicas(goal, world)
	if desired < 1 || len(serving) <= desired || goal.everyNode() {
		// On every node, one more than is counted is one on a node that is out of service.
		return next()
	}
	if _, yet := takesOver(goal, world); yet {
		return map[string]bool{standIn(goal, world).ID: true}
	}
	byReplica := func(a, b *Allocation) int { return a.Replica - b.Replica }
	if len(wanted) == 0 && goal.updatesBeside() {
		wanted = []*Allocation{slices.MaxFunc(serving, func(a, b *Allocation) int {
			return cmp.Or(goal.trusts(a.Image)-goal.trusts(b.Image), byReplica(a, b))
		})}
	}
	if len(wanted) < desired {
		return next()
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

// outgoing returns the copy that is replaced next, or nil while none can be
// spared: one that has to leave a node an operator is emptying, or else an
// outdated one. It is the one the agents pick, and it is only one for as long as
// enough others serve: should one of them fail, requests go to this one again.
//
// One that will not be stopped has to keep its requests. That is so for what
// waits for an operator, where a successor could not be started, and while a route moves.
func outgoing(goal Goal, world World) *Allocation {
	if servingAllocations(goal, world)-1 < max(1, disruptionFloor(goal)) || checkRoutesLeft(goal, world) != nil {
		return nil
	}
	next := driftedAllocations(goal, world)
	if _, failed := RollbackTarget(goal, world); failed {
		next = nil
	}
	if id, _ := evacuableAllocation(goal, world); id != "" {
		next = slices.Insert(next, 0, world.Allocations[id])
	}
	for _, allocation := range next {
		node := world.Nodes[allocation.Node]
		if node == nil || !node.Healthy || !allocation.ReadyAt(world.Now()) ||
			checkHeld(goal, world, allocation) != nil {
			continue
		}
		if checkMayDelete(goal, world, allocation) != nil ||
			checkSuccessorFiltered(goal, world, allocation) != nil {
			return nil
		}
		return allocation
	}
	return nil
}

// checkMayDelete refuses to delete a copy with durable data unless an operator
// approved it. A copy of a job is there to end, and the next one finds its volumes.
//
// The server's workload policy can say the same for good about one workload, whose copies
// are then replaced like any other. The end of the workload is not covered by that, and has
// a grant of its own.
func checkMayDelete(goal Goal, world World, allocation *Allocation) error {
	if world.limits != nil {
		grant := world.limits.Workloads.grantFor(goal)
		if goal.leaving() && grant.EndStateful || !goal.leaving() && grant.ReplaceStateful {
			return nil
		}
	}
	if allocation.Stateful && allocation.Slot.IsZero() && !hasApproval(world, goal, "destroy-stateful") {
		return fmt.Errorf("deleting stateful allocation %q requires destroy-stateful approval", allocation.ID)
	}
	return nil
}

// checkSuccessorFiltered reports that what would replace a copy could be started
// nowhere, because no node it fits on enforces the goal's network policy.
func checkSuccessorFiltered(goal Goal, world World, allocation *Allocation) error {
	if goal.Workload.Policy == nil || !hasPlace(goal, world, allocation.Replica) ||
		standIn(goal, world) != nil {
		return nil
	}
	_, err := selectNode(goal, world, nil, nil, nil)
	if unfiltered := (*PolicyUnenforced)(nil); errors.As(err, &unfiltered) {
		return err
	}
	return nil
}

// withoutSuperseded returns the world as those who send requests should see it.
func withoutSuperseded(world World, goals ...Goal) World {
	leaving := make(map[string]bool)
	copies := make(map[string][]*Allocation, len(goals))
	for _, allocation := range world.Allocations {
		copies[allocation.Workload] = append(copies[allocation.Workload], allocation)
	}
	for _, goal := range goals {
		if allStay(goal, world, copies[goal.Workload.Name]) {
			continue
		}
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

// allStay reports whether superseded has nothing to say about a goal, from its copies alone.
// That is how nearly every goal is at any time, and asking about each of them in full would
// look at all copies of all workloads each time.
//
// It holds when no copy is outdated, beyond the count, used up, or on a node that an operator
// is emptying, and no more of them serve than are asked for. Whenever that is not certain,
// the answer is no.
func allStay(goal Goal, world World, copies []*Allocation) bool {
	if goal.Workload.Schedule != nil || len(copies) == 0 {
		return true
	}
	goal, _, _ = CompensatedGoal(goal, world)
	serving, now := 0, world.Now()
	for _, allocation := range copies {
		if node := world.Nodes[allocation.Node]; node == nil || node.Cordoned ||
			!current(goal, world, allocation) || allocation.Exhausted() || !hasPlace(goal, world, allocation.Replica) {
			return false
		}
		if allocation.ReadyAt(now) {
			serving++
		}
	}
	return serving <= desiredReplicas(goal, world)
}

// checkCovered refuses to stop a copy while it is unknown which copies serve, or
// while too few do and a new one is about to.
//
// A measurement runs out when a slow action kept everybody waiting, and the next
// one can fail because the machine is busy. The copy that was serving then looks
// no different from a broken one, so it is measured again first. One that was
// measured and does not serve may still have missed just that one, so it gets as
// long as a measurement is good for, and is not taken away while its successor
// starts. If that never serves, neither would the next.
func checkCovered(goal Goal, world World, allocation *Allocation) error {
	if goal.Workload.Schedule != nil || goal.leaving() {
		return nil
	}
	now := world.Now()
	starting := ""
	for _, id := range sortedNames(world.Allocations) {
		held := world.Allocations[id]
		node := world.Nodes[held.Node]
		if held.Workload != goal.Workload.Name || node == nil || !node.Healthy || held.ReadyAt(now) {
			continue
		}
		if held.Phase == AllocationRunning && held.Ready {
			return fmt.Errorf("%q stays until it is known whether %q serves", allocation.ID, id)
		}
		if id != allocation.ID && starting == "" && held.Phase != AllocationStopped &&
			!held.Exhausted() && current(goal, world, held) {
			starting = id
		}
	}
	others := servingWithout(goal, world, allocation)
	if others >= max(1, disruptionFloor(goal)) {
		return nil
	}
	if starting != "" {
		return fmt.Errorf("%q stays until %q is ready", allocation.ID, starting)
	}
	// What counts is the first failure. Later ones may be recorded as well, and this has
	// to end although it keeps failing.
	if !allocation.Ready && allocation.ReadyExpiresAt.After(now) &&
		(allocation.UnreadySince.IsZero() || now.Sub(allocation.UnreadySince) < DefaultReadinessTTL) {
		return fmt.Errorf("%q stays until it has been asked once more", allocation.ID)
	}
	return nil
}

// checkRoutesLeft refuses to stop any copy while a gateway that a route has left still
// serves it. That one is not told of changes, and sends requests to all it knew.
func checkRoutesLeft(goal Goal, world World) error {
	for _, host := range sortedNames(world.Routes) {
		route := world.Routes[host]
		if route.Workload != goal.Workload.Name || !slices.ContainsFunc(route.Leftover, func(id string) bool {
			return world.Nodes[id] != nil && world.Nodes[id].Healthy
		}) {
			continue
		}
		left := strings.Join(route.Leftover, " and ")
		if route.ReachableAt(world.Now()) && handingOver(goal, world, route) {
			return Pacing{
				Reason: fmt.Sprintf("visitors still come to node %s, which knows the copies that run now", left),
				Until:  route.AnsweredAt.Add(handoverTime),
			}
		}
		return fmt.Errorf("route %q is still served by node %s, which knows the copies that run now", host, left)
	}
	return nil
}

// checkRelieved refuses to stop a copy while others serve and somebody has not
// been told which: a gateway that was not given the current list of copies, or a
// node that still answers with the old one. Requests would go on to the copy that
// is stopped, and perhaps to no other. That is as true of one that has just missed
// a measurement. One that serves has to be left out of that list, too.
//
// A node out of contact is not waited for. Its own copies cannot be stopped either,
// and a request it passes on to one that is gone elsewhere is refused there and goes
// to the next copy it knows.
func checkRelieved(goal Goal, world World, allocation *Allocation) error {
	if goal.leaving() {
		return checkUnrouted(goal, world)
	}
	others := servingWithout(goal, world, allocation)
	if goal.Workload.Schedule != nil || others < 1 {
		return nil
	}
	if err := checkRoutesLeft(goal, world); err != nil {
		return err
	}
	if allocation.ReadyAt(world.Now()) && !superseded(goal, world)[allocation.ID] {
		if err := checkMayDelete(goal, world, allocation); err != nil {
			return err
		}
		if at, yet := takesOver(goal, world); yet {
			return Pacing{Until: at, Reason: fmt.Sprintf(
				"%q keeps serving until the image on trial has served for a while beside it", allocation.ID)}
		}
		return fmt.Errorf("%q is one of the copies that requests go to", allocation.ID)
	}
	answers := func(id string) bool { return world.Nodes[id] != nil && world.Nodes[id].Healthy }
	for _, host := range sortedNames(world.Routes) {
		route := world.Routes[host]
		if route.Workload != goal.Workload.Name {
			continue
		}
		current := snapshotRoute(world, WorkloadPorts([]Goal{goal}), &goal, *route)
		if answers(route.Node) && route.Fingerprint != current.Fingerprint() {
			return fmt.Errorf("the gateway on node %q may still send requests for %q to %q",
				route.Node, host, allocation.ID)
		}
	}
	zones := newZones(world, world.sharing(goal))
	for _, id := range sortedNames(world.Nodes) {
		node := world.Nodes[id]
		if !node.Healthy || node.ResolverMissing || node.ZoneFingerprint == "" {
			continue
		}
		if node.ZoneFingerprint != zones.of(id).Fingerprint() {
			return fmt.Errorf("node %q may still answer with the address of %q", id, allocation.ID)
		}
	}
	return nil
}
