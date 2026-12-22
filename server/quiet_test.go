package server

import (
	"path/filepath"
	"strings"
	"testing"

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
	if err := server.Close(); err != nil {
		t.Fatal(err)
	}

	// The restart itself is worth one run in the goal's history, and no more.
	restarted := openServer(t, path)
	defer restarted.Close()
	if err := restarted.Submit(testGoal()); err != nil {
		t.Fatal(err)
	}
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
