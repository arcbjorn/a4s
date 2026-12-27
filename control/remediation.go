package control

import (
	"fmt"
	"maps"
	"slices"
	"sort"
)

// The loop that closes: acting on what diagnosis already saw.
//
// Until now a4s could observe that a goal was stuck and explain why, and then
// wait. LogDiagnoser writes prose; nothing acts on it. On a cluster with an
// operator that is the correct division of labour, because the operator is the
// thing that acts. Without one, an allocation that fails leaves its record in
// the world, placement refuses to recreate a replica whose id is still taken,
// and the goal stays stuck on a failure the cluster diagnosed correctly and had
// the authority to repair.
//
// The agent below is the smallest thing that closes that loop, and it is
// deliberately conservative about how. Remediation that guesses is worse than
// remediation that stops, because a wrong repair is applied at machine speed to
// every instance of the same symptom.

// MaxRemediationAttempts bounds how many times a target may be repaired before
// the agent stops trying.
//
// Past this, repeating the repair is not going to work: the same placement has
// failed this many times, and continuing would spend disruption budget and node
// capacity to reach the same state. Stopping is what escalates to a human, since
// a goal that stays unconverged is what an operator is alerted on.
const MaxRemediationAttempts = 3

// RemediationAgent repairs what the cluster has observed to be broken.
//
// Its capability set is the argument for why it is safe to run unattended. It
// may take things out of service and it may remove allocations, but it cannot
// create or start one: replacement is placement's job. Repair and replacement
// stay in separate capability sets, so a remediation loop that went wrong can
// subtract capacity but can never conjure it, and every replacement it causes
// still passes through placement's constraints, the spread ceiling, and the
// backoff that paces retries.
type RemediationAgent struct{}

func (RemediationAgent) Descriptor() AgentDescriptor {
	return AgentDescriptor{
		ID:   "remediation-agent",
		Role: "follow failed nodes out of service and back, and retire allocations that cannot recover",
		Capabilities: []ActionKind{
			ActionCordonNode, ActionUncordonNode, ActionAbandonAllocation, ActionReclaimAllocation,
			ActionStopAllocation, ActionDetachVolume, ActionDeleteAllocation, ActionRestartAllocation,
		},
		Upkeep: true,
	}
}

// Propose walks a fixed ladder, cheapest and most reversible first, and stops at
// the first rung that has work.
//
// One rung per proposal is the point rather than a limitation. Each step is
// authorized against the world it was proposed for, executed, and observed
// before the next is considered, so a repair that made things worse is measured
// before the following one compounds it.
func (RemediationAgent) Propose(goal Goal, world World) (Proposal, error) {
	descriptor := (RemediationAgent{}).Descriptor()
	proposal := Proposal{
		ID: fmt.Sprintf("%s-r%d", descriptor.ID, world.Revision), AgentID: descriptor.ID,
		GoalID: goal.ID, BasedOnRevision: world.Revision,
	}

	// First take a failed node out of service. The cordon itself destroys
	// nothing, but what the node holds is replaced after it, so it waits until
	// the node has been out of contact for longer than a restart takes.
	if node := failedNodeHolding(world, goal.Workload.Name); node != "" {
		proposal.Reasoning = fmt.Sprintf(
			"node %q is unhealthy and still holds %q; stop placing work on it", node, goal.Workload.Name)
		proposal.Actions = append(proposal.Actions, Action{
			ID: "cordon-" + node, Kind: ActionCordonNode, Target: node,
			Reason: "unhealthy node holding " + goal.Workload.Name,
		})
		return proposal, nil
	}

	// Then stop counting on a replica such a node held, so that placement may
	// start another. Nothing is known about the original, and nothing is done to
	// it: it is remembered until its node can be asked.
	lost, waiting := lostAllocation(goal, world)
	if lost != nil {
		proposal.Reasoning = fmt.Sprintf(
			"node %q has been out of contact too long; replace %q elsewhere", lost.Node, lost.ID)
		proposal.Actions = append(proposal.Actions, Action{
			ID: "abandon-" + lost.ID, Kind: ActionAbandonAllocation,
			Target: lost.ID, Workload: lost.Workload, Node: lost.Node,
			Reason: "node out of contact",
		})
		return proposal, nil
	}

	// When the node returns, take back what was not replaced in the meantime.
	if left := reclaimableCopy(goal, world); left != nil {
		proposal.Reasoning = fmt.Sprintf(
			"node %q is back and %q was never replaced; count on it again", left.Node, left.ID)
		proposal.Actions = append(proposal.Actions, Action{
			ID: "reclaim-" + left.ID, Kind: ActionReclaimAllocation,
			Target: left.ID, Workload: left.Workload, Node: left.Node,
			Reason: "node returned",
		})
		return proposal, nil
	}

	// And return the node to service once nothing abandoned is left on it.
	if node := recoveredNode(world); node != "" {
		proposal.Reasoning = fmt.Sprintf("node %q is answering again and holds nothing abandoned", node)
		proposal.Actions = append(proposal.Actions, Action{
			ID: "uncordon-" + node, Kind: ActionUncordonNode, Target: node,
			Reason: "node returned",
		})
		return proposal, nil
	}

	// Clear an allocation that has stopped and will not come back.
	// Nothing is running, so this takes no capacity away; it releases the
	// replica slot that placement is otherwise refused because the id is taken.
	if target := retirableAllocation(world, goal.Workload.Name); target != "" {
		proposal.Reasoning = fmt.Sprintf(
			"allocation %q stopped and is holding its replica slot; retire it so it can be replaced", target)
		// One with data lets go of its volumes, and the next one takes them up.
		proposal.Actions = retire(world.Allocations[target])
		return proposal, nil
	}

	// Then a copy that runs and does not serve. Nothing that works is disturbed by
	// restarting it, or by replacing it when that did not help.
	actions, why, unhelped := repairCopy(goal, world)
	if len(actions) > 0 {
		proposal.Reasoning, proposal.Actions = why, actions
		return proposal, nil
	}

	// Last, evacuate a live allocation from a node an operator cordoned. This is
	// the only rung that removes something that is working, which is why it is
	// last and why it moves one allocation at a time.
	target, staying := evacuableAllocation(goal, world)
	if target != "" && world.Allocations[target].Phase == AllocationRunning {
		if err := checkCovered(goal, world, world.Allocations[target]); err != nil {
			return proposal, err
		}
		// Without an approval it is proposed and refused, which says what is needed.
		if checkMayDelete(goal, world, world.Allocations[target]) == nil &&
			checkRelieved(goal, world, world.Allocations[target]) != nil {
			// The network agent tells the gateways and the nodes in this round.
			return proposal, nil
		}
	}
	if target != "" {
		stopID := "stop-" + target
		node := world.Allocations[target].Node
		proposal.Reasoning = fmt.Sprintf(
			"allocation %q runs on a cordoned node; move it off", target)
		remove := Action{
			ID: "delete-" + target, Kind: ActionDeleteAllocation,
			Target: target, Workload: goal.Workload.Name, Node: node,
		}
		// One that was created and never started has nothing to stop.
		if world.Allocations[target].mayRun() {
			remove.DependsOn = []string{stopID}
			proposal.Actions = append(proposal.Actions, Action{
				ID: stopID, Kind: ActionStopAllocation,
				Target: target, Workload: goal.Workload.Name, Node: node,
			})
		}
		proposal.Actions = append(proposal.Actions, remove)
		return proposal, nil
	}

	// Nothing to do, which is either because nothing is wrong or because of
	// something an operator should be told. An empty proposal is how an agent
	// says it has no opinion this round; the kernel refuses an empty one, so it
	// is never submitted.
	if waiting != nil {
		return proposal, waiting
	}
	if unhelped != nil {
		return proposal, unhelped
	}
	return proposal, staying
}

// failedNodeHolding returns a failed, uncordoned node holding this workload.
func failedNodeHolding(world World, workload string) string {
	var candidates []string
	for _, id := range FailedNodes(world) {
		for _, allocation := range world.Allocations {
			if allocation.Workload == workload && allocation.Node == id {
				candidates = append(candidates, id)
				break
			}
		}
	}
	sort.Strings(candidates)
	if len(candidates) == 0 {
		return ""
	}
	return candidates[0]
}

// retirableAllocation returns a stopped allocation of this workload that should
// be cleared, or empty when none should be.
//
// Giving up past MaxRemediationAttempts is the escalation. The alternative is a
// loop that deletes and recreates the same failing allocation forever, which
// looks like activity and is indistinguishable from progress in a dashboard.
func retirableAllocation(world World, workload string) string {
	var candidates []string
	for id, allocation := range world.Allocations {
		// A copy of a job stops because it is done, and is not repaired.
		if allocation.Workload != workload || allocation.Phase != AllocationStopped || !allocation.Slot.IsZero() {
			continue
		}
		if node := world.Nodes[allocation.Node]; node != nil && !node.Healthy {
			// Deleting it takes the node, and an action that cannot be sent ends
			// the run for everything else in the goal.
			continue
		}
		if state := world.Backoff[id]; state != nil && state.Failures >= MaxRemediationAttempts {
			// Repeatedly repaired and repeatedly failed. Leave it in place so
			// the goal stays visibly unconverged and someone looks at it.
			continue
		}
		candidates = append(candidates, id)
	}
	sort.Strings(candidates)
	if len(candidates) == 0 {
		return ""
	}
	return candidates[0]
}

// evacuableAllocation returns a live allocation of this workload on a node an
// operator cordoned, or why the first of them has to stay where it is.
//
// This is what turns a cordon into a drain. Only a node that answers can be
// drained, and one the control plane cordoned itself is not being emptied: its
// work was replaced while it was away, and it returns to service.
//
// The allocation moves only when there is somewhere for it to go. Draining the
// one node a workload fits on would otherwise be an outage.
//
// A stateful allocation is included: it is not skipped here, because the
// decision of whether its data may be destroyed belongs to the operator approval
// the kernel already requires on deletion, not to this agent's judgement.
// Proposing it and being refused is the correct outcome, and it puts the reason
// in the event log.
func evacuableAllocation(goal Goal, world World) (string, error) {
	var staying error
	for _, id := range slices.Sorted(maps.Keys(world.Allocations)) {
		allocation := world.Allocations[id]
		if allocation.Workload != goal.Workload.Name || allocation.Phase == AllocationStopped ||
			keepsItsPlace(goal, world, allocation) {
			continue
		}
		node := world.Nodes[allocation.Node]
		if node == nil || !node.Healthy || !node.Cordoned || node.CordonAutomatic {
			continue
		}
		// A job ends by itself, and moving it would mean starting it over.
		err := checkJobStop(goal, world, allocation)
		if allocation.Phase == AllocationCreated {
			err = nil
		}
		if err == nil && len(allocation.Volumes) > 0 {
			// Nothing moves a volume, so there is no other place for it.
			err = fmt.Errorf("its data is on that node")
		}
		if err == nil {
			err = checkRoomElsewhere(goal, world, allocation)
		}
		if err == nil {
			return id, nil
		}
		if staying == nil {
			staying = fmt.Errorf("allocation %q stays on cordoned node %q: %w", id, allocation.Node, err)
		}
	}
	return "", staying
}
