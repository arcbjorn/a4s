package main

import (
	"testing"
	"time"

	"github.com/arcbjorn/a4s/control"
)

func TestSettlingWaitsForKnownNodes(t *testing.T) {
	known := map[string]*control.Node{"a": {ID: "a"}, "b": {ID: "b"}}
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
	if settling(0, nil, nil) {
		t.Error("a server that knows no nodes has nothing to wait for")
	}
}
