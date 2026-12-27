package server

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sort"
	"time"

	"github.com/arcbjorn/a4s/control"
	"github.com/arcbjorn/a4s/internal/secretfile"
)

// MaxGoalBytes bounds a goal as it is stored in history.
//
// A record is shipped to a standby whole, and one larger than a replication
// batch would stop the standby for good. This leaves room for several goals in
// a batch and is far beyond any goal written by a person.
const MaxGoalBytes = 256 << 10

// Who a goal can come from, as recorded in history. An operator's submissions
// are recorded under "operator:" and the name the request was signed with.
const (
	SourceController = "controller"
	SourceGit        = "git"
	SourceFile       = "file"
	// SourceUpdater is the server itself, for a goal that follows an image registry.
	SourceUpdater = "updater"
)

// Submit records an operator goal. Validation happens before acceptance so an
// unsatisfiable goal is rejected at the boundary rather than failing later
// inside reconciliation.
func (s *Server) Submit(goal control.Goal) error {
	return s.SubmitAs(SourceController, goal)
}

// SubmitAs records a goal and who it came from, then starts driving it.
//
// The goal is written to history before it takes effect, so one the caller was
// told is accepted is still there after a restart. Submitting the goal already
// being driven changes nothing and records nothing.
func (s *Server) SubmitAs(source string, goal control.Goal) error {
	if _, err := s.admitGoal(&goal); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	// What the repository asks for is recorded once as its own, even if somebody else
	// had asked for the same: when it no longer asks, that is what ends the goal.
	if current, ok := s.goals[goal.ID]; ok && !s.leaving[goal.ID] && current.Document().Equal(goal) &&
		(source != SourceGit || s.fromGit[goal.ID]) {
		return nil
	}
	return s.acceptGoal(source, goal)
}

// SubmitFile records the goal of the scenario file a server was started with,
// and reports whether it took effect.
//
// The file is read again at every start, and it must not undo what an operator
// decided since. Unless it has changed since it was last applied, the goal that
// history holds stands: one updated over the API stays updated, and one that was
// withdrawn stays withdrawn.
func (s *Server) SubmitFile(goal control.Goal) (bool, error) {
	// Compared before anything else. An unchanged file asks for nothing, so
	// nothing about it can be a reason not to start.
	if unchanged, err := s.fileApplied(goal); unchanged || err != nil {
		return false, err
	}
	document, err := s.admitGoal(&goal)
	if err != nil {
		return false, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if bytes.Equal(s.fileGoals[goal.ID], document) {
		return false, nil
	}
	// Recorded even if it matches the goal being driven, because what has to be
	// remembered is that the file said it.
	if err := s.acceptGoal(SourceFile, goal); err != nil {
		return false, err
	}
	s.fileGoals[goal.ID] = document
	return true, nil
}

// fileApplied reports whether the file still says what it said when it last took
// effect.
func (s *Server) fileApplied(goal control.Goal) (bool, error) {
	document, err := json.Marshal(goal)
	if err != nil {
		return false, fmt.Errorf("encode goal %q: %w", goal.ID, err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return bytes.Equal(s.fileGoals[goal.ID], document), nil
}

// inventory is the world a goal is judged against: the nodes there are, with
// every one of them up and in service. A node being away or drained delays a
// goal, and does not make it one this cluster could never meet.
func (s *Server) inventory() control.World {
	world := s.projector.World().Clone()
	for _, node := range world.Nodes {
		if !node.Absent {
			node.Healthy, node.Cordoned = true, false
		}
	}
	return world
}

// admitGoal validates a goal and returns it as it will be stored. The caller's
// goal is replaced by a copy first: what was judged and what is driven must be
// the same thing, whatever becomes of the original.
func (s *Server) admitGoal(goal *control.Goal) ([]byte, error) {
	*goal = goal.Clone()
	if goal.Updated != nil {
		return nil, fmt.Errorf("reject goal %q: updated is kept by the server and cannot be submitted", goal.ID)
	}
	if goal.Update != nil && s.policy.RequireSignedImages {
		return nil, fmt.Errorf("reject goal %q: images have to be signed here, and one that is found in a registry is not", goal.ID)
	}
	inventory := s.inventory()
	if err := validateGoal(*goal, inventory); err != nil {
		return nil, fmt.Errorf("reject goal %q: %w", goal.ID, err)
	}
	if err := s.policy.Workloads.Check(*goal); err != nil {
		return nil, fmt.Errorf("reject goal %q: %w", goal.ID, err)
	}
	if s.policy.Environment == control.Production {
		if err := control.CheckProduction(*goal, s.policy.Workloads); err != nil {
			return nil, fmt.Errorf("reject goal %q: not fit for production: %w", goal.ID, err)
		}
	}
	// Only a goal that is new is refused for this. One that was accepted goes on being
	// driven without its node, for the sake of everything but the route.
	if route := goal.Route; route != nil && route.Node != "" {
		if node := inventory.Nodes[route.Node]; node == nil || node.Absent {
			return nil, fmt.Errorf("reject goal %q: route node %q is not in the inventory", goal.ID, route.Node)
		}
	}
	for _, version := range goal.SecretFiles() {
		_, err := s.SecretFile(version)
		if errors.Is(err, secretfile.ErrMissing) {
			return nil, fmt.Errorf("reject goal %q: the server does not have secret file %s; send it with a4s secret", goal.ID, version)
		}
		if err != nil {
			return nil, fmt.Errorf("reject goal %q: secret file %s: %w", goal.ID, version, err)
		}
	}
	document, err := json.Marshal(goal)
	if err != nil {
		return nil, fmt.Errorf("encode goal %q: %w", goal.ID, err)
	}
	if len(document) > MaxGoalBytes {
		return nil, fmt.Errorf("reject goal %q: it is %d bytes, over the limit of %d",
			goal.ID, len(document), MaxGoalBytes)
	}
	return document, nil
}

func validateGoal(goal control.Goal, world control.World) error {
	scenario := control.Scenario{Goal: goal, World: world}
	return scenario.NormalizeAndValidate()
}

// suspendedGoal is a goal history holds that is not being driven, and why.
type suspendedGoal struct {
	goal   control.Goal
	reason string
}

// standing returns every goal that has not been withdrawn and that a new
// version of the named goal has to leave alone. The caller holds the mutex.
//
// A suspended goal that already lost to the named one is not among them.
// Otherwise the goal being driven could not be updated until somebody had
// withdrawn the one that is not.
func (s *Server) standing(goalID string) []control.Goal {
	goals := make([]control.Goal, 0, len(s.goals)+len(s.suspended))
	for _, goal := range s.goals {
		goals = append(goals, goal)
	}
	current, driven := s.goals[goalID]
	for _, suspended := range s.suspended {
		if driven && control.CheckOwnership(current, []control.Goal{suspended.goal}) != nil {
			continue
		}
		goals = append(goals, suspended.goal)
	}
	sort.Slice(goals, func(i, j int) bool { return goals[i].ID < goals[j].ID })
	return goals
}

// sharing returns the goal behind each workload that runs, or may still run,
// ordered by workload. A withdrawn goal is among them until another one takes
// its workload over: the workload was left running, so what depends on it was
// too. They are as the agents work with them, see control.Goal.Effective. Nothing here may
// be changed by the caller.
func (s *Server) sharing() []control.Goal {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.shared == nil || control.ChecksSharedWorld() {
		found := s.findSharing()
		if s.shared != nil && !slices.EqualFunc(s.shared, found, control.Goal.Equal) {
			panic("the goals have changed and nobody said so")
		}
		s.shared = found
	}
	return s.shared
}

// findSharing works that out. The caller holds the mutex.
func (s *Server) findSharing() []control.Goal {
	byWorkload := make(map[string]control.Goal, len(s.goals)+len(s.retired))
	for workload, goal := range s.retired {
		byWorkload[workload] = goal
	}
	for _, id := range slices.Sorted(maps.Keys(s.suspended)) {
		goal := s.suspended[id].goal
		byWorkload[goal.Workload.Name] = goal
	}
	for _, goal := range s.goals {
		byWorkload[goal.Workload.Name] = goal
	}
	goals := make([]control.Goal, 0, len(byWorkload))
	for _, workload := range slices.Sorted(maps.Keys(byWorkload)) {
		goals = append(goals, byWorkload[workload].Effective())
	}
	return goals
}

// acceptGoal makes a validated goal durable and then effective. The caller
// holds the mutex.
//
// Ownership is checked here and not with the rest of the validation, because
// it depends on the other goals: two that name one workload could otherwise
// both be found acceptable at the same moment.
func (s *Server) acceptGoal(source string, goal control.Goal) error {
	if err := control.CheckOwnership(goal, s.standing(goal.ID)); err != nil {
		return fmt.Errorf("reject goal %q: %w", goal.ID, err)
	}
	before, driven := s.goals[goal.ID]
	if !driven {
		// One that was withdrawn goes on from what is still running.
		before, driven = s.retired[goal.Workload.Name]
	}
	if driven {
		goal = goal.Continues(&before)
	}
	return s.stand(control.Event{Actor: source, Message: goal.Objective}, goal)
}

// stand records a goal as the one that is driven from now on. The event says who wanted
// that and why. The caller holds the mutex.
func (s *Server) stand(event control.Event, goal control.Goal) error {
	var previous *control.Goal
	if current, ok := s.goals[goal.ID]; ok {
		previous = &current
	}
	// The same moment is recorded and used, so a restart finds the schedule
	// accepted exactly when it was.
	at := time.Now().UTC()
	goal = goal.AcceptedAfter(previous, at)
	if last, known := s.last[goal.ID]; known {
		goal = goal.Apart(&last).Succeeds(&last)
	} else {
		goal = goal.Succeeds(nil)
	}
	event.Generation = goal.Generation
	event.At, event.Type, event.GoalID = at, control.EventGoalSubmitted, goal.ID
	event.Target, event.Goal = goal.Workload.Name, &goal
	err := s.appendDecision(event)
	var unwitnessed *witnessError
	if err != nil && !errors.As(err, &unwitnessed) {
		return err
	}
	if previous != nil {
		s.retired[previous.Workload.Name] = *previous
	}
	s.shared = nil
	s.goals[goal.ID], s.last[goal.ID] = goal, goal
	delete(s.retired, goal.Workload.Name)
	delete(s.suspended, goal.ID)
	delete(s.leaving, goal.ID)
	if event.Actor == SourceGit {
		s.fromGit[goal.ID] = true
		delete(s.held, goal.ID)
	}
	s.runs.Forget(goal.ID)
	s.retries.Forget(goal.ID)
	s.announce(goal.ID)
	return err
}

// checkDecision checks what an operator says when a goal is to end.
func checkDecision(goalID, reason, operator string) error {
	if goalID == "" {
		return fmt.Errorf("a goal is required")
	}
	if operator == "" {
		return fmt.Errorf("an operator is required")
	}
	if len(reason) > maxReason {
		return fmt.Errorf("reason is %d bytes; keep it under %d", len(reason), maxReason)
	}
	return nil
}

// Withdraw stops driving a goal.
//
// It removes nothing. The goal's workloads keep running and stay supervised by
// their nodes, because ending a workload destroys something and withdrawing a
// statement of intent should not. Submitting the goal again resumes it, and Remove is for
// ending them.
func (s *Server) Withdraw(goalID, reason, operator string) error {
	if err := checkDecision(goalID, reason, operator); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	goal, driven := s.goals[goalID]
	if held, suspended := s.suspended[goalID]; suspended {
		goal = held.goal
	} else if !driven {
		return fmt.Errorf("goal %q is not being driven", goalID)
	}
	message := "goal withdrawn"
	if reason != "" {
		message += ": " + reason
	}
	err := s.appendDecision(control.Event{
		Type: control.EventGoalWithdrawn, Actor: "operator:" + operator,
		GoalID: goalID, Message: message,
	})
	var unwitnessed *witnessError
	if err != nil && !errors.As(err, &unwitnessed) {
		return err
	}
	s.forget(goalID)
	s.retired[goal.Workload.Name] = goal
	return err
}

// forget drops everything known about a goal that is no longer driven. The caller holds
// the mutex.
func (s *Server) forget(goalID string) {
	s.shared = nil
	delete(s.goals, goalID)
	delete(s.suspended, goalID)
	delete(s.leaving, goalID)
	delete(s.fromGit, goalID)
	delete(s.held, goalID)
	s.runs.Forget(goalID)
	s.retries.Forget(goalID)
}

// witnessError reports a decision that is in history but not in the anchor. It
// has taken effect and will survive a restart, so the caller is told without
// the server pretending the decision was refused.
type witnessError struct{ err error }

func (e *witnessError) Error() string {
	return fmt.Sprintf("recorded, but the anchor could not witness it: %v", e.err)
}
func (e *witnessError) Unwrap() error { return e.err }

// appendDecision records a decision about a goal, made now unless the event says
// otherwise. The caller holds the mutex.
func (s *Server) appendDecision(event control.Event) error {
	if s.log == nil {
		return fmt.Errorf("event log is closed")
	}
	if err := s.sole(); err != nil {
		return err
	}
	if event.At.IsZero() {
		event.At = time.Now().UTC()
	}
	event.WorldRevision = s.projector.World().Revision
	if _, err := s.log.AppendNext(event); err != nil {
		return fmt.Errorf("record %s: %w", event.Type, err)
	}
	if err := s.witness(); err != nil {
		return &witnessError{err}
	}
	return nil
}

// recoverGoals rebuilds the accepted goals from history.
//
// A goal is validated again, because what it is measured against can have
// changed: the build, or the nodes this server was started with. One that no
// longer passes is suspended rather than fatal, since refusing to start would
// stop every other goal with it. Its workloads are left as they are.
//
// It is measured against the inventory, as when it was submitted. Suspending a
// goal because a node is away would last after that node had returned.
//
// Before ownership was checked, two goals could be accepted for one workload.
// The first one to name it keeps it, and the other is suspended.
func (s *Server) recoverGoals(events []control.Event) {
	defer func() { s.shared = nil }()
	world := s.inventory()
	current := make(map[string]control.Goal)
	// since is where in history a goal began to stand without interruption.
	since := make(map[string]int)
	for index, event := range events {
		previous, standing := current[event.GoalID]
		switch event.Type {
		case control.EventGoalSubmitted:
			if event.Goal == nil {
				continue
			}
			var before *control.Goal
			if standing {
				s.retired[previous.Workload.Name] = previous
				before = &previous
			} else {
				since[event.GoalID] = index
			}
			var last *control.Goal
			if known, had := s.last[event.GoalID]; had {
				last = &known
			}
			goal := event.Accepted(before, last)
			current[event.GoalID], s.last[event.GoalID] = goal, goal
			delete(s.leaving, event.GoalID)
			switch event.Actor {
			case SourceFile:
				if document, err := json.Marshal(event.Goal.Document()); err == nil {
					s.fileGoals[event.GoalID] = document
				}
			case SourceGit:
				s.fromGit[event.GoalID] = true
			}
		case control.EventGoalLeaving:
			s.leaving[event.GoalID] = standing
		case control.EventGoalWithdrawn:
			if standing && event.Kind != control.GoalRemoved {
				s.retired[previous.Workload.Name] = previous
			}
			delete(current, event.GoalID)
			delete(s.leaving, event.GoalID)
			delete(s.fromGit, event.GoalID)
		case control.EventSourceApplied:
			s.commit = event.Target
			delete(s.accepted, event.Target)
		case control.EventSourceAccepted:
			s.accepted[event.Target] = true
		}
	}
	order := slices.SortedFunc(maps.Keys(current), func(a, b string) int {
		return cmp.Compare(since[a], since[b])
	})
	// The invalid ones first, and only then who owns what among the rest. A goal
	// that cannot be driven must not keep the one that can from being driven.
	var valid []control.Goal
	for _, id := range order {
		goal := current[id]
		delete(s.retired, goal.Workload.Name)
		// Whether a goal could be met does not matter to one that is taken away.
		if err := validateGoal(goal, world); err != nil && !s.leaving[id] {
			s.suspended[id] = suspendedGoal{goal: goal, reason: err.Error()}
			continue
		}
		valid = append(valid, goal)
	}
	var owners []control.Goal
	for _, goal := range valid {
		if err := control.CheckOwnership(goal, owners); err != nil {
			s.suspended[goal.ID] = suspendedGoal{goal: goal, reason: err.Error()}
			delete(s.leaving, goal.ID)
			continue
		}
		owners = append(owners, goal)
		s.goals[goal.ID] = goal
	}
}

// SuspendedGoals returns the goals history holds that this server cannot drive,
// with the reason for each.
func (s *Server) SuspendedGoals() map[string]string {
	s.mu.Lock()
	defer s.mu.Unlock()
	suspended := make(map[string]string, len(s.suspended))
	for id, held := range s.suspended {
		suspended[id] = held.reason
	}
	return suspended
}
