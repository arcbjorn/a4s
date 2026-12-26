package control

import (
	"errors"
	"fmt"
	"slices"
	"strings"
)

// What a goal has to say before anything of it runs in production.
//
// a4s leaves a workload as its image made it wherever a goal is silent: no network policy
// means that no rules are installed, and no user means the image's own, which is often
// root. That is right for trying something out. In production the silence is a decision
// that nobody took, so there it is refused, and whoever wants the permissive thing has to
// write it down.

// Environment is what a control plane is for.
type Environment string

const (
	// Production refuses goals that leave open what matters.
	Production Environment = "production"
	// Test admits everything that can be run at all.
	Test Environment = "test"
)

// ParseEnvironment reads one of the two.
func ParseEnvironment(value string) (Environment, error) {
	switch environment := Environment(value); environment {
	case Production, Test:
		return environment, nil
	}
	return "", fmt.Errorf("environment must be %q or %q, not %q", Production, Test, value)
}

// CheckProduction returns everything a goal leaves open that production wants decided.
//
// Whether a workload may start as root is for the workload policy of the control plane to
// say and not for the goal, which would only repeat what it wants. One with containers is
// held to that policy anywhere and has to name a user for each of them, so only the short
// form, where the image decides if the goal says nothing, is asked for it here.
func CheckProduction(goal Goal, workloads *WorkloadPolicy) error {
	var open []error
	w := goal.Workload
	if w.Policy == nil {
		open = append(open, errors.New(`it states no network policy; an empty one, "policy": {}, lets nobody in and nothing out but what a4s needs`))
	}
	user, _, _ := strings.Cut(w.User, ":")
	switch {
	case w.Grouped(), workloads.grantFor(goal).Root:
	case user == "":
		open = append(open, errors.New("it states no user, and the image may start as root; name a user id"))
	case user == "0":
		open = append(open, fmt.Errorf("it starts as root, which the workload policy does not grant workload %q", w.Name))
	}
	if len(goal.Constraints.AllowedNodes) == 0 {
		open = append(open, errors.New("it does not say in constraints.allowed_nodes where it may run"))
	}
	if goal.Route != nil && goal.Route.Node == "" {
		open = append(open, errors.New("its route does not name the node that serves it"))
	}
	return errors.Join(open...)
}

// MayRemove reports whether an operator agreed to end a goal whose file is gone from the
// repository.
func MayRemove(goal Goal, world World) bool { return hasApproval(world, goal, ScopeRemoveGoal) }

// checkProduction holds every new copy to that, whenever its goal was accepted. Copies
// that run already are left alone, also when something would have them replaced: a
// stricter rule is no reason for an outage, and there would be nothing to replace them
// with.
func (k Kernel) checkProduction(goal Goal, proposal Proposal) error {
	if k.Policy.Environment != Production ||
		!slices.ContainsFunc(proposal.Actions, func(action Action) bool {
			return action.Kind == ActionCreateAllocation ||
				action.Kind == ActionStopAllocation && goal.Workload.Schedule == nil && !goal.leaving()
		}) {
		return nil
	}
	if err := CheckProduction(goal, k.Policy.Workloads); err != nil {
		return fmt.Errorf("goal %q is not fit for production: %w", goal.ID, err)
	}
	return nil
}
