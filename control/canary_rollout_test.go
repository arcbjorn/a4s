package control

import (
	"errors"
	"fmt"
	"math/rand/v2"
	"strings"
	"testing"
	"time"
)

const holdTime = 10 * time.Minute

func canaryFleet(t *testing.T, copies int, world World, steps ...int) *visited {
	t.Helper()
	goal := routeGoal(copies)
	goal.Canary = &Canary{Steps: steps, HoldFor: Duration(holdTime)}
	v := newVisited(t, goal, world)
	v.watched(t)
	return v
}

// share is the percentage of requests a version is given, and how many copies run it.
func (v *visited) share(image string) (int, int) {
	copies := 0
	for _, held := range v.world().Allocations {
		if held.Image == image && held.Phase == AllocationRunning {
			copies++
		}
	}
	version := func(id string) string {
		if held := v.world().Allocations[id]; held != nil {
			return held.Image
		}
		return ""
	}
	total, part := 0, 0
	for _, snapshot := range v.given {
		weighted := snapshot.Weighted
		if weighted == nil {
			for _, endpoint := range snapshot.Endpoints {
				weighted = append(weighted, WeightedEndpoint{Endpoint: endpoint, Weight: 1})
			}
		}
		for _, endpoint := range weighted {
			total += endpoint.Weight
			if version(endpoint.Allocation) == image {
				part += endpoint.Weight
			}
		}
	}
	if total == 0 {
		return 0, copies
	}
	return part * 100 / total, copies
}

// Every step lasts for as long as it says, with as many copies as it needs, and
// nobody who calls the service notices any of it.
func TestCanaryHoldsTheRollout(t *testing.T) {
	for copies := 2; copies <= 6; copies++ {
		for _, slow := range []bool{false, true} {
			t.Run(fmt.Sprintf("%d copies, slow %v", copies, slow), func(t *testing.T) {
				v := canaryFleet(t, copies, oneNode(copies), 10, 50, 100)
				v.slow = slow
				v.goal.Workload.Image = version(1)
				lasted := map[int]time.Duration{}
				var err error
				for range 60 * 3 {
					err = v.pass(t, 20*time.Second)
					share, held := v.share(version(1))
					lasted[share] += 20 * time.Second
					if share <= 10 && held > 1 || share <= 50 && held > copiesFor(50, copies) {
						t.Fatalf("%d copies at %d%%:\n%s", held, share, v.describe())
					}
					if err == nil {
						break
					}
				}
				if err != nil {
					t.Fatalf("not finished: %v\n%s", err, v.describe())
				}
				v.unbroken(t, "during the canary")
				if lasted[10] < holdTime || lasted[50] < holdTime || lasted[10] > holdTime+2*time.Minute {
					t.Fatalf("the steps lasted %v", lasted)
				}
				if share, held := v.share(version(1)); share != 100 || held != copies || v.most > copies {
					t.Fatalf("ends with %d%% on %d copies, up to %d at once", share, held, v.most)
				}
			})
		}
	}
}

// While it holds, the goal waits on purpose and says until when.
func TestHoldingCanaryIsNotStuck(t *testing.T) {
	v := canaryFleet(t, 4, oneNode(4), 10, 50, 100)
	v.goal.Workload.Image = version(1)
	_ = v.pass(t, 3*time.Minute)
	var pacing Pacing
	if err := v.run(t); !errors.As(err, &pacing) || !strings.Contains(pacing.Reason, "1 of 4 copies") {
		t.Fatalf("got %v", err)
	}
	if left := pacing.Until.Sub(v.clock); left <= 0 || left > holdTime {
		t.Fatalf("it waits for another %v", left)
	}
	until := pacing.Until
	_ = v.pass(t, time.Minute)
	if err := v.run(t); !errors.As(err, &pacing) || !pacing.Until.Equal(until) {
		t.Fatalf("the end of the hold moved from %v: %v", until, err)
	}
}

// A version that stops serving during a hold loses its requests, gets no further
// copy, and can be called off at once.
func TestCanaryThatFailsDuringAHold(t *testing.T) {
	for _, copies := range []int{2, 4} {
		for _, back := range []bool{true, false} {
			t.Run(fmt.Sprintf("%d copies, back %v", copies, back), func(t *testing.T) {
				v := canaryFleet(t, copies, oneNode(copies), 10, 50, 100)
				first := v.goal.Workload.Image
				v.goal.Workload.Image = version(1)
				_ = v.pass(t, 5*time.Minute)
				if share, held := v.share(version(1)); share != 10 || held != 1 {
					t.Fatalf("before: %d%% on %d copies", share, held)
				}
				v.bad[version(1)] = true
				_ = v.pass(t, 2*holdTime)
				if share, held := v.share(version(1)); share != 0 || held != 1 {
					t.Fatalf("a version that serves nobody has %d%% on %d copies", share, held)
				}
				v.goal.Workload.Image = version(2)
				if back {
					v.goal.Workload.Image = first
					v.settle(t, "going back")
				} else if err := v.pass(t, 3*holdTime); err != nil {
					t.Fatalf("the next version: %v\n%s", err, v.describe())
				}
				v.unbroken(t, "all along")
				if share, held := v.share(v.goal.Workload.Image); share != 100 || held != copies {
					t.Fatalf("ends with %d%% on %d copies", share, held)
				}
			})
		}
	}
}

// Calling off a version that serves, and is wrong all the same, takes its requests
// away at once, also when everything has just been measured anew.
func TestCanaryIsCalledOffAtOnce(t *testing.T) {
	for _, gap := range []bool{false, true} {
		for _, after := range []time.Duration{5 * time.Minute, 15 * time.Minute} {
			t.Run(fmt.Sprintf("after %v, gap %v", after, gap), func(t *testing.T) {
				v := canaryFleet(t, 4, oneNode(4), 10, 50, 100)
				first := v.goal.Workload.Image
				v.goal.Workload.Image = version(1)
				_ = v.pass(t, after)
				if gap {
					v.advance(2 * NodeFailureGrace)
				}
				v.goal.Workload.Image = first
				before, _ := v.share(version(1))
				for range 9 {
					err := v.pass(t, 20*time.Second)
					share, _ := v.share(version(1))
					if share > before {
						t.Fatalf("it had %d%% of the requests and got %d%%", before, share)
					}
					if before = share; err == nil {
						break
					}
				}
				v.settle(t, "going back")
				v.unbroken(t, "all along")
			})
		}
	}
}

// Nobody measured anything for a long time, as when the server was off. The holds
// start over then, but the last old copy is not left with nearly all requests.
func TestCanaryAfterAGap(t *testing.T) {
	v := canaryFleet(t, 4, oneNode(4), 10, 75, 100)
	v.goal.Workload.Image = version(1)
	_ = v.pass(t, holdTime+5*time.Minute)
	if share, held := v.share(version(1)); share != 75 || held != 3 {
		t.Fatalf("before: %d%% on %d copies", share, held)
	}
	v.advance(2 * NodeFailureGrace)
	_ = v.pass(t, time.Minute)
	if share, held := v.share(version(1)); share != 67 || held != 3 {
		t.Fatalf("after: %d%% on %d copies", share, held)
	}
	if err := v.pass(t, 3*holdTime); err != nil {
		t.Fatalf("%v\n%s", err, v.describe())
	}
	v.unbroken(t, "all along")
}

// A machine so slow that the measurements run out all the time holds longer, and
// does not start over for ever.
func TestCanaryOnASlowMachineFinishes(t *testing.T) {
	for _, takes := range []time.Duration{10 * time.Second, 16 * time.Second, 24 * time.Second, time.Minute} {
		t.Run(takes.String(), func(t *testing.T) {
			v := canaryFleet(t, 3, oneNode(3), 5, 10, 50, 100)
			v.slow, v.takes = true, takes
			v.goal.Workload.Image = version(1)
			begun := v.clock
			if err := v.pass(t, 90*time.Minute); err != nil {
				t.Fatalf("%v\n%s", err, v.describe())
			}
			v.unbroken(t, "all along")
			for _, event := range v.engine.Events {
				if event.Type == EventActionCompleted && event.At.After(begun) && event.At.Before(begun.Add(2*holdTime)) &&
					event.Kind == string(ActionStopAllocation) && event.Target != "web-0" {
					t.Fatalf("%s stopped after %v", event.Target, event.At.Sub(begun))
				}
			}
		})
	}
}

// More copies together with a new version: they start at once, and still get no
// more than the step says.
func TestCanaryOfAServiceThatGrows(t *testing.T) {
	v := canaryFleet(t, 2, oneNode(6), 10, 50, 100)
	v.goal.Workload.Image, v.goal.Workload.Replicas = version(1), 6
	_ = v.pass(t, 5*time.Minute)
	if share, held := v.share(version(1)); share != 10 || held != 4 {
		t.Fatalf("%d%% on %d copies:\n%s", share, held, v.describe())
	}
	if err := v.pass(t, 3*holdTime); err != nil {
		t.Fatalf("%v\n%s", err, v.describe())
	}
	v.unbroken(t, "all along")
}

// Emptying a node does not wait for a canary.
func TestEmptyingANodeDuringAHold(t *testing.T) {
	v := canaryFleet(t, 3, lossWorld(), 10, 100)
	v.goal.Workload.Image = version(1)
	_ = v.pass(t, 3*time.Minute)
	for id, held := range v.world().Allocations {
		if held.Image != version(1) {
			v.fleet.MemoryExecutor.world.Nodes[held.Node].Cordoned = true
			_ = v.pass(t, 3*time.Minute)
			if after := v.world().Allocations[id]; after != nil && after.Node == held.Node {
				t.Fatalf("%s is still on node %s:\n%s", id, held.Node, v.describe())
			}
			v.unbroken(t, "all along")
			return
		}
	}
	t.Fatalf("no copy of the old version:\n%s", v.describe())
}

// An approved rollback is not held, whatever version has copies left.
func TestRollbackOfACanaryIsNotHeld(t *testing.T) {
	for _, after := range []time.Duration{holdTime + 5*time.Minute, 4 * holdTime} {
		t.Run(after.String(), func(t *testing.T) {
			v := canaryFleet(t, 4, oneNode(4), 10, 50, 100)
			first := v.goal.Workload.Image
			v.goal.Workload.Image = version(1)
			_ = v.pass(t, after)
			world := v.fleet.MemoryExecutor.world
			world.KnownGood["web"] = first
			world.Approvals["back"] = &Approval{ID: "back", GoalID: v.goal.ID, Scope: "rollback", Granted: true,
				IssuedAt: v.clock, Subject: version(1), Rollback: first, rollbackWorkload: "web"}
			_ = v.pass(t, 5*time.Minute)
			v.unbroken(t, "all along")
			if share, held := v.share(first); share != 100 || held != 4 {
				t.Fatalf("ends with %d%% on %d copies:\n%s", share, held, v.describe())
			}
		})
	}
}

// The kernel holds a canary by itself, whatever an agent proposes.
func TestKernelHoldsACanary(t *testing.T) {
	v := canaryFleet(t, 3, oneNode(3), 10, 50, 100)
	v.goal.Workload.Image = version(1)
	_ = v.pass(t, 3*time.Minute)
	for id, held := range v.world().Allocations {
		if held.Image == version(1) {
			continue
		}
		for _, serves := range []bool{true, false} {
			world := v.engine.observedWorld()
			world.Allocations[id].Ready = serves
			err := v.engine.Kernel.Authorize(RolloutAgent{}.Descriptor(), v.goal, world, Proposal{
				ID: "p", AgentID: "rollout-agent", GoalID: v.goal.ID, BasedOnRevision: world.Revision,
				Actions: []Action{{ID: "stop", Kind: ActionStopAllocation, Target: id, Workload: "web", Node: "a"}},
			})
			if err == nil || !strings.Contains(err.Error(), "canary") {
				t.Fatalf("%s, which serves %v: %v", id, serves, err)
			}
		}
	}
}

// Versions and counts that change at any moment of a canary, some of them broken,
// with measurements that fail in between.
func TestCanaryChangedAtAnyMomentMissesNoRequest(t *testing.T) {
	eachSeed(t, 100, func(t *testing.T, seed uint64) {
		random := rand.New(rand.NewPCG(seed, 3))
		goal := routeGoal(2 + random.IntN(3))
		goal.Canary = &Canary{Steps: [][]int{{100}, {10, 100}, {50, 100}, {10, 50, 100}, {5, 10, 90, 100}}[random.IntN(5)],
			HoldFor: Duration(random.IntN(4)) * Duration(time.Minute)}
		v := newVisited(t, goal, oneNode(4+random.IntN(2)))
		v.slow = random.IntN(2) == 0
		v.watched(t)
		v.takes = time.Duration(random.IntN(25)) * time.Second
		for n := 2; n < 10; n++ {
			v.goal.Workload.Image = version(random.IntN(n))
			if random.IntN(3) == 0 {
				v.goal.Workload.Replicas = 2 + random.IntN(3)
			}
			v.bad[version(n)] = random.IntN(3) == 0
			for range 1 + random.IntN(6) {
				v.advance(time.Duration(5+random.IntN(40)) * time.Second)
				if random.IntN(4) == 0 {
					v.fresh[fmt.Sprintf("web-%d", random.IntN(4))] = true
				}
				if random.IntN(3) == 0 {
					v.mute[fmt.Sprintf("web-%d", random.IntN(4))] = 1 + random.IntN(3)
				}
				_ = v.run(t)
			}
		}
		v.goal.Workload.Image = version(20)
		if err := v.pass(t, 3*time.Hour); err != nil {
			t.Fatalf("seed %d: %v\n%s", seed, err, v.describe())
		}
		v.unbroken(t, fmt.Sprintf("seed %d", seed))
		if held := v.world().Allocations; len(held) != v.goal.Workload.Replicas {
			t.Fatalf("seed %d: %d copies instead of %d", seed, len(held), v.goal.Workload.Replicas)
		}
	})
}
