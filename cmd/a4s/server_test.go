package main

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Flags a serving run needs are checked before the event log is touched.
func TestServerValidatesFlagsBeforeOpeningTheLog(t *testing.T) {
	for name, args := range map[string][]string{
		"environment": {"--listen", "127.0.0.1:0", "--signing-key", "k", "--node-keys", "d"},
		"listen ":     {"--environment", "test", "--file", example("web-service.json")},
		"signing-key": {"--environment", "test", "--listen", "127.0.0.1:0"},
		"git-mirror":  {"--environment", "test", "--listen", "127.0.0.1:0", "--signing-key", "k", "--node-keys", "d", "--git-remote", "r"},
	} {
		t.Run(name, func(t *testing.T) {
			log := filepath.Join(t.TempDir(), "events.db")
			_, _, err := runCLI(t, append([]string{"server", "--event-log", log}, args...)...)
			if err == nil || !strings.Contains(err.Error(), name) {
				t.Fatalf("want something about the missing %s, got %v", name, err)
			}
			if _, statErr := os.Stat(log); !os.IsNotExist(statErr) {
				t.Fatalf("the event log was created before the flags were checked (%v)", err)
			}
		})
	}
}

func TestServerStatusReportsRecoveredState(t *testing.T) {
	log := recordedLog(t)
	stdout := mustRun(t, "server", "--event-log", log, "--file", example("web-service.json"), "--status")
	if !strings.HasPrefix(stdout, "recovered revision ") || !strings.Contains(stdout, "2 nodes") {
		t.Fatalf("unexpected status output %q", stdout)
	}
}

// A machine is set up before anything runs on it, so its inventory has no goal.
// A goal that is there and wrong is still refused.
func TestInventoryNeedsNoGoal(t *testing.T) {
	const world = `"world": {"revision": 0, "nodes": {"base": {"id": "base", "capacity": {"cpu_millis": 500, "memory_mb": 128}, "healthy": true}}}`
	for name, test := range map[string]struct {
		content string
		valid   bool
	}{
		"nodes only":        {`{` + world + `}`, true},
		"empty goal":        {`{"goal": {}, ` + world + `}`, false},
		"misspelled goal":   {`{"gaol": {}, ` + world + `}`, false},
		"no nodes":          {`{"world": {"revision": 0, "nodes": {}}}`, false},
		"node without size": {`{"world": {"revision": 0, "nodes": {"base": {"id": "base"}}}}`, false},
	} {
		path := filepath.Join(t.TempDir(), "inventory.json")
		if err := os.WriteFile(path, []byte(test.content), 0o600); err != nil {
			t.Fatal(err)
		}
		inventory, goal, err := loadInventory(path)
		if (err == nil) != test.valid {
			t.Errorf("%s: %v", name, err)
		}
		if test.valid && (goal != nil || inventory.Nodes["base"] == nil) {
			t.Errorf("%s: goal %v, nodes %v", name, goal, inventory.Nodes)
		}
	}
}

// An operator API that cannot bind must fail startup, not leave a daemon
// running without one.
func TestServerFailsWhenTheAPICannotBind(t *testing.T) {
	occupied, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer occupied.Close()

	signingKey := generatedKey(t, "control")
	nodeKeys := t.TempDir()
	operatorKeys := t.TempDir()
	node := generatedKey(t, "node")
	operator := generatedKey(t, "operator")
	for dir, source := range map[string]string{
		filepath.Join(nodeKeys, "base.pub"):     node + ".pub",
		filepath.Join(operatorKeys, "op-1.pub"): operator + ".pub",
	} {
		raw, err := os.ReadFile(source)
		if err != nil {
			t.Fatal(err)
		}
		writeFile(t, dir, string(raw))
	}

	_, _, err = runCLI(t, "server", "--event-log", filepath.Join(t.TempDir(), "events.db"),
		"--file", example("web-service.json"), "--listen", "127.0.0.1:0",
		"--signing-key", signingKey, "--node-keys", nodeKeys,
		"--operator-keys", operatorKeys, "--api", occupied.Addr().String(), "--log-level", "error",
		"--environment", "test")
	if err == nil || !strings.Contains(err.Error(), "operator API") {
		t.Fatalf("want the API bind failure reported, got %v", err)
	}
}

func TestShutdownCause(t *testing.T) {
	signals, stop := context.WithCancel(context.Background())
	ctx, fail := context.WithCancelCause(signals)
	defer fail(nil)
	stop()
	if err := shutdownCause(ctx); err != nil {
		t.Fatalf("an operator interrupt was reported as %v", err)
	}

	ctx, fail = context.WithCancelCause(context.Background())
	broken := errors.New("node listener stopped")
	fail(broken)
	if err := shutdownCause(ctx); !errors.Is(err, broken) {
		t.Fatalf("a component failure was reported as %v", err)
	}
}

// --status is how an operator checks a stopped server's history before starting
// it. Asking must not change the answer.
func TestServerStatusRecordsNothing(t *testing.T) {
	eventLog := filepath.Join(t.TempDir(), "events.db")
	args := []string{"server", "--event-log", eventLog, "--file", example("web-service.json"), "--status"}
	for range 3 {
		if out := mustRun(t, args...); !strings.Contains(out, "from 0 events") || !strings.Contains(out, "0 goals") {
			t.Fatalf("unexpected status %q", out)
		}
	}
}
