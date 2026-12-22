//go:build architecture

// Package verification_test checks migration criteria across package boundaries.
// Run explicitly with go test -tags=architecture -count=1 -v ./verification.
// The checks express required outcomes, including ones still under development.
package verification_test

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/arcbjorn/a4s/control"
	"github.com/arcbjorn/a4s/server"
)

const image = "registry.example/web@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

func service(name string) control.Goal {
	return control.Goal{
		APIVersion: control.APIVersion, ID: name, Objective: "Serve " + name,
		Workload: control.WorkloadSpec{
			Name: name, Image: image, Port: 8080, Replicas: 1,
			Resources: control.Resources{CPUMillis: 100, MemoryMB: 128},
		},
	}
}

func inventory() control.World {
	return control.World{Nodes: map[string]*control.Node{
		"alpha": {ID: "alpha", Healthy: true, Capacity: control.Resources{CPUMillis: 4000, MemoryMB: 8192}},
	}}
}

// Keep this roster in sync with cmd/a4s/server.go.
func agents() []control.Agent {
	return []control.Agent{control.RemediationAgent{}, control.RolloutAgent{},
		control.PlacementAgent{}, control.NetworkAgent{}, control.CleanupAgent{}}
}

func check(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func openServer(t *testing.T, base control.World, path string) *server.Server {
	t.Helper()
	s, err := server.Open(server.Config{Base: base, EventLog: path}, agents()...)
	check(t, err)
	t.Cleanup(func() { s.Close() })
	return s
}

func TestGoalSurvivesRestartAndWithdrawal(t *testing.T) {
	log := filepath.Join(t.TempDir(), "events.db")
	s := openServer(t, inventory(), log)
	goal := service("web")
	check(t, s.Submit(goal))
	check(t, s.Close())
	s = openServer(t, inventory(), log)
	if goals := s.Goals(); len(goals) != 1 || goals[0].Workload.Image != goal.Workload.Image {
		t.Fatalf("recovered goals %v", goals)
	}
	check(t, s.Withdraw(goal.ID, "retired", "operator"))
	check(t, s.Close())
	if goals := openServer(t, inventory(), log).Goals(); len(goals) != 0 {
		t.Fatalf("withdrawn goal returned: %v", goals)
	}
}

func TestAcceptedGoalIsSnapshot(t *testing.T) {
	log := filepath.Join(t.TempDir(), "events.db")
	s := openServer(t, inventory(), log)
	goal := service("web")
	goal.Workload.Secrets = []control.SecretRef{{Name: "config", Version: "v1", MountPath: "/run/config"}}
	check(t, s.Submit(goal))
	goal.Workload.Secrets[0].Version = "v2"
	live := s.Goals()[0].Workload.Secrets[0].Version
	check(t, s.Close())
	replayed := openServer(t, inventory(), log).Goals()[0].Workload.Secrets[0].Version
	if live != "v1" || replayed != "v1" {
		t.Errorf("submitted v1, live %s, replayed %s", live, replayed)
	}
}

func TestKernelChecksRevisionAndWholePlan(t *testing.T) {
	world, goal := inventory(), service("web")
	agent := control.PlacementAgent{}
	plan, err := agent.Propose(goal, world)
	check(t, err)
	kernel := control.Kernel{Policy: control.DefaultPolicy()}
	check(t, kernel.Authorize(agent.Descriptor(), goal, world, plan))
	newer := world
	newer.Revision++
	if err := kernel.Authorize(agent.Descriptor(), goal, newer, plan); err == nil {
		t.Error("accepted a stale plan")
	}
	last := &plan.Actions[len(plan.Actions)-1]
	last.DependsOn = append(last.DependsOn, "missing")
	if err := kernel.Authorize(agent.Descriptor(), goal, world, plan); err == nil {
		t.Error("accepted an invalid final dependency after a valid prefix")
	}
}

func TestScheduledJobWaitsUntilDue(t *testing.T) {
	goal, world := service("export"), inventory()
	goal.Workload.Port = 0
	goal.Workload.Schedule = &control.Schedule{Cron: "0 3 * * *", Concurrency: control.ConcurrencyForbid}
	scenario := control.Scenario{Goal: goal, World: world}
	check(t, scenario.NormalizeAndValidate())
	kernel := control.Kernel{Policy: control.DefaultPolicy()}
	// Nothing ran previously. There is no missed slot to catch up.
	plansStart := func(hour int) bool {
		world.ObservedAt = time.Date(2026, 12, 22, hour, 0, 0, 0, time.UTC)
		plan := control.DryRun(kernel, world, goal, agents()...)
		for _, step := range plan.Steps {
			if step.Kind == control.ActionStartAllocation {
				return true
			}
		}
		return false
	}
	if !plansStart(3) {
		t.Error("no start at 03:00 UTC")
	}
	if plansStart(2) {
		t.Error("the plan starts a 03:00 UTC job at 02:00 UTC")
	}
}

func TestChangedIntentRequiresFreshEvidence(t *testing.T) {
	for _, change := range []struct {
		name  string
		apply func(*control.Goal)
	}{
		{"secret-version", func(g *control.Goal) { g.Workload.Secrets[0].Version = "v2" }},
		{"volume", func(g *control.Goal) { g.Workload.Volumes = []control.VolumeRef{{Name: "data", MountPath: "/data"}} }},
		{"policy", func(g *control.Goal) { g.Workload.Policy = &control.NetworkPolicy{Workload: "web"} }},
	} {
		t.Run(change.name, func(t *testing.T) {
			goal := service("web")
			goal.Workload.Secrets = []control.SecretRef{{Name: "config", Version: "v1", MountPath: "/run/config"}}
			executor := control.NewMemoryExecutor(inventory())
			engine := control.NewEngine(executor, agents()...)
			check(t, engine.Run(goal, 10))
			before := executor.World()
			if before.Allocations["web-0"].Secrets["config"] != "v1" {
				t.Fatal("missing initial secret evidence")
			}
			change.apply(&goal)
			scenario := control.Scenario{Goal: goal, World: before}
			check(t, scenario.NormalizeAndValidate())
			plan := control.DryRun(engine.Kernel, before, goal, agents()...)
			if plan.Achieved {
				t.Error("plan declares changed intent satisfied before any new evidence")
			}
			// A safe refusal is acceptable until the change can be applied.
			if err := engine.Run(goal, 10); err != nil {
				t.Log(err)
				return
			}
			after := executor.World()
			allocation := after.Allocations["web-0"]
			if allocation == nil {
				t.Fatal("converged without an allocation")
			}
			if allocation.Secrets["config"] != goal.Workload.Secrets[0].Version {
				t.Errorf("converged with secret %s, requested %s", allocation.Secrets["config"], goal.Workload.Secrets[0].Version)
			}
			if len(goal.Workload.Volumes) > 0 && after.Volumes["data"] == nil {
				t.Error("converged without data volume")
			}
			if goal.Workload.Policy != nil && after.Nodes["alpha"].PolicyFingerprint == "" {
				t.Error("converged without policy evidence")
			}
		})
	}
}

func TestLiveViewsExpireWithoutAnotherEvent(t *testing.T) {
	goal, world := service("web"), inventory()
	then := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	world.ObservedAt = then
	world.Allocations = map[string]*control.Allocation{"web-0": {
		ID: "web-0", Workload: "web", Node: "alpha", Image: image, Resources: goal.Workload.Resources,
		Address: "10.42.0.2", Phase: control.AllocationRunning, Ready: true, ReadyExpiresAt: then.Add(time.Minute),
	}}
	s := openServer(t, world, filepath.Join(t.TempDir(), "events.db"))
	check(t, s.Submit(goal))
	if world.Allocations["web-0"].ReadyAt(time.Now()) {
		t.Fatal("fixture should be expired")
	}
	plan, err := s.Plan(goal.ID)
	check(t, err)
	if plan.Achieved {
		t.Error("current plan counts an expired readiness measurement")
	}
	if len(s.Directory()["web"].Endpoints) > 0 {
		t.Error("live directory includes an expired endpoint")
	}
}

func TestConflictingGoalsHaveOneOwner(t *testing.T) {
	s := openServer(t, inventory(), filepath.Join(t.TempDir(), "events.db"))
	first := service("web")
	second := first
	second.ID = "other"
	second.Workload.Replicas = 2
	check(t, s.Submit(first))
	if err := s.Submit(second); err != nil || len(s.Goals()) < 2 {
		return
	}
	n := &observedNode{MemoryExecutor: control.NewMemoryExecutor(s.World())}
	var counts []int
	for _, id := range []string{first.ID, second.ID, first.ID, second.ID} {
		if err := s.Reconcile(id, n, n.prober()); err != nil {
			t.Logf("%s blocked: %v", id, err)
			break
		}
		counts = append(counts, len(s.World().Allocations))
	}
	t.Errorf("conflicting goals active together, allocation counts after alternating reconciliations: %v", counts)
}

// A separate executor applies facts to its own world, as in server/server_test.go.
// The optional hook injects a decision while a host operation is in flight.
type observedNode struct {
	*control.MemoryExecutor
	during func(control.Action)
}

func (n *observedNode) Execute(action control.Action) (control.Evidence, error) {
	evidence, err := n.MemoryExecutor.Execute(action)
	if err == nil {
		err = n.Project(evidence)
	}
	if err == nil && n.during != nil {
		n.during(action)
	}
	return evidence, err
}

func (n *observedNode) prober() control.Prober {
	return control.NewMeasuredProber(n.MemoryExecutor, map[string]control.ProbeTarget{})
}

func TestCordonDuringPullPreventsNewPlacement(t *testing.T) {
	world, goal := inventory(), service("web")
	s := openServer(t, world, filepath.Join(t.TempDir(), "events.db"))
	check(t, s.Submit(goal))
	n := &observedNode{MemoryExecutor: control.NewMemoryExecutor(world)}
	cordoned := false
	n.during = func(a control.Action) {
		if a.Kind == control.ActionPullImage && !cordoned {
			check(t, s.Cordon("alpha", "maintenance", "operator"))
			cordoned = true
		} else if cordoned && (a.Kind == control.ActionCreateAllocation || a.Kind == control.ActionStartAllocation) {
			t.Errorf("%s reached the executor after the cordon was recorded", a.Kind)
		}
	}
	err := s.Reconcile(goal.ID, n, n.prober())
	if !cordoned {
		t.Fatalf("did not reach pull: %v", err)
	}
}

func TestInstalledZoneMatchesBothServices(t *testing.T) {
	world := inventory()
	s := openServer(t, world, filepath.Join(t.TempDir(), "events.db"))
	n := &observedNode{MemoryExecutor: control.NewMemoryExecutor(world)}
	for _, name := range []string{"web", "api"} {
		check(t, s.Submit(service(name)))
		check(t, s.Reconcile(name, n, n.prober()))
	}
	want := s.ServiceZone("alpha")
	if len(want.Records) != 2 {
		t.Fatalf("expected two discoverable names, got %d", len(want.Records))
	}
	got := s.World().Nodes["alpha"].ZoneFingerprint
	if got != want.Fingerprint() {
		t.Errorf("last installed zone does not match the two-service directory")
	}
}

func TestStatefulCopyWaitsForLostNode(t *testing.T) {
	world, goal := inventory(), service("web")
	world.Nodes["beta"] = &control.Node{ID: "beta", Healthy: true, Capacity: world.Nodes["alpha"].Capacity}
	world.Nodes["alpha"].Healthy = false
	world.Nodes["alpha"].Cordoned = true
	world.Nodes["alpha"].UnhealthySince = time.Now().Add(-time.Hour)
	world.Allocations = map[string]*control.Allocation{"web-0": {
		ID: "web-0", Workload: "web", Node: "alpha", Image: image, Resources: goal.Workload.Resources, Phase: control.AllocationRunning,
	}}
	kernel := control.Kernel{Policy: control.DefaultPolicy()}
	agent := control.RemediationAgent{}
	p, err := agent.Propose(goal, world)
	check(t, err)
	if len(p.Actions) != 1 || p.Actions[0].Kind != control.ActionAbandonAllocation {
		t.Fatalf("expected stateless replacement, got %+v", p.Actions)
	}
	check(t, kernel.Authorize(agent.Descriptor(), goal, world, p))
	world.Allocations["web-0"].Stateful = true
	if err := kernel.Authorize(agent.Descriptor(), goal, world, p); err == nil {
		t.Error("authorized abandoning a durable copy")
	}
}
