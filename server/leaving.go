package server

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/arcbjorn/a4s/control"
)

// KeepFromGit ends the goals that the repository once asked for and does not any more.
// It is given the ones that it has now, and returns those that are not gone yet.
//
// Their routes and copies are taken away. That differs from withdrawing a goal, which
// says nothing but that a4s should let go of it. A repository describes what should run,
// so what it no longer describes should not.
//
// A repository without any goal is taken for a wrong path or branch and ends nothing.
func (s *Server) KeepFromGit(present []string) ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	missing := slices.DeleteFunc(slices.Sorted(maps.Keys(s.fromGit)), func(id string) bool {
		return slices.Contains(present, id)
	})
	if len(missing) == 0 {
		return nil, nil
	}
	if len(present) == 0 {
		return nil, fmt.Errorf("the repository has no goal at all, which would end %s; "+
			"nothing is stopped, withdraw them if that is meant", strings.Join(missing, ", "))
	}
	var left []string
	for _, id := range missing {
		if !s.leaving[id] {
			leaves, err := s.leave(id, SourceGit, "its file was deleted from the repository")
			if err != nil {
				return left, err
			}
			if !leaves {
				continue
			}
		}
		left = append(left, id)
	}
	return left, nil
}

// Remove ends a goal for an operator the way a deleted file does. It reports whether the
// repository still asks for the goal, which brings it back with the next commit.
//
// Taking away what holds durable data needs its approval here as well.
func (s *Server) Remove(goalID, reason, operator string) (bool, error) {
	if err := checkDecision(goalID, reason, operator); err != nil {
		return false, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.leaving[goalID] {
		return false, fmt.Errorf("goal %q is being removed already", goalID)
	}
	_, driven := s.goals[goalID]
	if _, suspended := s.suspended[goalID]; !driven && !suspended {
		return false, fmt.Errorf("goal %q is not being driven; if it was withdrawn, submit it again and then remove it", goalID)
	}
	because := "an operator removed it"
	if reason != "" {
		because += " (" + reason + ")"
	}
	returns := s.fromGit[goalID]
	_, err := s.leave(goalID, "operator:"+operator, because)
	return returns, err
}

// leave has one goal taken away, and reports whether there is anything to do for that.
// The caller holds the mutex.
func (s *Server) leave(id, actor, because string) (bool, error) {
	goal, driven := s.goals[id]
	event := control.Event{
		Type: control.EventGoalLeaving, Actor: actor, GoalID: id,
		Message: because + ", so its route and its copies are taken away",
	}
	if !driven {
		goal = s.suspended[id].goal
		// What it names may be another goal's by now, and stays.
		if control.CheckOwnership(goal, slices.Collect(maps.Values(s.goals))) != nil {
			event.Type = control.EventGoalWithdrawn
			event.Message = because + "; what it names belongs to another goal and stays"
		}
	}
	event.Target = goal.Workload.Name
	err := s.appendDecision(event)
	var unwitnessed *witnessError
	if err != nil && !errors.As(err, &unwitnessed) {
		return false, err
	}
	if event.Type == control.EventGoalWithdrawn {
		s.forget(id)
		return false, err
	}
	s.goals[id], s.leaving[id] = goal, true
	delete(s.suspended, id)
	s.runs.Forget(id)
	s.retries.Forget(id)
	return true, err
}

// gone records that nothing is left of a goal that was taken away.
func (s *Server) gone(goal control.Goal) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.unchanged(goal, true); err != nil {
		return err
	}
	actor := "operator"
	if s.fromGit[goal.ID] {
		actor = SourceGit
	}
	err := s.appendDecision(control.Event{
		Type: control.EventGoalWithdrawn, Kind: control.GoalRemoved, Actor: actor,
		GoalID: goal.ID, Target: goal.Workload.Name,
		Message: "its route and its copies are gone; volumes are kept",
	})
	var unwitnessed *witnessError
	if err != nil && !errors.As(err, &unwitnessed) {
		return err
	}
	s.forget(goal.ID)
	return err
}

// Leaving reports whether a goal is being taken away.
func (s *Server) Leaving(goalID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.leaving[goalID]
}
