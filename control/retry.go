package control

import (
	"errors"
	"fmt"
	"sync"
	"time"
)

// Retries paces actions that keep failing.
//
// Goals are driven every few seconds, so an image registry that is down or a
// node that refuses an action would be asked again each time, and every attempt
// is recorded in a log that never shrinks. An action that failed is left alone
// for a while instead, for twice as long after each failure in a row.
//
// This is not the backoff the world holds. That one is evidence: a workload was
// observed failing. Here an action could not be carried out, which says nothing
// certain about the host, so it is remembered only in memory. A restarted server
// tries again at once.
//
// The zero value is ready to use, and a nil one paces nothing.
type Retries struct {
	mu      sync.Mutex
	failing map[retryKey]*retryState
}

type retryKey struct {
	goal   string
	kind   ActionKind
	node   string
	target string
}

type retryState struct {
	Backoff
	reason string
	// carried counts the failures of attempts that reached the node.
	carried int
}

func keyFor(goalID string, action Action) retryKey {
	return retryKey{goal: goalID, kind: action.Kind, node: action.Node, target: action.Target}
}

// failed records that an action could not be carried out.
func (r *Retries) failed(goalID string, action Action, at time.Time, reason error) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.failing == nil {
		r.failing = make(map[retryKey]*retryState)
	}
	for key, state := range r.failing {
		// Nobody has tried this for a long time, so it is not failing any more
		// as far as anyone knows. A restart that was given up is not tried any more, and
		// that must not be forgotten for it.
		if at.Sub(state.Until) > MaxBackoff && key.kind != ActionRestartAllocation {
			delete(r.failing, key)
		}
	}
	key := keyFor(goalID, action)
	state := r.failing[key]
	if state == nil {
		state = &retryState{}
		r.failing[key] = state
	}
	state.Failures++
	var unsent *NotSent
	if !errors.As(reason, &unsent) {
		state.carried++
	}
	state.LastFailure, state.Until = at, at.Add(backoffFor(state.Failures))
	state.reason = reason.Error()
}

// succeeded forgets the failures of an action that has now been carried out.
// Creating or deleting a target makes it a new one, so that clears everything
// that failed on what it was.
func (r *Retries) succeeded(goalID string, action Action) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.failing, keyFor(goalID, action))
	if action.Kind != ActionCreateAllocation && action.Kind != ActionDeleteAllocation {
		return
	}
	for key := range r.failing {
		if key.goal == goalID && key.target == action.Target {
			delete(r.failing, key)
		}
	}
}

// Forget drops what failed for a goal. An operator who changed it expects the
// change to be tried now.
func (r *Retries) Forget(goalID string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for key := range r.failing {
		if key.goal == goalID {
			delete(r.failing, key)
		}
	}
}

// failures returns how often a node has failed to carry an action out since it last did,
// and why the last time. What was never sent to it does not count.
func (r *Retries) failures(goalID string, action Action) (int, string) {
	if r == nil {
		return 0, ""
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	state := r.failing[keyFor(goalID, action)]
	if state == nil {
		return 0, ""
	}
	return state.carried, state.reason
}

// held reports the first of these actions that is not due to be tried again.
func (r *Retries) held(goalID string, now time.Time, actions ...Action) error {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, action := range actions {
		state := r.failing[keyFor(goalID, action)]
		if state == nil || !state.Active(now) {
			continue
		}
		return fmt.Errorf("%s of %q on node %q failed %d times, next attempt at %s: %s",
			action.Kind, action.Target, action.Node, state.Failures,
			state.Until.UTC().Format(time.RFC3339), state.reason)
	}
	return nil
}
