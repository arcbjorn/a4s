package server

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/arcbjorn/a4s/control"
)

func webProber(executor *control.MemoryExecutor, allocations ...string) func() control.Prober {
	return func() control.Prober {
		targets := make(map[string]control.ProbeTarget, len(allocations))
		for _, id := range allocations {
			targets[id] = control.ProbeTarget{Allocation: id, Kind: control.ProbeProcess}
		}
		return control.NewMeasuredProber(executor, targets)
	}
}

// Everything the server does on a tick, repeated for a goal with nothing to do.
func TestIdleServerStopsWritingHistory(t *testing.T) {
	path := filepath.Join(t.TempDir(), "events.jsonl")
	server := openServer(t, path)
	if err := server.Submit(testGoal()); err != nil {
		t.Fatal(err)
	}
	executor := control.NewMemoryExecutor(baseWorld())
	probers := webProber(executor, "web-0")
	tick := func(s *Server) {
		t.Helper()
		if err := s.ObserveNodes([]string{"base"}); err != nil {
			t.Fatal(err)
		}
		if err := s.Reconcile("web-public", executorOver{executor}, probers()); err != nil {
			t.Fatal(err)
		}
	}
	tick(server)
	tick(server) // records once that the goal is at rest
	settled := server.Status().Events
	for range 200 {
		tick(server)
	}
	if got := server.Status().Events; got != settled {
		t.Fatalf("200 idle ticks recorded %d events", got-settled)
	}

	// A changed goal is verified again, and history has to say so even when
	// the run reads exactly like the ones before it.
	changed := testGoal()
	changed.Constraints.AllowedNodes = []string{"base"}
	if err := server.Submit(changed); err != nil {
		t.Fatal(err)
	}
	tick(server)
	tick(server)
	events := server.Events()[settled:]
	// The last one says that it is this version of the goal that is met now.
	if len(events) != 4 || events[0].Type != control.EventGoalSubmitted || events[0].Generation != 2 ||
		events[2].Type != control.EventGoalAchieved || events[3].Kind != control.EvidenceGoalStatus {
		t.Fatalf("a changed goal recorded %+v", events)
	}
	settled = server.Status().Events
	if err := server.Close(); err != nil {
		t.Fatal(err)
	}

	// The restart itself is worth one run in the goal's history, and no more.
	restarted := openServer(t, path)
	defer restarted.Close()
	for range 20 {
		tick(restarted)
	}
	if got := restarted.Status().Events; got <= settled || got > settled+4 {
		t.Fatalf("20 ticks after a restart recorded %d events", got-settled)
	}
	diagnosis := restarted.Diagnose("web-public", control.LogDiagnoser{})
	if !diagnosis.Converged {
		t.Fatalf("the shortened history no longer reads as converged: %+v", diagnosis)
	}
}

// Endpoints are built from what is ready across every goal. A server returning
// after its readiness has lapsed has to measure all of them before it lets the
// first goal publish the difference.
func TestMeasureCoversEveryGoalBeforeAnyActs(t *testing.T) {
	path := filepath.Join(t.TempDir(), "events.jsonl")
	first := openServer(t, path)
	other := testGoal()
	other.ID, other.Workload.Name = "api-internal", "api"
	executor := control.NewMemoryExecutor(baseWorld())
	probers := webProber(executor, "web-0", "api-0")
	for _, goal := range []control.Goal{testGoal(), other} {
		if err := first.Submit(goal); err != nil {
			t.Fatal(err)
		}
		if err := first.Reconcile(goal.ID, executorOver{executor}, probers()); err != nil {
			t.Fatal(err)
		}
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}

	restarted := openServer(t, path)
	defer restarted.Close()
	// Everything the log knows about readiness has run out.
	lapsed := time.Now().Add(-time.Hour)
	for _, id := range []string{"web-0", "api-0"} {
		evidence := control.Evidence{Kind: control.EvidenceAllocationReady, Target: id,
			Source: "node:base", ObservedAt: lapsed, ExpiresAt: lapsed.Add(time.Second),
			Observed: map[string]string{"ready": "true"}}
		if err := restarted.projector.Project(evidence); err != nil {
			t.Fatal(err)
		}
	}
	for _, goal := range []control.Goal{testGoal(), other} {
		if err := restarted.Submit(goal); err != nil {
			t.Fatal(err)
		}
	}
	actions := func() int {
		count := 0
		for _, event := range restarted.Events() {
			if event.Type == control.EventActionDispatched {
				count++
			}
		}
		return count
	}
	before := actions()
	if err := restarted.Measure(probers); err != nil {
		t.Fatal(err)
	}
	for id, allocation := range restarted.World().Allocations {
		if !allocation.ReadyAt(time.Now()) {
			t.Fatalf("%s was not measured", id)
		}
	}
	if got := actions(); got != before {
		t.Fatalf("measuring dispatched %d actions", got-before)
	}
}

func TestGoalsAreDrivenInAStableOrder(t *testing.T) {
	server := openServer(t, filepath.Join(t.TempDir(), "events.jsonl"))
	defer server.Close()
	for _, id := range []string{"c", "a", "d", "b"} {
		goal := testGoal()
		goal.ID, goal.Workload.Name = "goal-"+id, "web-"+id
		if err := server.Submit(goal); err != nil {
			t.Fatal(err)
		}
	}
	for range 20 {
		var ids []string
		for _, goal := range server.Goals() {
			ids = append(ids, goal.ID)
		}
		if got := strings.Join(ids, " "); got != "goal-a goal-b goal-c goal-d" {
			t.Fatalf("goals came back as %s", got)
		}
	}
}
