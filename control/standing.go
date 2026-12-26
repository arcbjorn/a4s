package control

import "fmt"

// GoalChanged reports that the goal being driven was withdrawn or replaced in
// the meantime. Nothing more is done for the version that was being driven.
type GoalChanged struct {
	GoalID string
	How    string
}

func (e *GoalChanged) Error() string {
	return fmt.Sprintf("goal %q was %s while it was being driven", e.GoalID, e.How)
}

// PlanStopped reports that the rest of an authorized plan was not carried out,
// because it would not be authorized any more. It is not a failure: what the
// plan had done so far stands, and the next plan starts from there.
type PlanStopped struct {
	Action Action
	Reason error
}

func (e *PlanStopped) Error() string {
	return fmt.Sprintf("stopped before %s of %q: %v", e.Action.Kind, e.Action.Target, e.Reason)
}

func (e *PlanStopped) Unwrap() error { return e.Reason }

func (e *Engine) standing() error {
	if e.Standing == nil {
		return nil
	}
	return e.Standing()
}

// stillAuthorized reports why one more action of an authorized plan must not be
// carried out, or nil.
//
// A plan is authorized as a whole against the world it was made from. Carrying
// it out takes time, minutes if it pulls an image, and in that time a node can
// be cordoned, an approval revoked, or the goal withdrawn. So each action is
// checked again against the world as it is by then, by the same rules. What the
// plan itself has changed is part of that world, which is why the revision it
// was made from is not compared: the first success would end every plan.
func (e *Engine) stillAuthorized(accepted, goal Goal, proposal Proposal, action Action, leaseID string) error {
	if err := e.standing(); err != nil {
		return err
	}
	world := e.observedWorld()
	if effective, _, _ := CompensatedGoal(accepted, world); effective.Workload.Image != goal.Workload.Image {
		return &PlanStopped{Action: action, Reason: fmt.Errorf(
			"the goal now means image %s, not %s", effective.Workload.Image, goal.Workload.Image)}
	}
	if err := e.Leases.Renew(leaseID, goal.ID, proposal.ID, LeaseTargets(proposal)); err != nil {
		return &PlanStopped{Action: action, Reason: err}
	}
	if err := validateAction(goal, world, action); err != nil {
		return &PlanStopped{Action: action, Reason: err}
	}
	// Other goals may have placed something since the plan was authorized.
	if err := e.Kernel.checkClusterBudget(world, Proposal{Actions: []Action{action}}); err != nil {
		return &PlanStopped{Action: action, Reason: err}
	}
	return nil
}
