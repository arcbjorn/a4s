package main

import (
	"crypto/ed25519"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/arcbjorn/a4s/control"
	"github.com/arcbjorn/a4s/server"
)

// A running server holds its event log, so the only approve command there was
// could not be used while anything was running.
func TestApproveThroughARunningServer(t *testing.T) {
	fixture := newRemoteFixture(t)
	mustRun(t, fixture.args("submit", "--file", example("web-service.json"))...)
	approve := func(extra ...string) (string, error) {
		stdout, _, err := runCLI(t, append(fixture.args("approve", "--goal", "homepage-public",
			"--scope", "public-route", "--operator", "arc"), extra...)...)
		return stdout, err
	}
	approval := func() *control.Approval {
		return fixture.instance.World().Approvals["homepage-public-public-route"]
	}

	stdout, err := approve("--reason", "launch")
	if err != nil || !strings.Contains(stdout, "approved homepage-public-public-route: public-route for goal homepage-public") ||
		!strings.Contains(stdout, "issued by arc, expires ") {
		t.Fatalf("approve: %q %v", stdout, err)
	}
	if held := approval(); held == nil || !held.Granted || held.IssuedBy != "arc" {
		t.Fatalf("the server holds %+v", held)
	}
	if stdout, err := approve("--revoke"); err != nil || !strings.Contains(stdout, "revoked homepage-public-public-route") {
		t.Fatalf("revoke: %q %v", stdout, err)
	}
	if approval().Granted {
		t.Fatal("the approval still stands")
	}

	before := fixture.instance.Status().Events
	stranger := generatedKey(t, "stranger")
	for name, args := range map[string][]string{
		"goal nobody submitted": fixture.args("approve", "--goal", "nope", "--scope", "public-route"),
		"never granted":         fixture.args("approve", "--goal", "homepage-public", "--scope", "restore-volume", "--revoke"),
		"untrusted key": {"approve", "--server", fixture.url, "--key-id", "op-1", "--key", stranger,
			"--goal", "homepage-public", "--scope", "public-route"},
		"rollback of nothing": fixture.args("approve", "--goal", "homepage-public", "--scope", "rollback", "--workload", "homepage"),
	} {
		if stdout, _, err := runCLI(t, args...); err == nil || strings.Contains(stdout, "approved") {
			t.Errorf("%s: %q %v", name, stdout, err)
		}
	}
	if got := fixture.instance.Status().Events; got != before {
		t.Fatalf("refused decisions recorded %d events", got-before)
	}
}

func TestApproveNeedsExactlyOneDestination(t *testing.T) {
	common := []string{"--goal", "g", "--scope", "public-route", "--key", "k", "--key-id", "op"}
	for _, destination := range [][]string{nil, {"--server", "http://127.0.0.1:1", "--event-log", "/tmp/e.db"}} {
		_, _, err := runCLI(t, append(append([]string{"approve"}, destination...), common...)...)
		if err == nil || !strings.Contains(err.Error(), "give either server") {
			t.Errorf("%v: %v", destination, err)
		}
	}
}

// The versions come from what the server observed, and the server checks them
// again before it records the grant.
func TestApproveRollbackThroughARunningServer(t *testing.T) {
	good, bad := "registry.example/web@sha256:"+strings.Repeat("a", 64), "registry.example/web@sha256:"+strings.Repeat("b", 64)
	keyPath := generatedKey(t, "operator")
	public, err := loadPublicKey(keyPath + ".pub")
	if err != nil {
		t.Fatal(err)
	}
	resources := control.Resources{CPUMillis: 100, MemoryMB: 128}
	instance, err := server.Open(server.Config{
		EventLog: filepath.Join(t.TempDir(), "events.db"),
		Base: control.World{
			Nodes: map[string]*control.Node{"base": {ID: "base", Healthy: true,
				Capacity: control.Resources{CPUMillis: 4000, MemoryMB: 8192}}},
			Allocations: map[string]*control.Allocation{"web-0": {ID: "web-0", Workload: "web", Node: "base",
				Image: bad, Phase: control.AllocationStopped, ExitCode: 1, Resources: resources}},
			KnownGood: map[string]string{"web": good},
		},
		OperatorKeys: map[string]ed25519.PublicKey{"op-1": public},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer instance.Close()
	if err := instance.Submit(control.Goal{
		APIVersion: control.APIVersion, ID: "web-public", Objective: "serve web",
		Workload: control.WorkloadSpec{Name: "web", Image: bad, Replicas: 1, Port: 8080, Resources: resources},
	}); err != nil {
		t.Fatal(err)
	}
	api := httptest.NewServer(server.NewAPI(instance, server.APIConfig{}).Handler())
	defer api.Close()

	args := []string{"approve", "--server", api.URL, "--key-id", "op-1", "--key", keyPath,
		"--goal", "web-public", "--scope", "rollback", "--workload", "web"}
	if _, _, err := runCLI(t, append(args, "--to", bad)...); err == nil {
		t.Fatal("rolling back to the failing version was approved")
	}
	stdout := mustRun(t, args...)
	if !strings.Contains(stdout, "from "+bad) || !strings.Contains(stdout, "to "+good) {
		t.Fatalf("the operator was not shown what they approved: %q", stdout)
	}
	held := instance.World().Approvals["web-public-rollback"]
	if held == nil || held.Subject != bad || held.Rollback != good {
		t.Fatalf("the server holds %+v", held)
	}
	// The key id names the operator when no principal is given.
	if held.IssuedBy != "op-1" {
		t.Fatalf("issued by %q", held.IssuedBy)
	}
}

// Every real log mentions nodes, and these commands replayed it against an
// inventory without any.
func TestOfflineCommandsReadALogWithNodeHistory(t *testing.T) {
	log := recordedLog(t)
	key := generatedKey(t, "operator")
	stdout := mustRun(t, "approve", "--event-log", log, "--goal", "homepage-public", "--scope", "restore-volume",
		"--key", key, "--key-id", "op-1")
	if !strings.Contains(stdout, "approved homepage-public-restore-volume") {
		t.Fatalf("approve: %q", stdout)
	}
	if stdout := mustRun(t, "diagnose", "--event-log", log, "--goal", "homepage-public", "--deterministic"); !strings.Contains(stdout, "converged") {
		t.Fatalf("diagnose: %q", stdout)
	}
}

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
