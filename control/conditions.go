package control

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// What became of a goal, in a form that a program can ask for.
//
// History says everything that happened and a diagnosis explains it, and neither answers
// "is this version of the goal in place" without reading. The conditions do. They are
// computed at the end of every run from the world and from how the run ended, and written
// to history only when one of them changes.
//
// They are a summary for whoever looks at a goal and authorize nothing: no agent and no
// check of the kernel reads them. That is also why they do not advance the revision of
// the world.

// The conditions of a goal.
const (
	// ConditionAccepted says that the goal is driven.
	ConditionAccepted = "accepted"
	// ConditionCurrent says that every copy is what this version of the goal asks for.
	ConditionCurrent = "current"
	// ConditionAvailable says that enough copies serve, of whichever version.
	ConditionAvailable = "available"
	// ConditionRouted says that a request through the gateway is answered. A goal without
	// a route does not have it.
	ConditionRouted = "routed"
	// ConditionBlocked says that nothing more happens without somebody doing something.
	ConditionBlocked = "blocked"
)

// Conditions lists them in the order they are shown.
var Conditions = []string{
	ConditionAccepted, ConditionCurrent, ConditionAvailable, ConditionRouted, ConditionBlocked,
}

// maxConditionMessage bounds what a condition says in words. The whole of it is in history.
const maxConditionMessage = 256

// Condition is one thing that is or is not so about a goal.
type Condition struct {
	Status bool   `json:"status"`
	Reason string `json:"reason"`
	// Message is what there was to say when the reason became this one.
	Message string `json:"message,omitempty"`
	// LastTransition is when Status changed, and not when it was last looked at.
	LastTransition time.Time `json:"last_transition"`
}

// GoalStatus is what the last run found out about a goal.
type GoalStatus struct {
	// Generation is the version of the goal that the conditions are about. While it is
	// behind the one that was accepted, nothing here is about the new version yet.
	Generation uint64               `json:"generation"`
	Conditions map[string]Condition `json:"conditions"`
}

// Is reports whether a condition holds.
func (s *GoalStatus) Is(name string) bool { return s != nil && s.Conditions[name].Status }

func (s *GoalStatus) clone() *GoalStatus {
	clone := GoalStatus{Generation: s.Generation, Conditions: make(map[string]Condition, len(s.Conditions))}
	for name, condition := range s.Conditions {
		clone.Conditions[name] = condition
	}
	return &clone
}

// says reports whether two statuses say the same, whenever and in whichever words. The
// words hold times and counts, and history must not grow with every one of them.
func (s *GoalStatus) says(other *GoalStatus) bool {
	if s == nil || other == nil || s.Generation != other.Generation || len(s.Conditions) != len(other.Conditions) {
		return false
	}
	for name, condition := range s.Conditions {
		held, ok := other.Conditions[name]
		if !ok || held.Status != condition.Status || held.Reason != condition.Reason {
			return false
		}
	}
	return true
}

// goalStatus works out the conditions of a goal from the world and from how the run that
// has just driven it ended.
func goalStatus(goal Goal, world World, outcome error) GoalStatus {
	status := GoalStatus{Generation: goal.Generation, Conditions: make(map[string]Condition)}
	set := func(name string, holds bool, yes, no string) {
		reason := no
		if holds {
			reason = yes
		}
		status.Conditions[name] = Condition{Status: holds, Reason: reason}
	}
	if goal.leaving() {
		status.Conditions[ConditionAccepted] = Condition{Reason: "Leaving"}
	} else {
		status.Conditions[ConditionAccepted] = Condition{Status: true, Reason: "Driven"}
		if goal.Workload.Schedule != nil {
			run := world.Jobs[goal.Workload.Name]
			set(ConditionAvailable, run.Failure(world.Now()) == "", "RunSucceeded", "RunFailed")
		} else {
			switch desired := desiredReplicas(goal, world); {
			case len(driftedAllocations(goal, world)) > 0:
				status.Conditions[ConditionCurrent] = Condition{Reason: "Updating"}
			default:
				set(ConditionCurrent, runningCopies(goal, world) >= desired, "UpToDate", "Incomplete")
			}
			set(ConditionAvailable, servingAllocations(goal, world) >= desiredReplicas(goal, world), "EnoughCopies", "TooFewCopies")
		}
		if goal.Route != nil {
			set(ConditionRouted, routeServed(goal, world), "Answers", "DoesNotAnswer")
		}
	}
	blocked := blockedCondition(outcome)
	if reasons := Escalated(goal, world); blocked.Reason == "NotMet" && len(reasons) > 0 {
		blocked.Reason, blocked.Message = "RepairsExhausted", shorten(strings.Join(reasons, "; "), maxConditionMessage)
	}
	status.Conditions[ConditionBlocked] = blocked
	return status
}

// Copies counts the copies of a goal that serve and those it wants, and says on which nodes
// it has any. A job wants none: it has runs.
func Copies(goal Goal, world World) (serving, wanted int, nodes []string) {
	goal = goal.Sized(world)
	for _, allocation := range world.Allocations {
		if allocation.Workload == goal.Workload.Name && !slices.Contains(nodes, allocation.Node) {
			nodes = append(nodes, allocation.Node)
		}
	}
	slices.Sort(nodes)
	if goal.Workload.Schedule != nil {
		return 0, 0, nodes
	}
	return servingAllocations(goal, world), desiredReplicas(goal, world), nodes
}

func runningCopies(goal Goal, world World) int {
	running := 0
	for _, allocation := range world.Allocations {
		if allocation.Workload == goal.Workload.Name && allocation.Phase == AllocationRunning && current(goal, world, allocation) {
			running++
		}
	}
	return running
}

// blockedCondition tells a goal that somebody has to look at from one that waits or works.
func blockedCondition(outcome error) Condition {
	if outcome == nil {
		return Condition{Reason: "Met"}
	}
	condition := Condition{Status: true, Reason: "NotMet", Message: shorten(outcome.Error(), maxConditionMessage)}
	var (
		pacing     Pacing
		progress   *InitStepRunning
		rollback   *RollbackRequired
		unresolved *InitStepUnresolved
		unenforced *PolicyUnenforced
		failed     *JobFailed
		cut        *Interrupted
	)
	switch {
	case errors.As(outcome, &pacing):
		condition.Status, condition.Reason = false, "Paced"
	case errors.As(outcome, &progress):
		condition.Status, condition.Reason = false, "Working"
	case errors.As(outcome, &cut):
		// It took longer than it may, and goes on with the next run.
		condition.Status, condition.Reason = false, "TookTooLong"
	case errors.As(outcome, &rollback):
		condition.Reason = "RollbackNeeded"
	case errors.As(outcome, &unresolved):
		condition.Reason = "InitStepUnresolved"
	case errors.As(outcome, &unenforced):
		condition.Reason = "PolicyUnenforced"
	case errors.As(outcome, &failed):
		condition.Reason = "RunFailed"
	}
	return condition
}

// shorten cuts text to a number of bytes without splitting a character.
func shorten(text string, limit int) string {
	if len(text) <= limit {
		return text
	}
	const more = "..."
	cut := limit - len(more)
	for cut > 0 && !utf8.RuneStart(text[cut]) {
		cut--
	}
	return text[:cut] + more
}

// evidence renders a status for history.
func (s GoalStatus) evidence(goalID string, at time.Time) Evidence {
	observed := map[string]string{"generation": strconv.FormatUint(s.Generation, 10)}
	for name, condition := range s.Conditions {
		observed[name] = strconv.FormatBool(condition.Status)
		observed[name+".reason"] = condition.Reason
		if condition.Message != "" {
			observed[name+".message"] = condition.Message
		}
	}
	return Evidence{Kind: EvidenceGoalStatus, Target: goalID, Source: "verifier", ObservedAt: at, Observed: observed}
}

// projectGoalStatus takes a status from history. When a condition last changed is worked
// out here and not reported, so that it cannot be claimed.
//
// A reason that this build does not know is kept as it is. Nothing depends on it, and a
// summary must never be what keeps a log from being read.
func projectGoalStatus(world *World, evidence Evidence) error {
	if evidence.Target == "" {
		return fmt.Errorf("evidence %q must name a goal", evidence.Kind)
	}
	before := world.Goals[evidence.Target]
	status := &GoalStatus{
		Generation: observedUint(evidence, "generation"), Conditions: make(map[string]Condition),
	}
	for _, name := range Conditions {
		holds, reported := evidence.Observed[name]
		if !reported {
			continue
		}
		condition := Condition{
			Status: holds == "true", Reason: shorten(evidence.Observed[name+".reason"], maxConditionMessage),
			Message: shorten(evidence.Observed[name+".message"], maxConditionMessage), LastTransition: evidence.ObservedAt,
		}
		if before != nil {
			if held, had := before.Conditions[name]; had && held.Status == condition.Status {
				condition.LastTransition = held.LastTransition
			}
		}
		status.Conditions[name] = condition
	}
	if world.Goals == nil {
		world.Goals = make(map[string]*GoalStatus)
	}
	world.Goals[evidence.Target] = status
	return nil
}

// noteStatus records how a goal is after a run, if that has changed.
//
// A run that ended because the goal was withdrawn or replaced says nothing about the
// goal there is now, so it is left out. Nor does one that ended because the server did.
func (e *Engine) noteStatus(goal Goal, outcome error) error {
	var changed *GoalChanged
	if !e.RecordStatus || errors.As(outcome, &changed) || errors.Is(outcome, context.Canceled) {
		return nil
	}
	world := e.observedWorld()
	effective, _, _ := CompensatedGoal(goal, world)
	status := goalStatus(effective, world, outcome)
	if status.says(world.Goals[goal.ID]) {
		return nil
	}
	evidence := status.evidence(goal.ID, e.now().UTC())
	projectErr, recordErr := e.accept(Event{
		Type: EventObservationRecorded, Actor: "verifier", GoalID: goal.ID, Target: goal.ID,
		Kind: evidence.Kind, Message: status.String(), Evidence: &evidence, Generation: goal.Generation,
	})
	return errors.Join(projectErr, recordErr)
}

// String says it in one line.
func (s GoalStatus) String() string {
	parts := []string{fmt.Sprintf("generation %d", s.Generation)}
	for _, name := range Conditions {
		if condition, has := s.Conditions[name]; has {
			parts = append(parts, fmt.Sprintf("%s=%t (%s)", name, condition.Status, condition.Reason))
		}
	}
	return strings.Join(parts, ", ")
}
