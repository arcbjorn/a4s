package control

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"time"
)

// Several goals at a time, and one decision at a time.
//
// Goals share nodes, and what is right for one depends on the others: whether there is
// room, how many copies may be stopped, which names and rules a node has. A plan is
// judged against one revision of the world, so two that were made at the same moment
// could each be right and together be wrong.
//
// So a goal decides and acts only while it has the turn. It gives the turn away for what
// takes long and changes nothing the others count on: pulling an image, starting what is
// placed already, moving data, and asking whether something serves. What it finds
// afterwards may be another world, and every further action is authorized against that
// one, as stillAuthorized does in any case.

// yields lists the actions during which others go on. Creating a copy is not among them,
// because it changes what the others count on, and stopping one is not either: the next
// goal has to see it before it decides whether to stop another. The room for a copy whose
// image is still being pulled is kept for it, see LeaseManager.reserve.
var yields = map[ActionKind]bool{
	ActionPullImage:       true,
	ActionStartAllocation: true,
	ActionStartInit:       true,
	ActionSnapshotVolume:  true,
	ActionRestoreSnapshot: true,
	ActionBackupSnapshot:  true,
	ActionVerifyBackup:    true,
	ActionTransferVolume:  true,
	ActionPruneSnapshots:  true,
	ActionDatabaseBackup:  true,
	ActionCollectImages:   true,
}

// yield gives the turn away while something runs.
func (e *Engine) yield(run func()) {
	if e.Turn == nil {
		run()
		return
	}
	e.Turn.Unlock()
	defer e.Turn.Lock()
	run()
}

// Interrupted reports that a goal took longer than it may, or that the server is
// stopping. What was done until then stands, and the next run starts from there.
type Interrupted struct {
	GoalID string
	Reason error
}

func (e *Interrupted) Error() string {
	return fmt.Sprintf("goal %q was not driven to its end: %v", e.GoalID, e.Reason)
}

func (e *Interrupted) Unwrap() error { return e.Reason }

// interrupted returns why the run has to end, or nil.
func (e *Engine) interrupted(goalID string) error {
	if e.Context == nil || e.Context.Err() == nil {
		return nil
	}
	return &Interrupted{GoalID: goalID, Reason: context.Cause(e.Context)}
}

// execute carries out one action. It gives the turn away for one that takes long, and
// the action itself is given up when the run is, if it is one that can be.
func (e *Engine) execute(action Action) (evidence Evidence, err error) {
	run := func() {
		if executor, ok := e.Executor.(ContextExecutor); ok && e.Context != nil {
			evidence, err = executor.ExecuteContext(e.Context, action)
			return
		}
		evidence, err = e.Executor.Execute(action)
	}
	if yields[action.Kind] {
		e.yield(run)
	} else {
		run()
	}
	return evidence, err
}

// probe takes one measurement while others go on, and returns the world as it is then.
//
// Another goal can keep the turn for as long as a stop takes, and that is as long as a
// measurement is good for. One that has run out in the meantime is taken again, without
// giving the turn away.
func (e *Engine) probe(prober Prober, world World, check Check) (evidence Evidence, ok bool, after World) {
	if e.Turn == nil {
		evidence, ok = prober.Probe(world, check)
		return evidence, ok, world
	}
	e.yield(func() { evidence, ok = prober.Probe(world, check) })
	after = e.observedWorld()
	if ok && !evidence.ExpiresAt.IsZero() && !after.Now().Before(evidence.ExpiresAt) {
		evidence, ok = prober.Probe(after, check)
		after = e.observedWorld()
	}
	return evidence, ok, after
}

// sameCopy reports whether a measurement of a copy is still about the one there is. While
// it was taken, its own goal may have stopped it, or replaced it under the same name.
func sameCopy(before, after *Allocation) bool {
	return before != nil && after != nil && after.Phase == before.Phase && after.UID == before.UID &&
		after.CreatedAt.Equal(before.CreatedAt) && after.Node == before.Node && after.Address == before.Address
}

// PlanTurn is a lock that says how long somebody has been holding it, for a server to
// notice when nothing is decided any more.
type PlanTurn struct {
	turn sync.Mutex

	mu    sync.Mutex
	since time.Time
}

func (t *PlanTurn) Lock() {
	t.turn.Lock()
	t.mu.Lock()
	t.since = time.Now()
	t.mu.Unlock()
}

func (t *PlanTurn) Unlock() {
	t.mu.Lock()
	t.since = time.Time{}
	t.mu.Unlock()
	t.turn.Unlock()
}

// Held returns for how long the turn has been with one goal, and zero if it is free.
func (t *PlanTurn) Held(now time.Time) time.Duration {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.since.IsZero() {
		return 0
	}
	return now.Sub(t.since)
}

// Urgent reports whether what a goal needs cannot wait behind a deployment: it is due, it
// serves less than it did, or it only has to be looked at. What is left is a change that
// somebody asked for while what there was goes on, and that may begin with an image that
// takes an hour to arrive.
func Urgent(goal Goal, world World) bool {
	effective, _, _ := CompensatedGoal(goal, world)
	present := false
	for _, node := range world.Nodes {
		if node.Healthy && !slices.ContainsFunc(effective.Workload.images(), func(image string) bool { return !node.Images[image] }) {
			present = true
			break
		}
	}
	if effective.Workload.Schedule != nil || effective.leaving() {
		return present || effective.leaving()
	}
	serving := 0
	now := world.Now()
	for _, allocation := range world.Allocations {
		if allocation.Workload == effective.Workload.Name && allocation.ReadyAt(now) {
			serving++
		}
	}
	served := world.KnownGood[effective.Workload.Name] != ""
	if served && serving < effective.Workload.Replicas {
		return true
	}
	return served && present && len(driftedAllocations(effective, world)) == 0
}
