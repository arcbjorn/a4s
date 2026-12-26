package server

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/arcbjorn/a4s/control"
)

func generationOf(t *testing.T, server *Server, id string) uint64 {
	t.Helper()
	state, known := server.GoalState(id)
	if !known {
		t.Fatalf("goal %q is not known", id)
	}
	return state.Generation
}

func TestGenerationsSurviveEverything(t *testing.T) {
	path := filepath.Join(t.TempDir(), "events.db")
	server := openServer(t, path)
	step := func(name string, want uint64, act func() error) {
		t.Helper()
		if err := act(); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if got := generationOf(t, server, "web-public"); got != want {
			t.Fatalf("%s: generation %d, want %d", name, got, want)
		}
	}
	reworded := testGoal()
	reworded.Objective = "keep it reachable, please"
	step("first", 1, func() error { return server.Submit(testGoal()) })
	step("the same again", 1, func() error { return server.Submit(testGoal()) })
	step("another text", 2, func() error { return server.Submit(reworded) })
	step("back after a withdrawal", 2, func() error {
		if err := server.Withdraw("web-public", "", "arc"); err != nil {
			return err
		}
		return server.Submit(reworded)
	})
	if err := server.Close(); err != nil {
		t.Fatal(err)
	}
	server = openServer(t, path)
	defer func() { server.Close() }()
	step("after a restart", 2, func() error { return nil })
	step("changed after a restart", 3, func() error { return server.Submit(testGoal()) })
}

// Whoever signed the approval has not seen what the goal says now.
func TestApprovalOfAnOlderVersionIsRefused(t *testing.T) {
	server, _, key := operatorServer(t)
	if err := server.Submit(testGoal()); err != nil {
		t.Fatal(err)
	}
	signed := signedGrant(t, key, "public-route")
	changed := testGoal()
	changed.Workload.Resources.MemoryMB = 256
	if err := server.Submit(changed); err != nil {
		t.Fatal(err)
	}
	if _, err := server.Approve(signed); err == nil || !strings.Contains(err.Error(), "is at generation 2 now") {
		t.Fatalf("got %v", err)
	}
}

func TestGoalStateOverTheAPI(t *testing.T) {
	api, key := operatorAPI(t)
	if answer := call(t, api, key, http.MethodGet, "/v1/goals/web-public", nil); answer.Code != http.StatusNotFound {
		t.Fatalf("a goal nobody submitted: %d", answer.Code)
	}
	if err := api.server.Submit(testGoal()); err != nil {
		t.Fatal(err)
	}
	executor := control.NewMemoryExecutor(baseWorld())
	if err := api.server.Reconcile("web-public", executorOver{executor}, webProber(executor, "web-0")()); err != nil {
		t.Fatal(err)
	}
	answer := call(t, api, key, http.MethodGet, "/v1/goals/web-public", nil)
	var state GoalState
	if err := json.Unmarshal(answer.Body.Bytes(), &state); err != nil {
		t.Fatalf("%d %s: %v", answer.Code, answer.Body, err)
	}
	if state.Generation != 1 || state.Goal.ID != "web-public" || state.Status == nil || state.Status.Generation != 1 ||
		!state.Status.Is(control.ConditionAvailable) || state.Status.Is(control.ConditionBlocked) {
		t.Fatalf("state %+v, status %+v", state, state.Status)
	}
}

// What is refused by the server's workload policy never reaches history.
func TestGoalWithoutItsGrantIsRefused(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "examples", "containers.json"))
	if err != nil {
		t.Fatal(err)
	}
	var scenario control.Scenario
	if err := json.Unmarshal(raw, &scenario); err != nil {
		t.Fatal(err)
	}
	scenario.Goal.Workload.Containers[0].AddCapabilities = []string{"NET_BIND_SERVICE"}
	open := func(policy *control.WorkloadPolicy) *Server {
		t.Helper()
		server, err := Open(Config{EventLog: filepath.Join(t.TempDir(), "events.db"), Base: scenario.World, Workloads: policy}, control.PlacementAgent{})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { server.Close() })
		return server
	}
	refusing := open(nil)
	if err := refusing.Submit(scenario.Goal); err == nil || !strings.Contains(err.Error(), "NET_BIND_SERVICE") {
		t.Fatalf("got %v", err)
	}
	if len(refusing.Events()) != 0 {
		t.Fatal("a refused goal is in history")
	}
	granting := open(&control.WorkloadPolicy{Grants: []control.WorkloadGrant{{Goal: "app", Workload: "app", Capabilities: []string{"NET_BIND_SERVICE"}}}})
	if err := granting.Submit(scenario.Goal); err != nil {
		t.Fatal(err)
	}
	// History holds what was written, without anything that a4s fills in for itself.
	if stored := granting.Events()[0].Goal; stored.Workload.Image != "" || stored.Workload.Port != 0 {
		t.Fatalf("the stored goal has image %q and port %d", stored.Workload.Image, stored.Workload.Port)
	}
	if _, err := Open(Config{EventLog: filepath.Join(t.TempDir(), "e.db"), Base: scenario.World,
		Workloads: &control.WorkloadPolicy{Grants: []control.WorkloadGrant{{}}}}); err == nil {
		t.Fatal("a policy with a mistake in it was served with")
	}
}
