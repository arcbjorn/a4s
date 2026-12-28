package server

import (
	"maps"
	"net/http"
	"slices"
	"time"

	"github.com/arcbjorn/a4s/control"
	"github.com/arcbjorn/a4s/operatorapi"
)

// GoalState is one goal as somebody asks about it: what was asked for, which version of it
// that is, and how it is.
type GoalState struct {
	Goal control.Goal `json:"goal"`
	// Generation counts the versions of the goal. An approval names the one it is for.
	Generation uint64 `json:"generation"`
	// AcceptedAt is since when its schedule applies. A run for an earlier time was one of
	// another version.
	AcceptedAt time.Time `json:"accepted_at,omitzero"`
	// Leaving says that the goal is being taken away.
	Leaving bool `json:"leaving,omitempty"`
	// Suspended says why a goal in history is not driven. Nothing in Status is about now.
	Suspended string `json:"suspended,omitempty"`
	// Status is what the last run found out. It is nil before the first one, and about an
	// older version for as long as its generation is another than the goal's.
	Status *control.GoalStatus `json:"status,omitempty"`
	// Serving of Wanted copies serve, and Nodes are where there are any.
	Serving int      `json:"serving"`
	Wanted  int      `json:"wanted"`
	Nodes   []string `json:"nodes,omitempty"`
	// Job is the latest run, for a goal with a schedule.
	Job *control.JobRun `json:"job,omitempty"`
}

// GoalState returns the state of one goal that is driven or suspended.
func (s *Server) GoalState(goalID string) (GoalState, bool) {
	return s.goalState(goalID, s.View())
}

func (s *Server) goalState(goalID string, world control.World) (GoalState, bool) {
	s.mu.Lock()
	goal, driven := s.goals[goalID]
	state := GoalState{Leaving: s.leaving[goalID], Status: world.Goals[goalID]}
	held, suspended := s.suspended[goalID]
	s.mu.Unlock()
	if !driven {
		if !suspended {
			return GoalState{}, false
		}
		goal, state.Suspended = held.goal, held.reason
	}
	state.Goal, state.Generation, state.Job = goal.Clone(), goal.Generation, world.Jobs[goal.Workload.Name]
	state.AcceptedAt = goal.AcceptedAt
	state.Serving, state.Wanted, state.Nodes = control.Copies(goal, world)
	return state, true
}

// GoalStates returns the state of every goal that is driven or suspended, by name.
func (s *Server) GoalStates() []GoalState {
	s.mu.Lock()
	names := slices.Collect(maps.Keys(s.goals))
	for name := range s.suspended {
		if _, driven := s.goals[name]; !driven {
			names = append(names, name)
		}
	}
	s.mu.Unlock()
	slices.Sort(names)
	world := s.View()
	states := make([]GoalState, 0, len(names))
	for _, name := range names {
		// One that ended in the meantime has none.
		if state, there := s.goalState(name, world); there {
			states = append(states, state)
		}
	}
	return states
}

func (a *API) goalStates(writer http.ResponseWriter, _ *http.Request, _ operatorapi.RequestEnvelope) {
	writeJSON(writer, http.StatusOK, a.server.GoalStates())
}

func (a *API) goalState(writer http.ResponseWriter, request *http.Request, _ operatorapi.RequestEnvelope) {
	state, known := a.server.GoalState(request.PathValue("goal"))
	if !known {
		http.Error(writer, "no such goal is driven", http.StatusNotFound)
		return
	}
	writeJSON(writer, http.StatusOK, state)
}
