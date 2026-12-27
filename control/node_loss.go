package control

import (
	"fmt"
	"maps"
	"slices"
	"time"
)

// Node loss: what happens to work on a machine that stopped answering.
//
// Silence does not say whether a node is dead or merely cut off, and nothing
// observable from here can. Waiting for certainty means a machine that burned
// down keeps its replicas forever. So a stateless replica is replaced once its
// node has been out of contact for NodeFailureGrace. That the original may still
// be running is not assumed away: the copy is abandoned rather than forgotten,
// and stays in the world until its node returns and can remove it.
//
// Two copies of a stateless replica are an accepted, temporary cost. Two writers
// of the same data are not, so nothing here applies to a workload with durable
// data, however long its node has been gone.

const (
	// NodeLossReplace starts a replacement on another node. It is the default
	// for a workload without durable data.
	NodeLossReplace = "replace"
	// NodeLossWait leaves the replica assigned to its node until that node
	// returns, for work that must never run twice at once.
	NodeLossWait = "wait"
)

// Past these limits an outage says more about this control plane's own network
// than about the nodes, and replacing everything it cannot see would turn a
// broken link into a cluster-wide reshuffle.
const (
	// massOutagePercent is the share of nodes out of contact at which nothing is
	// replaced any more.
	massOutagePercent = 55
	// massOutageMinimum is how many nodes may always be lost before the share is
	// considered, so that a cluster of three can still survive losing two.
	massOutageMinimum = 2
)

// HasDurableData reports whether a workload owns state that lives on its node.
func (w WorkloadSpec) HasDurableData() bool {
	return w.Stateful || len(w.Volumes) > 0 || w.Engine != ""
}

// CopyKey names one node's copy of an allocation. The allocation id alone is
// not enough, because the replacement carries the same one.
func CopyKey(node, allocation string) string { return node + "/" + allocation }

// AbandonedOn lists the allocations whose abandoned copies a node may still hold.
func AbandonedOn(world World, node string) []string {
	var held []string
	for _, left := range world.Abandoned {
		if left.Node == node {
			held = append(held, left.ID)
		}
	}
	slices.Sort(held)
	return held
}

// AbandonedCopies counts the copies that nodes in the inventory may still hold.
func AbandonedCopies(world World) int {
	count := 0
	for _, left := range world.Abandoned {
		if node := world.Nodes[left.Node]; node != nil && !node.Absent {
			count++
		}
	}
	return count
}

// outageElapsed reports whether a node has been out of contact for long enough
// to count as failed. A node declared unhealthy, with no time attached, has no
// outage to wait out.
func outageElapsed(node *Node, now time.Time) bool {
	return node != nil && !node.Healthy &&
		(node.UnhealthySince.IsZero() || now.Sub(node.UnhealthySince) >= NodeFailureGrace)
}

// massOutage reports how many nodes are out of contact, of how many, and whether
// that is too many to be the nodes' own fault.
//
// A node that only history mentions is not counted. The operator removed it, so
// its silence is expected and says nothing about the network.
func massOutage(world World) (down, total int, tooMany bool) {
	for _, node := range world.Nodes {
		if !node.Healthy && node.Absent {
			continue
		}
		total++
		if !node.Healthy {
			down++
		}
	}
	return down, total, down == total ||
		(down > massOutageMinimum && down*100 >= total*massOutagePercent)
}

// checkReplaceable reports why an allocation may not be given up on, or nil if a
// replacement may be started without hearing from its node.
//
// The agent and the kernel share it: the agent to choose and to explain, the
// kernel because the choice is not the agent's to make.
func checkReplaceable(goal Goal, world World, allocation *Allocation) error {
	now := world.Now()
	node := world.Nodes[allocation.Node]
	switch {
	case node == nil:
		return fmt.Errorf("node %q does not exist", allocation.Node)
	case node.Healthy:
		return fmt.Errorf("node %q is answering", allocation.Node)
	case !outageElapsed(node, now):
		return fmt.Errorf("node %q has been out of contact for less than %s", allocation.Node, NodeFailureGrace)
	case !node.Cordoned:
		// The cordon is what keeps new work off the node when it returns, until
		// what it still runs has been dealt with.
		return fmt.Errorf("node %q has to be cordoned first", allocation.Node)
	case allocation.ReadyAt(now):
		return fmt.Errorf("allocation %q was measured as serving and that has not expired", allocation.ID)
	case keepsItsPlace(goal, world, allocation):
		return fmt.Errorf("it belongs to that node")
	case node.Absent && !goal.leaving() && !hasPlace(goal, world, allocation.Replica):
		// The node was taken out of the inventory and nothing replaces the copy, so there is no
		// second writer.
	case allocation.Stateful || len(allocation.Volumes) > 0 || goal.Workload.HasDurableData():
		return fmt.Errorf("its data is on that node, and a second writer could corrupt it")
	case goal.Workload.NodeLoss == NodeLossWait:
		return fmt.Errorf("its goal sets node_loss to %q", NodeLossWait)
	}
	if down, total, tooMany := massOutage(world); down == total {
		return fmt.Errorf("no node is answering")
	} else if tooMany {
		return fmt.Errorf("%d of %d nodes are out of contact, which points at the control plane's own network",
			down, total)
	}
	if err := checkRoomElsewhere(goal, world, allocation); err != nil {
		return fmt.Errorf("a replacement has nowhere to go: %w", err)
	}
	return nil
}

// checkRoomElsewhere reports whether a replacement for an allocation could be
// placed now, with the allocation itself out of the way.
//
// Taking a replica out of service first and finding out afterwards would trade a
// copy that works, or may come back, for one that cannot start.
func checkRoomElsewhere(goal Goal, world World, allocation *Allocation) error {
	desired := desiredReplicas(goal, world)
	if allocation.Replica >= desired || goal.everyNode() || !allocation.Slot.IsZero() && !repeatable(world, allocation) {
		return nil
	}
	without := cloneWorld(world)
	delete(without.Allocations, allocation.ID)
	// Replicas given up on earlier and not replaced yet need room as well, or
	// two of them could both be promised the last place there is.
	unplaced := map[string]bool{allocation.ID: true}
	for _, left := range world.Abandoned {
		if left.Workload == goal.Workload.Name && left.Replica < desired && world.Allocations[left.ID] == nil {
			unplaced[left.ID] = true
		}
	}
	reserved, reservedBudget := make(map[string]Resources), make(map[string]Budget)
	occupancy := DomainOccupancy(without, goal.Workload.Name)
	for range unplaced {
		node, err := selectNode(goal, without, reserved, reservedBudget, occupancy)
		if err != nil {
			return err
		}
		devices, err := without.pickGPUs(goal.Workload, *node)
		if err != nil {
			return err
		}
		without = without.claimingGPUs(node.ID, allocation.ID, goal.Workload.GPU, devices)
		reserved[node.ID] = reserved[node.ID].Add(goal.Workload.Resources)
		if runtime := goal.Workload.Runtime; runtime != nil {
			reservedBudget[node.ID] = reservedBudget[node.ID].Add(runtime.Budget)
		}
		occupancy[node.FailureDomain()]++
	}
	return nil
}

// lostAllocation finds a replica that can be given up on. When there are only
// ones that cannot, it reports why for the first of them, because a goal held
// back by a machine nobody can reach has to say so.
func lostAllocation(goal Goal, world World) (*Allocation, error) {
	now := world.Now()
	var waiting error
	for _, id := range slices.Sorted(maps.Keys(world.Allocations)) {
		allocation := world.Allocations[id]
		node := world.Nodes[allocation.Node]
		if allocation.Workload != goal.Workload.Name || node == nil || node.Healthy || allocation.ReadyAt(now) ||
			keepsItsPlace(goal, world, allocation) {
			continue
		}
		err := checkReplaceable(goal, world, allocation)
		if err == nil {
			return allocation, nil
		}
		if waiting == nil {
			waiting = fmt.Errorf("allocation %q is not being replaced: %w", id, err)
		}
	}
	return nil, waiting
}

// answeringCopies lists this workload's abandoned copies on nodes that are
// answering, in a stable order.
func answeringCopies(goal Goal, world World) []*Allocation {
	var found []*Allocation
	for _, key := range slices.Sorted(maps.Keys(world.Abandoned)) {
		left := world.Abandoned[key]
		if node := world.Nodes[left.Node]; left.Workload == goal.Workload.Name && node != nil && node.Healthy {
			found = append(found, left)
		}
	}
	return found
}

// reclaimableCopy finds a returned copy that nothing replaced while its node
// was away. Taking it back is quicker than starting another.
func reclaimableCopy(goal Goal, world World) *Allocation {
	for _, left := range answeringCopies(goal, world) {
		// A copy of a job was counted as failed when it was given up on.
		if _, replaced := world.Allocations[left.ID]; !replaced && left.Slot.IsZero() &&
			mayReturn(goal, world, left) {
			return left
		}
	}
	return nil
}

// recoveredNode finds a node the control plane cordoned that is back and clean.
func recoveredNode(world World) string {
	for _, id := range slices.Sorted(maps.Keys(world.Nodes)) {
		if node := world.Nodes[id]; node.Cordoned && node.CordonAutomatic && node.Healthy &&
			len(AbandonedOn(world, id)) == 0 {
			return id
		}
	}
	return ""
}

// CleanupAgent removes the copies a returned node still runs after they were
// replaced.
//
// It is separate from the remediation agent, and asked after every other, so
// that a node which came back broken holds up only its own cleanup. An action
// that fails ends the run it was part of, and repairing the goal must not wait
// behind a machine that cannot stop a container.
type CleanupAgent struct{}

func (CleanupAgent) Descriptor() AgentDescriptor {
	return AgentDescriptor{
		ID: "cleanup-agent", Role: "remove abandoned copies from nodes that returned",
		Capabilities: []ActionKind{ActionRemoveAbandoned}, Upkeep: true,
	}
}

func (c CleanupAgent) Propose(goal Goal, world World) (Proposal, error) {
	descriptor := c.Descriptor()
	proposal := Proposal{
		ID: fmt.Sprintf("%s-r%d", descriptor.ID, world.Revision), AgentID: descriptor.ID,
		GoalID: goal.ID, BasedOnRevision: world.Revision,
	}
	var held error
	for _, left := range answeringCopies(goal, world) {
		action := Action{
			ID: "remove-abandoned-" + left.ID, Kind: ActionRemoveAbandoned,
			Target: left.ID, Workload: left.Workload, Node: left.Node,
		}
		// A replacement that is still starting is the normal case here, and
		// proposing only to be refused would put it in the log every round.
		if validateRemoveAbandoned(goal, world, action) != nil {
			continue
		}
		// Nor may one node that keeps failing stand in front of the others.
		if err := world.retries.held(goal.ID, world.Now(), action); err != nil {
			if held == nil {
				held = err
			}
			continue
		}
		proposal.Reasoning = fmt.Sprintf(
			"node %q is back and still runs a copy of %q that is no longer counted", left.Node, left.ID)
		proposal.Actions = []Action{action}
		return proposal, nil
	}
	return proposal, held
}

// abandonedCopy returns the copy an action names, checked against its goal.
func abandonedCopy(goal Goal, world World, action Action) (*Allocation, error) {
	left, ok := world.Abandoned[CopyKey(action.Node, action.Target)]
	if !ok {
		return nil, fmt.Errorf("node %q holds no abandoned copy of %q", action.Node, action.Target)
	}
	if left.Workload != goal.Workload.Name || action.Workload != left.Workload {
		return nil, fmt.Errorf("the copy of %q on node %q belongs to workload %q, not to goal %q",
			action.Target, action.Node, left.Workload, goal.ID)
	}
	if node := world.Nodes[action.Node]; node == nil || !node.Healthy {
		return nil, fmt.Errorf("node %q is not answering", action.Node)
	}
	return left, nil
}

// validateAbandonAllocation authorizes giving up on a replica whose node is lost.
func validateAbandonAllocation(goal Goal, world World, action Action) error {
	allocation, ok := world.Allocations[action.Target]
	if !ok {
		return fmt.Errorf("allocation %q does not exist", action.Target)
	}
	if action.Workload != allocation.Workload {
		return fmt.Errorf("workload differs from allocation")
	}
	if err := checkReplaceable(goal, world, allocation); err != nil {
		return fmt.Errorf("allocation %q may not be replaced: %w", action.Target, err)
	}
	return nil
}

// validateReclaimAllocation authorizes taking a returned node's copy back into
// service. It is refused while a replacement exists, because the two share an id
// and the world can only count one of them.
func validateReclaimAllocation(goal Goal, world World, action Action) error {
	left, err := abandonedCopy(goal, world, action)
	if err != nil {
		return err
	}
	if replacement, ok := world.Allocations[action.Target]; ok {
		return fmt.Errorf("allocation %q was already replaced on node %q", action.Target, replacement.Node)
	}
	if !mayReturn(goal, world, left) {
		return fmt.Errorf("replica index %d is outside goal, or node %q has another copy", left.Replica, left.Node)
	}
	if !left.Slot.IsZero() {
		return fmt.Errorf("the copy of job %q was counted as failed and cannot be taken back", left.Workload)
	}
	return nil
}

// validateRemoveAbandoned authorizes destroying an abandoned copy.
//
// Until its replacement is measured as serving, the copy may be the only one
// that works.
func validateRemoveAbandoned(goal Goal, world World, action Action) error {
	left, err := abandonedCopy(goal, world, action)
	if err != nil {
		return err
	}
	// A job was given up on as a failed attempt, and serves nobody.
	if !left.Slot.IsZero() {
		return nil
	}
	if goal.everyNode() && world.Allocations[action.Target] == nil && mayReturn(goal, world, left) {
		return fmt.Errorf("%q can be taken back, because nothing replaced it", action.Target)
	}
	// One with data was given up on because nothing would take its place, and nobody has
	// agreed to its end yet.
	if err := checkMayDelete(goal, world, left); err != nil {
		return err
	}
	if goal.everyNode() || !hasPlace(goal, world, left.Replica) {
		return nil
	}
	if replacement := world.Allocations[action.Target]; replacement == nil || !replacement.ReadyAt(world.Now()) {
		return fmt.Errorf("the replacement for %q is not serving yet", action.Target)
	}
	return nil
}

// abandonAllocation stops counting a replica and remembers the copy its node may
// still run.
//
// The node's capacity stays accounted for. The copy may still be using it, and
// if the node is really gone the number does not matter.
func abandonAllocation(world *World, node, id string, at time.Time) error {
	allocation, ok := world.Allocations[id]
	if !ok {
		return fmt.Errorf("allocation %q does not exist", id)
	}
	if allocation.Node != node {
		return fmt.Errorf("allocation %q is on node %q, not %q", id, allocation.Node, node)
	}
	left := cloneAllocation(allocation)
	left.Ready, left.ReadySince, left.ReadyExpiresAt = false, time.Time{}, time.Time{}
	if world.Abandoned == nil {
		world.Abandoned = make(map[string]*Allocation)
	}
	world.Abandoned[CopyKey(node, id)] = left
	delete(world.Allocations, id)
	// Whether a job got as far as finishing is on a machine nobody can ask. The
	// attempt counts as failed, so repeating it is up to the job's retries.
	if !allocation.Slot.IsZero() && allocation.Phase != AllocationStopped {
		copyEnded(world, allocation, fmt.Sprintf("node %q stopped answering", node), at)
	}
	return nil
}

// reclaimAllocation makes an abandoned copy an ordinary replica again. It is not
// ready until it is measured.
func reclaimAllocation(world *World, node, id string) error {
	left, ok := world.Abandoned[CopyKey(node, id)]
	if !ok {
		return fmt.Errorf("node %q holds no abandoned copy of %q", node, id)
	}
	if _, taken := world.Allocations[id]; taken {
		return fmt.Errorf("allocation %q already exists", id)
	}
	world.Allocations[id] = left
	delete(world.Abandoned, CopyKey(node, id))
	return nil
}

// removeAbandoned forgets a copy its node has destroyed. Forgetting one twice is
// the expected result of replaying a removal.
func removeAbandoned(world *World, node, id string) {
	left, ok := world.Abandoned[CopyKey(node, id)]
	if !ok {
		return
	}
	if holder, ok := world.Nodes[node]; ok {
		holder.Used = holder.Used.Subtract(left.Resources)
		holder.BudgetUsed = holder.BudgetUsed.Subtract(left.Budget)
	}
	delete(world.Abandoned, CopyKey(node, id))
}

// validateNodeLoss checks what a goal asks for when its node is lost.
func validateNodeLoss(w WorkloadSpec) error {
	switch w.NodeLoss {
	case "", NodeLossWait:
		return nil
	case NodeLossReplace:
		if w.HasDurableData() {
			return fmt.Errorf("node_loss cannot be %q for a workload with durable data: "+
				"the data is on the lost node, and a second writer could corrupt it", NodeLossReplace)
		}
		return nil
	default:
		return fmt.Errorf("node_loss must be %q or %q", NodeLossReplace, NodeLossWait)
	}
}
