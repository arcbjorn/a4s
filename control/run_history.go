package control

import (
	"crypto/sha256"
	"fmt"
	"sync"
)

// RunHistory remembers what the latest run of each goal recorded, so that a
// run which only repeats it can be left out of durable history.
//
// Goals are driven continuously. A converged goal finds nothing to do every few
// seconds and a blocked one finds the same obstacle, and recording each run
// filled the log with copies of one fact: about 34,000 events a day for every
// goal at rest. History is loaded and verified in full at every start and never
// shrinks, so that growth is paid for indefinitely, and it buries the entries
// somebody would want to find.
//
// It holds nothing that has to survive. After a restart each goal's first run
// is recorded, which marks the restart in the goal's own history.
type RunHistory struct {
	mu   sync.Mutex
	last map[string][sha256.Size]byte
}

// NewRunHistory returns an empty history, for which every run is news.
func NewRunHistory() *RunHistory {
	return &RunHistory{last: make(map[string][sha256.Size]byte)}
}

// repeats reports whether these events say what the goal's last run said, and
// remembers them if they do not.
func (h *RunHistory) repeats(goalID string, events []Event) bool {
	digest := digestRun(events)
	h.mu.Lock()
	defer h.mu.Unlock()
	if previous, ok := h.last[goalID]; ok && previous == digest {
		return true
	}
	h.last[goalID] = digest
	return false
}

// forget makes the goal's next run news, whatever it says.
func (h *RunHistory) forget(goalID string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.last, goalID)
}

// digestRun summarizes what a run said, leaving out what differs between two
// runs that said the same thing: sequence, time, world revision, and the
// proposal id, which contains the revision.
func digestRun(events []Event) [sha256.Size]byte {
	hash := sha256.New()
	for _, event := range events {
		fmt.Fprintf(hash, "%q %q %q %q %q %q\n", event.Type, event.Actor,
			event.Kind, event.Target, event.ActionID, event.Message)
	}
	return [sha256.Size]byte(hash.Sum(nil))
}

// commentary reports whether an event explains a decision, as opposed to
// recording an effect or an observation the world is rebuilt from.
//
// Listed by name so a new event type is written at once until somebody decides
// that losing a repeat of it is harmless.
func (event Event) commentary() bool {
	if event.Evidence != nil {
		return false
	}
	switch event.Type {
	case EventGoalAccepted, EventGoalAchieved, EventGoalBlocked, EventGoalCompensating,
		EventProposalCreated, EventProposalApproved, EventProposalDenied:
		return true
	default:
		return false
	}
}
