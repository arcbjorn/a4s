package control

import (
	"fmt"
	"math/rand/v2"
	"strings"
	"testing"
	"time"
)

// Whatever changed about a service with several copies, somebody who calls it all
// the time notices nothing, also where there is no room for one copy more.
func TestUpdateOfSeveralCopiesMissesNoRequest(t *testing.T) {
	changes := map[string]func(*Goal){
		"image":    func(g *Goal) { g.Workload.Image = version(1) },
		"settings": func(g *Goal) { g.Workload.Env = []EnvVar{{Name: "CHANGED", Value: "yes"}} },
		"port":     func(g *Goal) { g.Workload.Port++ },
	}
	for name, change := range changes {
		for copies := 2; copies <= 4; copies++ {
			for _, slow := range []bool{false, true} {
				for where, world := range map[string]World{"one full node": oneNode(copies), "three nodes": lossWorld()} {
					t.Run(fmt.Sprintf("%s, %d copies, slow %v, %s", name, copies, slow, where), func(t *testing.T) {
						v := newVisited(t, routeGoal(copies), world)
						v.slow = slow
						v.watched(t)
						change(&v.goal)
						if err := v.pass(t, 30*time.Minute); err != nil {
							t.Fatalf("after the change: %v\n%s", err, v.describe())
						}
						v.unbroken(t, "during the change")
						// The agent waits by itself instead of being refused.
						for _, event := range v.engine.Events {
							if strings.Contains(event.Message, "may still") {
								t.Fatalf("proposed too early: %s", event.Message)
							}
						}
						held := v.world().Allocations
						for id, allocation := range held {
							if !allocation.runs(v.goal.Workload) {
								t.Errorf("%s is not the version asked for", id)
							}
						}
						if len(held) != copies || v.most > copies {
							t.Fatalf("%d copies in the end, up to %d at once", len(held), v.most)
						}
					})
				}
			}
		}
	}
}

// Changes of version and count that come at any moment, some of them broken.
func TestSeveralCopiesChangedAtAnyMomentMissNoRequest(t *testing.T) {
	for seed := range uint64(150) {
		random := rand.New(rand.NewPCG(seed, 2))
		v := newVisited(t, routeGoal(2+random.IntN(3)), oneNode(4+random.IntN(2)))
		v.slow = random.IntN(2) == 0
		v.watched(t)
		for n := 2; n < 10; n++ {
			v.goal.Workload.Image = version(random.IntN(n))
			if random.IntN(3) == 0 {
				v.goal.Workload.Replicas = 2 + random.IntN(3)
			}
			v.bad[version(n)] = random.IntN(3) == 0
			v.advance(time.Duration(5+random.IntN(40)) * time.Second)
			if random.IntN(4) == 0 {
				v.fresh[fmt.Sprintf("web-%d", random.IntN(4))] = true // misses one measurement
			}
			_ = v.run(t)
		}
		v.goal.Workload.Image = version(20)
		if err := v.pass(t, 90*time.Minute); err != nil {
			t.Fatalf("seed %d: %v\n%s", seed, err, v.describe())
		}
		v.unbroken(t, fmt.Sprintf("seed %d", seed))
		if held := v.world().Allocations; len(held) != v.goal.Workload.Replicas {
			t.Fatalf("seed %d: %d copies instead of %d", seed, len(held), v.goal.Workload.Replicas)
		}
	}
}

// Emptying a node for maintenance replaces copies too.
func TestEmptyingANodeMissesNoRequest(t *testing.T) {
	for copies := 2; copies <= 4; copies++ {
		t.Run(fmt.Sprintf("%d copies", copies), func(t *testing.T) {
			v := newVisited(t, routeGoal(copies), lossWorld())
			v.watched(t)
			v.fleet.MemoryExecutor.world.Nodes["a"].Cordoned = true
			if err := v.pass(t, 30*time.Minute); err != nil {
				t.Fatalf("%v\n%s", err, v.describe())
			}
			v.unbroken(t, "while the node was emptied")
			for id, allocation := range v.world().Allocations {
				if allocation.Node == "a" {
					t.Errorf("%s is still there", id)
				}
			}
		})
	}
}

// Whatever an agent proposes, the kernel stops no copy that others could cover
// for before the gateway and the names lead to those.
func TestKernelStopsNoCopyBeforeTheOthersAreKnown(t *testing.T) {
	for _, missed := range []bool{false, true} {
		t.Run(fmt.Sprintf("missed a measurement %v", missed), func(t *testing.T) {
			v := newVisited(t, routeGoal(2), oneNode(2))
			v.watched(t)
			v.goal.Workload.Image = version(1)
			stop := func(id string) error {
				world := v.engine.observedWorld()
				if missed {
					world.Allocations[id].Ready = false
				}
				return v.engine.Kernel.Authorize(RolloutAgent{}.Descriptor(), v.goal, world, Proposal{
					ID: "p", AgentID: "rollout-agent", GoalID: v.goal.ID, BasedOnRevision: world.Revision,
					Actions: []Action{{ID: "stop", Kind: ActionStopAllocation, Target: id, Workload: "web", Node: "a"}},
				})
			}
			if err := stop("web-0"); err == nil || !strings.Contains(err.Error(), "may still send requests") {
				t.Fatalf("a copy the gateway still has: %v", err)
			}
			if missed {
				return
			}
			v.engine.Agents = []Agent{NetworkAgent{}}
			_ = v.pass(t, time.Minute)
			if err := stop("web-0"); err != nil {
				t.Fatalf("a copy that is relieved: %v", err)
			}
			v.fleet.MemoryExecutor.world.Nodes["a"].ZoneFingerprint = "older"
			if err := stop("web-0"); err == nil || !strings.Contains(err.Error(), "may still answer with the address") {
				t.Fatalf("a copy a name still leads to: %v", err)
			}
		})
	}
}

// A copy loses its requests only when it can really go, and when the others are
// enough.
func TestOutgoingCopyIsOneThatCanBeSpared(t *testing.T) {
	cases := map[string]struct {
		change func(*Goal, *World)
		want   string
	}{
		"outdated":            {func(*Goal, *World) {}, "web-0"},
		"first is up to date": {func(g *Goal, w *World) { w.Allocations["web-0"].Image = g.Workload.Image }, "web-1"},
		"another one is down": {func(_ *Goal, w *World) { w.Allocations["web-2"].Ready = false }, ""},
		"node out of contact": {func(_ *Goal, w *World) { w.Nodes["a"].Healthy = false }, ""},
		"waits for approval":  {func(_ *Goal, w *World) { w.Allocations["web-0"].Stateful = true }, ""},
		"approved": {func(g *Goal, w *World) {
			w.Allocations["web-0"].Stateful = true
			w.Approvals["yes"] = &Approval{ID: "yes", GoalID: g.ID, Scope: "destroy-stateful", Granted: true}
		}, "web-0"},
		"new version crashed": {func(g *Goal, w *World) {
			w.KnownGood = map[string]string{"web": w.Allocations["web-1"].Image}
			w.Allocations["web-3"] = &Allocation{ID: "web-3", Workload: "web", Node: "a", Replica: 3,
				Image: g.Workload.Image, Phase: AllocationStopped, ExitCode: 1}
		}, ""},
		"a node is emptied": {func(g *Goal, w *World) {
			for _, held := range w.Allocations {
				held.Image = g.Workload.Image
			}
			w.Nodes["b"] = &Node{ID: "b", Healthy: true, Cordoned: true}
			w.Allocations["web-2"].Node = "b"
		}, "web-2"},
		"nothing to replace": {func(g *Goal, w *World) { g.Workload.Image = w.Allocations["web-0"].Image }, ""},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			v := newVisited(t, routeGoal(3), oneNode(4))
			v.watched(t)
			goal, world := v.goal, v.engine.observedWorld()
			goal.Workload.Image = version(1)
			c.change(&goal, &world)
			got := ""
			if allocation := outgoing(goal, world); allocation != nil {
				got = allocation.ID
			}
			if got != c.want {
				t.Fatalf("got %q, want %q", got, c.want)
			}
		})
	}
}
