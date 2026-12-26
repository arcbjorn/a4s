package control

import (
	"errors"
	"fmt"
	"testing"
	"time"
)

// hungWorld has one copy that served and then stopped answering, and a neighbour that
// serves, so that the node is not to blame.
func hungWorld(now time.Time, down time.Duration) World {
	world := spreadWorld(map[string]string{"a": "", "b": ""})
	world.ObservedAt = now
	world.Allocations["web-0"] = &Allocation{
		ID: "web-0", Workload: "web", Node: "a", Image: spreadImage, Phase: AllocationRunning,
		Resources: spreadGoal(1, 0).Workload.Resources, Served: true,
		CreatedAt: now.Add(-time.Hour), StartedAt: now.Add(-time.Hour),
		UnreadySince: now.Add(-down), UnreadySeen: now, Problem: "connection refused",
	}
	world.Allocations["api-0"] = &Allocation{
		ID: "api-0", Workload: "api", Node: "a", Image: spreadImage, Phase: AllocationRunning, Ready: true,
		CreatedAt: now.Add(-time.Hour),
	}
	world.KnownGood = map[string]string{"web": spreadImage}
	return world
}

func hungGoal() Goal {
	goal := spreadGoal(1, 0)
	goal.Route = nil
	return goal
}

var repairNow = time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC)

// project applies a piece of evidence about web-0.
func project(t *testing.T, world World, kind string, at time.Time, observed map[string]string) World {
	t.Helper()
	next, err := Project(world, Evidence{Kind: kind, Target: "web-0", ObservedAt: at, ExpiresAt: at.Add(DefaultReadinessTTL), Observed: observed})
	if err != nil {
		t.Fatal(err)
	}
	next.ObservedAt = at
	return next
}

// The steps come one after the other, each after the last one had its time, and then
// they end.
func TestHungCopyGoesThroughEveryRepairOnce(t *testing.T) {
	goal, now := hungGoal(), repairNow
	world := hungWorld(now, DefaultUnhealthy)
	for step := range MaxRestartsInPlace {
		actions, _, err := repairCopy(goal, world)
		if err != nil || len(actions) != 1 || actions[0].Kind != ActionRestartAllocation {
			t.Fatalf("step %d: %v, %v", step, actions, err)
		}
		if err := validateRestartAllocation(goal, world, actions[0]); err != nil {
			t.Fatalf("step %d: the kernel refuses what the agent proposes: %v", step, err)
		}
		world = project(t, world, EvidenceAllocationRestarted, now, map[string]string{})
		if actions, _, _ := repairCopy(goal, world); len(actions) != 0 {
			t.Fatal("a copy that has just been restarted is repaired again")
		}
		world = project(t, world, EvidenceAllocationReady, now.Add(time.Second), map[string]string{"ready": "false"})
		now = now.Add(MaxBackoff)
		world = project(t, world, EvidenceAllocationReady, now, map[string]string{"ready": "false"})
	}
	actions, _, err := repairCopy(goal, world)
	if err != nil || len(actions) != 2 || actions[1].Kind != ActionDeleteAllocation {
		t.Fatalf("a copy that restarts did not help is not replaced: %v, %v", actions, err)
	}
	// It has just been measured once more, and the kernel must not wait for ever for the
	// last measurement to be old.
	proposal, err := RemediationAgent{}.Propose(goal, world)
	if err != nil {
		t.Fatal(err)
	}
	if err := (Kernel{Policy: DefaultPolicy()}).Authorize(RemediationAgent{}.Descriptor(), goal, world, proposal); err != nil {
		t.Fatalf("the kernel refuses the replacement: %v", err)
	}
	copied := *world.Allocations["web-0"]
	world = project(t, world, EvidenceAllocationDeleted, now, nil)
	copied.StartedAt, copied.CreatedAt = now, now
	copied.Served, copied.UnreadySince, copied.UnreadySeen = false, now, now.Add(MaxBackoff)
	world.Allocations["web-0"] = &copied
	world.ObservedAt = now.Add(MaxBackoff)
	_, _, err = repairCopy(goal, world)
	var gaveUp *GaveUp
	if !errors.As(err, &gaveUp) || len(Escalated(goal, world)) != 1 {
		t.Fatalf("nobody is told that nothing helped: %v", err)
	}
}

func TestWhatIsNotRepaired(t *testing.T) {
	for name, change := range map[string]func(*Goal, *World){
		"one that may take longer": func(g *Goal, _ *World) {
			g.Workload.Health = &Health{Unhealthy: Duration(time.Hour)}
		},
		"one whose goal forbids it":    func(g *Goal, _ *World) { g.Workload.Health = &Health{Restart: RestartNever} },
		"one on a node nobody can ask": func(_ *Goal, w *World) { w.Nodes["a"].Healthy = false },
		"one nobody has measured lately": func(_ *Goal, w *World) {
			w.Allocations["web-0"].UnreadySeen = repairNow.Add(-time.Hour)
		},
		"one on a node where nothing serves": func(_ *Goal, w *World) { w.Allocations["api-0"].Ready = false },
		"one that waits after a repair": func(_ *Goal, w *World) {
			w.Backoff = map[string]*Backoff{"web-0": {Failures: 1, Until: repairNow.Add(time.Minute)}}
		},
		"one whose goal is being taken away": func(g *Goal, _ *World) { *g = g.Leaving() },
		"one that keeps data and was given little time": func(g *Goal, _ *World) {
			g.Workload.Volumes = []VolumeRef{{Name: "data", MountPath: "/data"}}
		},
	} {
		goal, world := hungGoal(), hungWorld(repairNow, 2*DefaultUnhealthy)
		change(&goal, &world)
		if actions, _, _ := repairCopy(goal, world); len(actions) != 0 {
			t.Errorf("%s: %v", name, actions)
		}
	}
}

// A process the node has started by itself gets the time a start may take, and not what
// is left of the time the one before had.
func TestNewProcessGetsItsOwnTime(t *testing.T) {
	world := hungWorld(repairNow, 0)
	world.Allocations["web-0"].UnreadySince = time.Time{}
	world = project(t, world, EvidenceAllocationReady, repairNow, map[string]string{"ready": "true", "pid": "10"})
	world = project(t, world, EvidenceAllocationReady, repairNow.Add(time.Minute), map[string]string{"ready": "false", "pid": "11"})
	held := world.Allocations["web-0"]
	if held.Served || !held.StartedAt.Equal(repairNow.Add(time.Minute)) {
		t.Fatalf("the new process is taken for the old one: %+v", held)
	}
	world.ObservedAt = repairNow.Add(time.Minute + DefaultUnhealthy)
	if _, over := downSince(hungGoal(), world, held); over {
		t.Fatal("a process that is still starting counts as failed")
	}
}

// A node that cannot restart a copy is asked a few times and not for ever, and somebody
// is told.
func TestRestartThatCannotBeDoneIsGivenUp(t *testing.T) {
	goal, world := hungGoal(), hungWorld(repairNow, DefaultUnhealthy)
	world.retries = &Retries{}
	restart := restartOf(world.Allocations["web-0"])
	for range maxFailedRestarts {
		world.retries.failed(goal.ID, restart, repairNow, errors.New("unknown action"))
		if actions, _, _ := repairCopy(goal, world); len(actions) != 0 {
			t.Fatal("a restart that has just failed is tried again at once")
		}
		if confirmRepair(goal, world, world.Allocations["web-0"]) {
			t.Fatal("a measurement is recorded for a repair that waits")
		}
	}
	world.ObservedAt = repairNow.Add(MaxBackoff)
	if reasons := Escalated(goal, world); len(reasons) != 1 {
		t.Fatalf("nobody is told: %v", reasons)
	}
	// What never reached the node says nothing about it.
	world.retries = &Retries{}
	for range 2 * maxFailedRestarts {
		world.retries.failed(goal.ID, restart, repairNow, fmt.Errorf("dispatch: %w", &NotSent{errors.New("the node is busy")}))
	}
	if reasons := Escalated(goal, world); len(reasons) != 0 {
		t.Fatalf("given up for restarts that were never tried: %v", reasons)
	}
}

// Where the last step is not open, nothing is proposed for ever: somebody is told.
func TestRepairThatCannotGoOnIsGivenUp(t *testing.T) {
	for name, change := range map[string]func(*Goal, *World){
		"a goal that production would not let back in": func(_ *Goal, w *World) {
			policy := DefaultPolicy()
			policy.Environment = Production
			w.limits = &policy
			w.Repairs = map[string]*Repair{"web-0": {Version: versionOf(w.Allocations["web-0"]), Steps: MaxRestartsInPlace}}
		},
		"a new version of several images": func(g *Goal, w *World) {
			second := WorkloadContainer{Name: "worker", Image: "registry.example/worker@sha256:" + spreadImage[len(spreadImage)-64:]}
			first := WorkloadContainer{Name: "web", Image: spreadImage, Ports: []ContainerPort{{Port: 8080}}, Requests: g.Workload.Resources}
			g.Workload.Image, g.Workload.Port, g.Workload.Resources = "", 0, Resources{}
			g.Workload.Containers = []WorkloadContainer{first, second}
			*g = g.Effective()
			held := w.Allocations["web-0"]
			held.Digest, held.Served = g.Workload.Digest(), false
			w.KnownGood["web"] = "registry.example/web@sha256:" + "ee" + spreadImage[len(spreadImage)-62:]
			w.Repairs = map[string]*Repair{"web-0": {Version: versionOf(held), Steps: 1}}
		},
	} {
		goal, world := hungGoal(), hungWorld(repairNow, time.Hour)
		change(&goal, &world)
		actions, _, err := repairCopy(goal, world)
		var gaveUp *GaveUp
		if len(actions) != 0 || !errors.As(err, &gaveUp) || len(Escalated(goal, world)) != 1 {
			t.Errorf("%s: %v, %v, %v", name, actions, err, Escalated(goal, world))
		}
	}
}

// After the machine was off, what it runs gets the time that a start may take.
func TestCopyIsNotRepairedRightAfterItsNodeReturns(t *testing.T) {
	world := hungWorld(repairNow, time.Hour)
	back, err := Project(world, Evidence{Kind: EvidenceNodeReachable, Target: "a", ObservedAt: repairNow, Observed: map[string]string{"node": "a"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, over := downSince(hungGoal(), back, back.Allocations["web-0"]); over {
		t.Fatal("a copy counts as failed for the time its machine was off")
	}
}

// A version that has never served here is not kept alive with restarts.
func TestNewVersionThatNeverServesIsAFailedRollout(t *testing.T) {
	goal, world := hungGoal(), hungWorld(repairNow, time.Hour)
	world.KnownGood["web"] = "registry.example/web@sha256:" + "ee" + spreadImage[len(spreadImage)-62:]
	held := world.Allocations["web-0"]
	held.Served = false
	if _, failed := RollbackTarget(goal, world); failed {
		t.Fatal("a rollout failed before a restart was tried")
	}
	world.Repairs = map[string]*Repair{"web-0": {Version: versionOf(held), Steps: 1}}
	if _, failed := RollbackTarget(goal, world); !failed {
		t.Fatal("a version that never served is not reported as failed")
	}
}
