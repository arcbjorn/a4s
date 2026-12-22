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
	runs.forget("a")
	if runs.repeats("a", blocked("no capacity")) {
		t.Fatal("a forgotten run was remembered")
	}
}
