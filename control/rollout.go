package control

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"strings"
)

// RolloutAgent replaces allocations that no longer match the goal: another
// image, other settings, secrets, or volumes, or one replica too many.
//
// It replaces one allocation at a time and refuses to disrupt an allocation
// while doing so would drop available replicas below the goal's availability
// floor. That budget is what separates a rollout from an outage: without it, a
// bad image would be applied to every replica before anyone observed the first
// one failing.
//
// The agent proposes stop and delete for the drifted allocation only. Placement
// then creates the replacement against fresh observations, so a rollout is a
// sequence of small authorized steps rather than one large plan built on stale
// state.
type RolloutAgent struct {
	// MinAvailable is how many matching ready replicas must remain during a
	// rollout. Zero means the goal's replica count minus one, which keeps at
	// least one replica serving for a multi-replica workload.
	MinAvailable int
}

func (RolloutAgent) Descriptor() AgentDescriptor {
	return AgentDescriptor{
		ID: "rollout-agent", Role: "replace drifted allocations within an availability budget",
		Capabilities: []ActionKind{ActionStopAllocation, ActionDeleteAllocation,
			ActionDrainAllocation, ActionDetachVolume},
	}
}

// RollbackRequired reports that a deployed version failed and names the version
// last observed serving.
//
// It is an error rather than a proposal because reverting changes what the
// operator asked for. The kernel refuses to let an agent rewrite a goal, so the
// system surfaces the decision with the evidence needed to make it instead of
// quietly running something other than what was requested.
type RollbackRequired struct {
	Workload  string
	Failed    string
	KnownGood string
}

func (e *RollbackRequired) Error() string {
	return fmt.Sprintf("workload %q failed on %s; last known-good image is %s",
		e.Workload, e.Failed, e.KnownGood)
}

// RollbackTarget reports the image a failed rollout should return to, and
// whether a rollback is warranted at all.
//
// A rollout is judged failed only when a replacement on the goal's image has
// actually been observed failing, not merely when it is not yet ready. The
// difference matters: treating "still starting" as failure would roll back
// every deployment before it had a chance to come up.
func RollbackTarget(goal Goal, world World) (string, bool) {
	knownGood, recorded := world.KnownGood[goal.Workload.Name]
	// What a job last served as, before it was one, is nothing to return to.
	goal = goal.Effective()
	if len(goal.Workload.images()) > 1 {
		// Nobody knows which one failed. The old goal can be submitted again.
		return "", false
	}
	if !recorded || knownGood == goal.Workload.Image || goal.Workload.Schedule != nil || goal.leaving() {
		// Nothing better to return to, or the goal already names the version
		// that was last observed serving.
		return "", false
	}
	for _, allocation := range world.Allocations {
		if allocation.Workload != goal.Workload.Name || allocation.Image != goal.Workload.Image {
			continue
		}
		// A replacement that crashed or exhausted its restart budget is
		// evidence the new version does not work here.
		if allocation.Phase == AllocationStopped && (allocation.ExitCode != 0 || allocation.Restarts > 0) {
			return knownGood, true
		}
		// So is one that runs, was restarted, and has still not served once.
		if neverServed(goal, world, allocation) {
			return knownGood, true
		}
	}
	return "", false
}

// CompensatedGoal resolves the goal every agent should work from.
//
// When a rollout has failed and an operator has approved a rollback, the
// effective image becomes the last known-good digest. Applying that once, at
// the engine boundary, means every agent and every validator sees a single
// consistent goal: placement rebuilds on the known-good image, pull validation
// accepts it, and the rollout agent retires the version that failed.
//
// Resolving it here rather than inside each agent is what keeps the rule
// checkable. An agent that rewrote the image itself would be redefining the
// goal, which the kernel exists to prevent; this instead makes the operator's
// approved decision part of the goal before any agent sees it.
//
// The second return value is the image being rolled back from, which the
// rollout agent needs in order to know what to retire.
func CompensatedGoal(goal Goal, world World) (Goal, string, bool) {
	// Everything after this asks a workload for its image, port, and size, whichever
	// form it was written in.
	goal = goal.Effective().sized(world)
	if goal.Updated != nil && goal.Updated.Undone && goal.Canary != nil {
		// The way back is not held here either.
		goal.Canary = &Canary{Steps: []int{100}}
	}
	approval := rollbackApproval(world, goal)
	if approval == nil {
		return goal, "", false
	}

	target := approval.Rollback
	if target == goal.Workload.Image || !digestPattern.MatchString(target) {
		return goal, "", false
	}
	// Projected grants are bound when recorded, so subsequent readiness
	// cannot undo an approved rollback. For legacy grants and scenarios we
	// have only the current observation to establish that binding.
	if approval.rollbackWorkload != "" {
		if approval.rollbackWorkload != goal.Workload.Name {
			return goal, "", false
		}
	} else if target != world.KnownGood[goal.Workload.Name] {
		return goal, "", false
	}

	failedImage := goal.Workload.Image
	rolledBack, possible := goal.Workload.withImage(failedImage, target)
	if !possible {
		return goal, "", false
	}
	goal.Workload = rolledBack
	if goal.Canary != nil {
		// The way back is not held: the version that failed gets no more requests
		// than the copies of the other one cannot carry.
		goal.Canary = &Canary{Steps: []int{100}}
	}
	return goal, failedImage, true
}

// rollbackApproval returns the live rollback grant that applies to a goal's
// current image, if any.
//
// An approval names the version it was issued against. Once the goal no longer
// asks for that version an operator has moved on, so a grant for another
// subject is skipped rather than chosen and then discarded: with two live
// grants, picking one in map order and rejecting it would make compensation
// flip between images from one round to the next and on every replay. Among
// the grants that apply, the most recently issued wins, with the id breaking a
// tie, so the choice is a function of the world alone.
func rollbackApproval(world World, goal Goal) *Approval {
	now := world.Now()
	var chosen *Approval
	for _, approval := range world.Approvals {
		if !approval.covers(goal) || approval.Scope != "rollback" || !approval.Valid(now) {
			continue
		}
		if approval.Subject == "" || approval.Subject != goal.Workload.Image {
			continue
		}
		if chosen == nil || approval.IssuedAt.After(chosen.IssuedAt) ||
			(approval.IssuedAt.Equal(chosen.IssuedAt) && approval.ID > chosen.ID) {
			chosen = approval
		}
	}
	return chosen
}

func (r RolloutAgent) Propose(goal Goal, world World) (Proposal, error) {
	descriptor := r.Descriptor()
	proposal := Proposal{
		ID: fmt.Sprintf("%s-r%d", descriptor.ID, world.Revision), AgentID: descriptor.ID,
		GoalID: goal.ID, BasedOnRevision: world.Revision,
		Reasoning: "retire one allocation that no longer matches the goal, within the availability budget",
	}

	// A job has no availability to protect. Its copies go when they have ended,
	// one plan at a time like everything else.
	if goal.Workload.Schedule != nil {
		if ended := endedCopies(goal, world); len(ended) > 0 {
			proposal.Reasoning = fmt.Sprintf("remove %q, which the job no longer needs", ended[0].ID)
			proposal.Actions = retire(ended[0])
		}
		return proposal, nil
	}

	// A failed rollout is reported rather than silently reversed. Rolling back
	// means running a different version than the operator asked for, and an
	// agent may not redefine the goal. The engine raises this as a blocked goal
	// naming the known-good digest so a human or a Git source can decide.
	//
	// Once an operator has approved the rollback, the decision has been made by
	// someone with the authority to make it, and the agent may carry it out.
	// The approval is what converts a reported obstacle into an executable
	// plan; without it this still refuses.
	//
	// By the time a compensated goal reaches here its image is already the
	// known-good digest, so RollbackTarget no longer reports a failure and this
	// branch is skipped. The failed version is retired below as ordinary drift.
	if knownGood, failed := RollbackTarget(goal, world); failed {
		return proposal, &RollbackRequired{
			Workload:  goal.Workload.Name,
			Failed:    goal.Workload.Image,
			KnownGood: knownGood,
		}
	}

	// What a node nobody can reach holds cannot be retired through it, and
	// trying to would end the run before the agents after this one are asked.
	drifted := slices.DeleteFunc(driftedAllocations(goal, world), func(a *Allocation) bool {
		node := world.Nodes[a.Node]
		return node == nil || !node.Healthy
	})
	if len(drifted) == 0 {
		return proposal, nil
	}

	// Retiring an allocation that is not running costs no availability, so clear
	// those first and let placement rebuild before disrupting anything still
	// serving. One that never started has nothing to stop either.
	for _, allocation := range drifted {
		if allocation.Phase != AllocationRunning {
			proposal.Actions = retire(allocation)
			return proposal, nil
		}
	}

	// What a canary holds back stays, whatever else there is to replace.
	var held error
	drifted = slices.DeleteFunc(drifted, func(a *Allocation) bool {
		err := checkHeld(goal, world, a)
		if held == nil {
			held = err
		}
		return err != nil
	})
	if len(drifted) == 0 {
		return proposal, held
	}

	floor := r.floor(goal)
	available := servingAllocations(goal, world)
	now := world.Now()
	// Only a ready allocation's removal actually costs availability, so one that
	// is not serving goes first and needs no budget. Holding it to the floor
	// would keep a workload that is already below it from ever being given the
	// image that repairs it.
	candidate := drifted[0]
	leaving := superseded(goal, world)
	if next := slices.IndexFunc(drifted, func(a *Allocation) bool { return leaving[a.ID] }); next >= 0 {
		candidate = drifted[next]
	}
	if broken := slices.IndexFunc(drifted, func(a *Allocation) bool {
		return !a.ReadyAt(now)
	}); broken >= 0 {
		candidate = drifted[broken]
	} else if err := checkLastCopy(goal, world, candidate); err != nil {
		if needsStandIn(goal, world) {
			// Placement is asked next, and starts it.
			return proposal, nil
		}
		return proposal, err
	} else if left := servingWithout(goal, world, candidate); left < floor {
		return proposal, fmt.Errorf(
			"stopping %q would leave %d ready replicas, below the availability floor of %d",
			candidate.ID, left, floor)
	}

	if err := checkCovered(goal, world, candidate); err != nil {
		return proposal, err
	}

	// A copy whose successor could be started nowhere is worth more than none.
	if goal.Workload.Policy != nil && hasPlace(goal, world, candidate.Replica) &&
		standIn(goal, world) == nil {
		node := world.Nodes[candidate.Node]
		if node.FirewallMissing == "" && checkFiltered(goal, world, node.ID) != nil {
			// The network agent asks this node first, and its answer may be
			// that it filters nothing.
			return proposal, nil
		}
		if err := checkSuccessorFiltered(goal, world, candidate); err != nil {
			return proposal, err
		}
	}

	// Nor is the only one stopped for a version that would not fit in its place.
	if goal.updatesBeside() && available == 1 && candidate.ReadyAt(now) {
		if err := checkFitsInstead(goal, world, candidate); err != nil {
			return proposal, fmt.Errorf("%q keeps serving, its replacement has nowhere to go: %w", candidate.ID, err)
		}
	}

	// Without an approval the plan is proposed all the same, because the refusal is
	// how an operator learns that one is needed.
	if checkMayDelete(goal, world, candidate) == nil && checkRelieved(goal, world, candidate) != nil {
		// The network agent tells the gateways and the nodes in this round.
		return proposal, nil
	}

	// An agent instance holding a task must finish it before it stops. Killing it
	// mid-task destroys accumulated context, which for an agent means discarding
	// work that has already been paid for in tokens. Draining is proposed on its
	// own so the stop is authorized against observed evidence that the instance
	// actually released its task, rather than against an assumption that it did.
	if goal.Workload.Runtime != nil && candidate.Task != "" && !candidate.Draining &&
		!candidate.Exhausted() {
		proposal.Reasoning = "drain one agent instance so it finishes its task before being retired"
		proposal.Actions = []Action{{
			ID: "drain-" + candidate.ID, Kind: ActionDrainAllocation,
			Target: candidate.ID, Workload: candidate.Workload,
			Node: candidate.Node,
		}}
		proposal.ExpectedEvidence = []Check{{
			Kind: CheckAllocationDrained, Target: candidate.ID, Want: "true",
		}}
		return proposal, nil
	}

	proposal.Actions = retire(candidate)
	return proposal, nil
}

// retire takes one allocation away: stop it if it runs, let go of its volumes,
// and delete it.
//
// It is one plan on purpose. Deleting a copy that has held durable data needs
// an operator's approval, and a plan is authorized as a whole, so without that
// approval nothing is stopped and the service keeps running as it is.
func retire(allocation *Allocation) []Action {
	var actions []Action
	var before []string
	add := func(action Action) {
		action.Target, action.Workload = allocation.ID, allocation.Workload
		action.Node = allocation.Node
		action.DependsOn = slices.Clone(before)
		actions = append(actions, action)
		before = append(before, action.ID)
	}
	if allocation.mayRun() {
		add(Action{ID: "stop-" + allocation.ID, Kind: ActionStopAllocation})
	}
	for _, name := range slices.Sorted(maps.Keys(allocation.Volumes)) {
		add(Action{ID: "detach-" + allocation.ID + "-" + name, Kind: ActionDetachVolume,
			Volume: &VolumeRef{Name: name}})
	}
	add(Action{ID: "delete-" + allocation.ID, Kind: ActionDeleteAllocation})
	return actions
}

// floor is the number of ready replicas a rollout must preserve.
func (r RolloutAgent) floor(goal Goal) int {
	if r.MinAvailable > 0 {
		return r.MinAvailable
	}
	return disruptionFloor(goal)
}

// driftedAllocations returns allocations that no longer match the goal, the ones with
// an image that failed first, in stable order so proposals are deterministic.
func driftedAllocations(goal Goal, world World) []*Allocation {
	var drifted []*Allocation
	for _, allocation := range world.Allocations {
		if allocation.Workload != goal.Workload.Name {
			continue
		}
		matches := current(goal, world, allocation)
		if !matches && keepsItsPlace(goal, world, allocation) && world.Nodes[allocation.Node].Cordoned {
			// Nothing could be started there in its place. It is replaced once the node is
			// back in service.
			continue
		}
		// An agent that spent its ceiling is finished, whatever image it runs. It
		// cannot do further work, so retiring it is what frees the budget for a
		// replacement instance to be placed.
		if matches && allocation.Exhausted() {
			matches = false
		}
		// Nor is one beyond the count the goal asks for wanted any more, unless
		// it stands in for the one that is being replaced.
		if !hasPlace(goal, world, allocation.Replica) && allocation != standIn(goal, world) {
			matches = false
		}
		if !matches {
			drifted = append(drifted, allocation)
		}
	}
	slices.SortFunc(drifted, func(a, b *Allocation) int {
		return cmp.Or(goal.trusts(a.Image)-goal.trusts(b.Image), strings.Compare(a.ID, b.ID))
	})
	return drifted
}
