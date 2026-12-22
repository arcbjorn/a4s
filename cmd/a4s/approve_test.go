package main

import (
	"strings"
	"testing"
)

// A retired node leaves the inventory but not history.
func TestServerStartsWithoutARemovedNode(t *testing.T) {
	log := recordedLog(t)
	stdout := mustRun(t, "server", "--event-log", log, "--status")
	if !strings.Contains(stdout, "1 allocations") || !strings.Contains(stdout, "not in the inventory, but in history: base") {
		t.Fatalf("unexpected status %q", stdout)
	}
	if stdout := mustRun(t, "server", "--event-log", log, "--file", example("web-service.json"), "--status"); strings.Contains(stdout, "not in the inventory") {
		t.Fatalf("a described node was reported missing: %q", stdout)
	}
}
