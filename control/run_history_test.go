package control

import (
	"errors"
	"strings"
	"testing"
	"time"
)

// recordingSink keeps what the engine made durable, and can refuse to.
type recordingSink struct {
	events []Event
	fail   error
}

func (s *recordingSink) NextSequence() uint64 { return uint64(len(s.events) + 1) }
func (s *recordingSink) Append(event Event) error {
	if s.fail != nil {
		return s.fail
	}
	s.events = append(s.events, event)
	return nil
}

func (s *recordingSink) types() []string {
	kinds := make([]string, 0, len(s.events))
	for _, event := range s.events {
		kinds = append(kinds, string(event.Type))
	}
	return kinds
}

// readyProber measures every allocation as ready, or as not, at a chosen time.
type readyProber struct {
	now   *time.Time
	ready *bool
}

func (p readyProber) Probe(_ World, check Check) (Evidence, bool) {
	value := "false"
	if *p.ready {
		value = "true"
	}
	return Evidence{
		Kind: EvidenceAllocationReady, Target: check.Target, Source: "node:node-a",
		ObservedAt: *p.now, ExpiresAt: p.now.Add(DefaultReadinessTTL),
		Observed: map[string]string{"ready": value},
	}, true
}

type quietRig struct {
	goal      Goal
	projector *DurableProjector
	sink      *recordingSink
	runs      *RunHistory
	now       time.Time
	ready     bool
	agents    []Agent
	executor  Executor
}

// ReplayEvidence makes what the rig recorded usable for rebuilding a world.
func (s *recordingSink) ReplayEvidence() ([]Evidence, error) {
	var evidence []Evidence
	for _, event := range s.events {
		if event.Evidence != nil {
			evidence = append(evidence, *event.Evidence)
		}
	}
	return evidence, nil
}

// brokenExecutor accepts nothing.
type brokenExecutor struct{}

func (brokenExecutor) Execute(Action) (Evidence, error) {
	return Evidence{}, errors.New("disk is read-only")
}

func newQuietRig(t *testing.T, change func(*World)) *quietRig {
	t.Helper()
	world := remediationWorld()
	world.Allocations["web-0"].ReadyExpiresAt = world.ObservedAt.Add(DefaultReadinessTTL)
	world.Allocations["web-0"].ReadySince = world.ObservedAt
	world.KnownGood = map[string]string{"web": spreadImage}
	if change != nil {
		change(&world)
	}
	projector, err := NewDurableProjector(world, nil)
	if err != nil {
		t.Fatal(err)
	}
	return &quietRig{
		goal: spreadGoal(1, 0), projector: projector, sink: &recordingSink{},
		runs: NewRunHistory(), now: world.ObservedAt, ready: true,
	}
}

// tick runs one reconciliation five seconds after the last, as the server does,
// with an engine that remembers nothing itself.
func (r *quietRig) tick() error {
	r.now = r.now.Add(5 * time.Second)
	executor := r.executor
	if executor == nil {
		executor = NewMemoryExecutor(r.projector.World())
	}
	engine := NewEngineWith(executor, r.projector, r.agents...)
	engine.now = func() time.Time { return r.now }
	engine.Runs = r.runs
	engine.WithEventSink(r.sink)
	engine.WithProbers(readyProber{now: &r.now, ready: &r.ready})
	return engine.Run(r.goal, 3)
}

// A goal at rest used to add two events a tick and a readiness renewal every
// fifteen seconds, forever.
func TestGoalAtRestStopsWritingHistory(t *testing.T) {
	rig := newQuietRig(t, nil)
	for range 720 { // an hour
		if err := rig.tick(); err != nil {
			t.Fatal(err)
		}
	}
	if got := strings.Join(rig.sink.types(), " "); got != "goal.accepted goal.achieved" {
		t.Fatalf("an hour at rest recorded: %s", got)
	}
	allocation := rig.projector.World().Allocations["web-0"]
	if !allocation.ReadyAt(rig.now) || allocation.ReadyFor(rig.now) < 59*time.Minute {
		t.Fatalf("readiness was not carried: ready for %s", allocation.ReadyFor(rig.now))
	}
}

// The change is what history is for, and so is what the goal says after it.
func TestChangeAfterRestIsRecordedInFull(t *testing.T) {
	rig := newQuietRig(t, nil)
	for range 10 {
		if err := rig.tick(); err != nil {
			t.Fatal(err)
		}
	}
	rig.sink.events = nil

	rig.ready = false
	for range 5 {
		if err := rig.tick(); err == nil {
			t.Fatal("an unready workload satisfied its goal")
		}
	}
	want := "goal.accepted observation.recorded goal.blocked goal.accepted goal.blocked"
	if got := strings.Join(rig.sink.types(), " "); got != want {
		t.Fatalf("failing recorded: %s\nwant: %s", got, want)
	}
	diagnosis := LogDiagnoser{}.Diagnose(rig.goal.ID, rig.sink.events, rig.projector.World())
	if diagnosis.Converged {
		t.Fatal("the diagnosis reads a blocked goal as converged")
	}

	rig.sink.events = nil
	rig.ready = true
	for range 5 {
		if err := rig.tick(); err != nil {
			t.Fatal(err)
		}
	}
	want = "goal.accepted observation.recorded goal.achieved goal.accepted goal.achieved"
	if got := strings.Join(rig.sink.types(), " "); got != want {
		t.Fatalf("recovering recorded: %s\nwant: %s", got, want)
	}
}

// A run can fail after doing something and the next find nothing wrong. If that
// next run were taken for a repeat of the ones before the failure, history would
// go on saying the goal is blocked.
func TestReturnToRestIsRecordedAfterAFailedRun(t *testing.T) {
	rig := newQuietRig(t, func(world *World) {
		world.Nodes["node-b"].Images = map[string]bool{spreadImage: true}
	})
	rig.agents, rig.executor = []Agent{PlacementAgent{}}, brokenExecutor{}
	for range 3 {
		if err := rig.tick(); err != nil {
			t.Fatal(err)
		}
	}
	rig.goal = spreadGoal(2, 0)
	if err := rig.tick(); err == nil || !strings.Contains(err.Error(), "read-only") {
		t.Fatalf("want the second replica to fail, got %v", err)
	}
	rig.goal = spreadGoal(1, 0)
	if err := rig.tick(); err != nil {
		t.Fatal(err)
	}
	if last := rig.sink.events[len(rig.sink.events)-1]; last.Type != EventGoalAchieved {
		t.Fatalf("history ends with %s, but the goal is satisfied", last.Type)
	}
}

// An authorization written after the dispatch it allowed, or lost because the
// process died between the two, would leave an action nobody approved.
func TestAuthorizationIsRecordedBeforeItsDispatch(t *testing.T) {
	rig := newQuietRig(t, func(world *World) {
		world.Allocations["web-0"].Phase = AllocationStopped
		world.Allocations["web-0"].Ready = false
	})
	rig.agents = []Agent{RemediationAgent{}}
	_ = rig.tick()
	got := strings.Join(rig.sink.types(), " ")
	want := "goal.accepted proposal.created proposal.approved action.dispatched action.completed"
	if !strings.HasPrefix(got, want) {
		t.Fatalf("recorded: %s\nwant it to begin: %s", got, want)
	}
	for i, event := range rig.sink.events {
		if event.Sequence != uint64(i+1) || event.At.IsZero() {
			t.Fatalf("event %d is out of sequence or undated: %+v", i, event)
		}
	}
}

// A run whose explanation could not be written has not been recorded, so the
// next one must not be taken for a repeat of it.
func TestUnwrittenRunIsNotRemembered(t *testing.T) {
	rig := newQuietRig(t, nil)
	rig.sink.fail = errors.New("disk full")
	if err := rig.tick(); err == nil || !strings.Contains(err.Error(), "disk full") {
		t.Fatalf("a failed write was not reported: %v", err)
	}
	rig.sink.fail = nil
	if err := rig.tick(); err != nil {
		t.Fatal(err)
	}
	if len(rig.sink.events) != 2 {
		t.Fatalf("the run after a failed write recorded %v", rig.sink.types())
	}
}

func TestRunHistoryTellsRunsApart(t *testing.T) {
	blocked := func(message string) []Event {
		return []Event{{Type: EventGoalAccepted}, {Type: EventGoalBlocked, Message: message}}
	}
	runs := NewRunHistory()
	if runs.repeats("a", blocked("no capacity")) {
		t.Fatal("a first run was a repeat")
	}
	repeat := blocked("no capacity")
	repeat[1].Sequence, repeat[1].WorldRevision, repeat[1].ProposalID, repeat[1].At = 9, 9, "agent-r9", time.Now()
	if !runs.repeats("a", repeat) {
		t.Fatal("the same outcome at another revision was news")
	}
	if runs.repeats("b", blocked("no capacity")) {
		t.Fatal("one goal's run was taken for another's")
	}
	if runs.repeats("a", blocked("node is cordoned")) {
		t.Fatal("a new obstacle was a repeat")
	}
	if runs.repeats("a", blocked("no capacity")) {
		t.Fatal("an obstacle that came back was a repeat")
	}
	runs.Forget("a")
	if runs.repeats("a", blocked("no capacity")) {
		t.Fatal("a forgotten run was remembered")
	}
}

// During a rollout the length of a healthy run and the last version seen
// serving decide what happens next, and both have to survive a restart.
func TestRenewalsAreRecordedDuringARollout(t *testing.T) {
	const previous = "registry.example/web@sha256:dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd"
	rig := newQuietRig(t, func(world *World) {
		old := *world.Allocations["web-0"]
		old.ID, old.Replica, old.Node, old.Image = "web-1", 1, "node-b", previous
		world.Allocations["web-1"] = &old
	})
	base := rig.projector.World()
	for range 12 {
		_ = rig.tick()
	}
	live := rig.projector.World()
	restarted, err := NewDurableProjector(base, rig.sink)
	if err != nil {
		t.Fatal(err)
	}
	replayed := restarted.World()
	for _, id := range []string{"web-0", "web-1"} {
		held := replayed.Allocations[id].ReadyFor(rig.now)
		if want := live.Allocations[id].ReadyFor(rig.now); held != want || held != time.Minute {
			t.Fatalf("%s: a restart remembers %s of a hold that has lasted %s", id, held, want)
		}
	}
	if replayed.KnownGood["web"] != live.KnownGood["web"] {
		t.Fatalf("a restart would roll back to %s instead of %s",
			replayed.KnownGood["web"], live.KnownGood["web"])
	}
}

func TestExtendReadinessRefusesAnyOtherChange(t *testing.T) {
	start := remediationWorld().ObservedAt
	extend := func(change func(*World), evidence func(*Evidence)) (bool, World) {
		t.Helper()
		rig := newQuietRig(t, change)
		observation := Evidence{
			Kind: EvidenceAllocationReady, Target: "web-0", Source: "node:node-a",
			ObservedAt: start.Add(20 * time.Second), ExpiresAt: start.Add(50 * time.Second),
			Observed: map[string]string{"ready": "true"},
		}
		if evidence != nil {
			evidence(&observation)
		}
		before := rig.projector.World()
		extended := rig.projector.ExtendReadiness(observation)
		after := rig.projector.World()
		if after.Revision != before.Revision {
			t.Fatal("an extension moved the revision")
		}
		if held := after.Allocations["web-0"]; !extended && held != nil &&
			!held.ReadyExpiresAt.Equal(before.Allocations["web-0"].ReadyExpiresAt) {
			t.Fatal("a refused extension took effect")
		}
		return extended, after
	}

	if ok, world := extend(nil, nil); !ok ||
		!world.Allocations["web-0"].ReadyExpiresAt.Equal(start.Add(50*time.Second)) {
		t.Fatal("a plain renewal was refused")
	}
	for name, test := range map[string]struct {
		world    func(*World)
		evidence func(*Evidence)
	}{
		"unknown allocation": {evidence: func(e *Evidence) { e.Target = "web-9" }},
		"not ready":          {evidence: func(e *Evidence) { e.Observed["ready"] = "false" }},
		"never expires":      {evidence: func(e *Evidence) { e.ExpiresAt = time.Time{} }},
		"earlier expiry":     {evidence: func(e *Evidence) { e.ExpiresAt = start.Add(time.Second) }},
		"already lapsed":     {evidence: func(e *Evidence) { e.ObservedAt = start.Add(DefaultReadinessTTL) }},
		"never held":         {world: func(w *World) { w.Allocations["web-0"].Ready = false }},
		"clears a backoff":   {world: func(w *World) { w.Backoff = map[string]*Backoff{"web-0": {Failures: 1}} }},
		"new known good":     {world: func(w *World) { w.KnownGood["web"] = "another" }},
	} {
		if ok, _ := extend(test.world, test.evidence); ok {
			t.Errorf("%s: extended without being recorded", name)
		}
	}
}
