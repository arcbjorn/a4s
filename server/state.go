package server

import (
	"net/http"

	"github.com/arcbjorn/a4s/control"
)

// GoalState is one goal as somebody asks about it: what was asked for, which version of it
// that is, and how it is.
type GoalState struct {
	Goal control.Goal `json:"goal"`
	// Generation counts the versions of the goal. An approval names the one it is for.
	Generation uint64 `json:"generation"`
	// Leaving says that the goal is being taken away.
	Leaving bool `json:"leaving,omitempty"`
	// Suspended says why a goal in history is not driven. Nothing in Status is about now.
	Suspended string `json:"suspended,omitempty"`
	// Status is what the last run found out. It is nil before the first one, and about an
	// older version for as long as its generation is another than the goal's.
	Status *control.GoalStatus `json:"status,omitempty"`
}

// GoalState returns the state of one goal that is driven or suspended.
func (s *Server) GoalState(goalID string) (GoalState, bool) {
	world := s.projector.World()
	s.mu.Lock()
	defer s.mu.Unlock()
	goal, driven := s.goals[goalID]
	state := GoalState{Leaving: s.leaving[goalID], Status: world.Goals[goalID]}
	if held, suspended := s.suspended[goalID]; !driven {
		if !suspended {
			return GoalState{}, false
		}
		goal, state.Suspended = held.goal, held.reason
	}
	state.Goal, state.Generation = goal.Clone(), goal.Generation
	return state, true
}

func (a *API) goalState(writer http.ResponseWriter, request *http.Request, _ RequestEnvelope) {
	state, known := a.server.GoalState(request.PathValue("goal"))
	if !known {
		http.Error(writer, "no such goal is driven", http.StatusNotFound)
		return
	}
	writeJSON(writer, http.StatusOK, state)
}
