package main

import (
	"bytes"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/arcbjorn/a4s/control"
)

func TestSettlingWaitsForKnownNodes(t *testing.T) {
	known := control.World{Nodes: map[string]*control.Node{"a": {ID: "a"}, "b": {ID: "b"}}}
	for _, test := range []struct {
		name      string
		since     time.Duration
		connected []string
		want      bool
	}{
		{"nothing back yet", 5 * time.Second, nil, true},
		{"one still missing", 5 * time.Second, []string{"a"}, true},
		{"a stranger does not stand in for a known node", 5 * time.Second, []string{"a", "c"}, true},
		{"all back", 5 * time.Second, []string{"b", "a"}, false},
		{"a dead node cannot hold the server forever", nodeSettlePeriod, []string{"a"}, false},
	} {
		if got := settling(test.since, known, test.connected); got != test.want {
			t.Errorf("%s: settling = %v, want %v", test.name, got, test.want)
		}
	}
	known.Nodes["b"].Cordoned = true
	if settling(0, known, []string{"a"}) {
		t.Error("waited for a node that is out of service")
	}
	// What a cordoned node still holds would be replaced if it were judged gone.
	known.Allocations = map[string]*control.Allocation{"web-0": {ID: "web-0", Node: "b"}}
	if !settling(0, known, []string{"a"}) {
		t.Error("did not wait for a cordoned node that still holds work")
	}
	if settling(0, control.World{}, nil) {
		t.Error("a server that knows no nodes has nothing to wait for")
	}
}

func TestOutcomeIsLoggedWhenItChanges(t *testing.T) {
	var out bytes.Buffer
	outcomes := outcomeLog{logger: slog.New(slog.NewTextHandler(&out, nil)), last: map[string]string{}}
	for range 5 {
		outcomes.report("web", slog.LevelInfo, "goal converged", slog.Int("allocations", 1))
		outcomes.report("api", slog.LevelInfo, "goal converged", slog.Int("allocations", 1))
	}
	outcomes.report("web", slog.LevelWarn, "reconcile failed", slog.Any("error", errors.New("node away")))
	outcomes.report("web", slog.LevelInfo, "goal converged", slog.Int("allocations", 1))
	if got := strings.Count(out.String(), "\n"); got != 4 {
		t.Fatalf("logged %d lines, want 4:\n%s", got, out.String())
	}
	if !strings.Contains(out.String(), `level=WARN msg="reconcile failed" goal=web error="node away"`) {
		t.Fatalf("the failure lost its level or cause:\n%s", out.String())
	}
}
