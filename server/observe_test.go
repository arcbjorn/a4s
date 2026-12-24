package server

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"path/filepath"
	"testing"

	"github.com/arcbjorn/a4s/control"
)

// Reachability is recorded when it changes and only then, and a node that comes
// back is returned to service without anyone lifting anything.
func TestObserveNodesRecordsTransitions(t *testing.T) {
	path := filepath.Join(t.TempDir(), "events.jsonl")
	server := openServer(t, path)

	quiet := server.Status().Events
	if err := server.ObserveNodes([]string{"base"}); err != nil {
		t.Fatal(err)
	}
	if got := server.Status().Events; got != quiet {
		t.Fatalf("observing no change recorded %d events", got-quiet)
	}

	for range 3 {
		if err := server.ObserveNodes(nil); err != nil {
			t.Fatal(err)
		}
	}
	if got := server.Status().Events; got != quiet+1 {
		t.Fatalf("one outage recorded %d events, want 1", got-quiet)
	}
	node := server.World().Nodes["base"]
	if node.Schedulable() || node.UnhealthySince.IsZero() || node.Cordoned {
		t.Fatalf("an unreachable node must stop placement, carry a date, and not be cordoned: %+v", node)
	}
	since := node.UnhealthySince
	if err := server.Close(); err != nil {
		t.Fatal(err)
	}

	// The date has to survive a restart, or restarting the server repeatedly
	// would keep a dead node from ever being declared failed.
	restarted := openServer(t, path)
	defer restarted.Close()
	if got := restarted.World().Nodes["base"].UnhealthySince; !got.Equal(since) {
		t.Fatalf("restart moved the outage from %s to %s", since, got)
	}
	if err := restarted.ObserveNodes([]string{"base", "stranger"}); err != nil {
		t.Fatal(err)
	}
	node = restarted.World().Nodes["base"]
	if !node.Schedulable() || !node.UnhealthySince.IsZero() {
		t.Fatalf("the node did not return to service: %+v", node)
	}
	if _, invented := restarted.World().Nodes["stranger"]; invented {
		t.Fatal("a connection added a node the operator never described")
	}
}

// The whole sequence an upgrade of the node daemon produces must leave no trace
// an operator has to clean up.
func TestBriefOutageDoesNotCordon(t *testing.T) {
	server, err := Open(Config{EventLog: filepath.Join(t.TempDir(), "events.jsonl"), Base: baseWorld()},
		control.RemediationAgent{}, control.PlacementAgent{}, control.NetworkAgent{})
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	if err := server.Submit(testGoal()); err != nil {
		t.Fatal(err)
	}
	executor := control.NewMemoryExecutor(baseWorld())
	reconcile := func() error {
		return server.Reconcile("web-public", executorOver{executor},
			control.NewMeasuredProber(executor, map[string]control.ProbeTarget{
				"web-0": {Allocation: "web-0", Kind: control.ProbeProcess},
			}))
	}
	if err := reconcile(); err != nil {
		t.Fatal(err)
	}
	if err := server.ObserveNodes(nil); err != nil {
		t.Fatal(err)
	}
	_ = reconcile()
	if err := server.ObserveNodes([]string{"base"}); err != nil {
		t.Fatal(err)
	}
	if err := reconcile(); err != nil {
		t.Fatalf("the goal did not recover with its node: %v", err)
	}
	if node := server.World().Nodes["base"]; !node.Schedulable() {
		t.Fatalf("a brief outage left the node out of service: %+v", node)
	}
}

// Other nodes are told the key a node proved to hold, and not one from a file.
func TestConnectedNodeIsRecordedWithItsKey(t *testing.T) {
	key, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	server, err := Open(Config{EventLog: filepath.Join(t.TempDir(), "events.jsonl"), Base: baseWorld(),
		NodeKeys: map[string]ed25519.PublicKey{"base": key}}, control.PlacementAgent{})
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	if err := server.ObserveSessions(map[string]uint64{"base": 1}); err != nil {
		t.Fatal(err)
	}
	if got := server.World().Nodes["base"].Identity; got != base64.StdEncoding.EncodeToString(key) {
		t.Fatalf("recorded %q", got)
	}
}
