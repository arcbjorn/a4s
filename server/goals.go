package server

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/arcbjorn/a4s/control"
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
	document, err := s.admitGoal(&goal)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if current, ok := s.goals[goal.ID]; ok {
		if held, err := json.Marshal(current); err == nil && bytes.Equal(held, document) {
			return nil
		}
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
	world := s.projector.World()
	for _, node := range world.Nodes {
		if !node.Absent {
			node.Healthy, node.Cordoned = true, false
		}
	}
	return world
}

// admitGoal validates a goal and returns it as it will be stored.
func (s *Server) admitGoal(goal *control.Goal) ([]byte, error) {
	if err := validateGoal(*goal, s.inventory()); err != nil {
		return nil, fmt.Errorf("reject goal %q: %w", goal.ID, err)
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

// acceptGoal makes a validated goal durable and then effective. The caller
// holds the mutex.
func (s *Server) acceptGoal(source string, goal control.Goal) error {
	err := s.appendDecision(control.Event{
		Type: control.EventGoalSubmitted, Actor: source, GoalID: goal.ID,
		Target: goal.Workload.Name, Message: goal.Objective, Goal: &goal,
	})
	var unwitnessed *witnessError
	if err != nil && !errors.As(err, &unwitnessed) {
		return err
	}
	s.goals[goal.ID] = goal
	delete(s.suspended, goal.ID)
	s.runs.Forget(goal.ID)
	s.retries.Forget(goal.ID)
	return err
}

// Withdraw stops driving a goal.
//
// It removes nothing. The goal's workloads keep running and stay supervised by
// their nodes, because ending a workload destroys something and withdrawing a
// statement of intent should not. Submitting the goal again resumes it.
func (s *Server) Withdraw(goalID, reason, operator string) error {
	if goalID == "" {
		return fmt.Errorf("a goal is required")
	}
	if operator == "" {
		return fmt.Errorf("an operator is required")
	}
	if len(reason) > maxReason {
		return fmt.Errorf("reason is %d bytes; keep it under %d", len(reason), maxReason)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, driven := s.goals[goalID]
	if _, suspended := s.suspended[goalID]; !driven && !suspended {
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
	delete(s.goals, goalID)
	delete(s.suspended, goalID)
	s.runs.Forget(goalID)
	s.retries.Forget(goalID)
	return err
}

// witnessError reports a decision that is in history but not in the anchor. It
// has taken effect and will survive a restart, so the caller is told without
// the server pretending the decision was refused.
type witnessError struct{ err error }

func (e *witnessError) Error() string {
	return fmt.Sprintf("recorded, but the anchor could not witness it: %v", e.err)
}
func (e *witnessError) Unwrap() error { return e.err }

// appendDecision records a decision about a goal. The caller holds the mutex.
func (s *Server) appendDecision(event control.Event) error {
	if s.log == nil {
		return fmt.Errorf("event log is closed")
	}
	if err := s.sole(); err != nil {
		return err
	}
	event.At = time.Now().UTC()
	event.WorldRevision = s.projector.World().Revision
	if _, err := s.log.AppendNext(event); err != nil {
		return fmt.Errorf("record %s: %w", event.Type, err)
	}
	if s.anchor != nil {
		if head := s.log.Head(); head.Hash != "" {
			if err := s.anchor.Witness(head.Sequence, head.Hash); err != nil {
				return &witnessError{err}
			}
		}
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
func (s *Server) recoverGoals(events []control.Event) {
	world := s.inventory()
	current := make(map[string]control.Goal)
	for _, event := range events {
		switch event.Type {
		case control.EventGoalSubmitted:
			if event.Goal == nil {
				continue
			}
			current[event.GoalID] = *event.Goal
			if event.Actor == SourceFile {
				if document, err := json.Marshal(event.Goal); err == nil {
					s.fileGoals[event.GoalID] = document
				}
			}
		case control.EventGoalWithdrawn:
			delete(current, event.GoalID)
		}
	}
	for id, goal := range current {
		if err := validateGoal(goal, world); err != nil {
			s.suspended[id] = err.Error()
			continue
		}
		s.goals[id] = goal
	}
}

// SuspendedGoals returns the goals history holds that this server cannot drive,
// with the reason for each.
func (s *Server) SuspendedGoals() map[string]string {
	s.mu.Lock()
	defer s.mu.Unlock()
	suspended := make(map[string]string, len(s.suspended))
	for id, reason := range s.suspended {
		suspended[id] = reason
	}
	return suspended
}
