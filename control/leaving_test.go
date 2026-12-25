package control

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

// left says what is still there of a harness's workload.
func (v *visited) left() string {
	world := v.world()
	var left []string
	for id := range world.Allocations {
		left = append(left, id)
	}
	for id := range world.Abandoned {
		left = append(left, "abandoned "+id)
	}
	for host := range world.Routes {
		left = append(left, host)
	}
	slices.Sort(left)
	return strings.Join(append(left, v.fleet.copies()...), " ")
}

// Whatever a goal has created is gone when it leaves, and until its route is, everybody
// who comes through it still gets an answer.
func TestLeavingGoalTakesEverythingAway(t *testing.T) {
	for copies := 1; copies <= 4; copies++ {
		for where, world := range map[string]World{"one full node": oneNode(copies), "three nodes": lossWorld()} {
			t.Run(fmt.Sprintf("%d copies, %s", copies, where), func(t *testing.T) {
				v := newVisited(t, routeGoal(copies), world)
				v.watched(t)
				v.goal = v.goal.Leaving()
				unserved := false
				v.fleet.after[ActionStopAllocation] = func() { unserved = unserved || len(v.given) > 0 }
				if err := v.pass(t, 10*time.Minute); err != nil {
					t.Fatalf("%v\n%s", err, v.describe())
				}
				if left := v.left(); left != "" {
					t.Fatalf("left: %s", left)
				}
				if unserved {
					t.Fatal("a copy was stopped while a gateway still had the route")
				}
			})
		}
	}
}

// In the middle of an update there are copies of two versions, and one that is broken. All
// of them go.
func TestLeavingInTheMiddleOfAnUpdate(t *testing.T) {
	for _, copies := range []int{1, 3} {
		v := newVisited(t, routeGoal(copies), lossWorld())
		v.watched(t)
		v.goal.Workload.Image = version(1)
		v.bad[version(1)] = true
		_ = v.pass(t, 2*time.Minute)
		v.goal = v.goal.Leaving()
		if err := v.pass(t, 10*time.Minute); err != nil || v.left() != "" {
			t.Fatalf("%d copies: %v, left: %s", copies, err, v.left())
		}
	}
}

// Nor does it matter how the copies are: whether they serve is not worth waiting for, and
// a version that crashed asks for no rollback any more.
func TestLeavingDoesNotCareHowTheCopiesAre(t *testing.T) {
	t.Run("not known", func(t *testing.T) {
		v := newVisited(t, routeGoal(3), lossWorld())
		v.watched(t)
		for id := range v.world().Allocations {
			v.mute[id] = 1000
		}
		v.advance(2 * DefaultReadinessTTL)
		v.goal = v.goal.Leaving()
		if err := v.pass(t, 5*time.Minute); err != nil || v.left() != "" {
			t.Fatalf("%v, left: %s", err, v.left())
		}
	})
	t.Run("crashed", func(t *testing.T) {
		v := newVisited(t, routeGoal(1), lossWorld())
		v.watched(t)
		v.goal.Workload.Image = version(1)
		v.executor.world.Allocations["web-0"].Image = version(1)
		v.observe(t, Evidence{Kind: EvidenceAllocationFailed, Target: "web-0",
			Observed: map[string]string{"exit_code": "1", "restarts": "5"}})
		v.goal = v.goal.Leaving()
		if _, failed := RollbackTarget(v.goal, v.world()); failed {
			t.Fatal("a rollback is asked for")
		}
		if err := v.pass(t, 5*time.Minute); err != nil || v.left() != "" {
			t.Fatalf("%v, left: %s", err, v.left())
		}
	})
}

// What a node that cannot be reached still has is not forgotten.
func TestLeavingWaitsForANodeThatIsAway(t *testing.T) {
	for name, away := range map[string]time.Duration{"for a moment": time.Minute, "for an hour": time.Hour} {
		t.Run(name, func(t *testing.T) {
			v := newVisited(t, routeGoal(3), lossWorld())
			v.watched(t)
			v.lose(t, "b")
			v.goal = v.goal.Leaving()
			err := v.pass(t, away)
			if err == nil {
				t.Fatalf("done while node b still runs %v", v.fleet.copies())
			}
			if away > 5*time.Minute && !strings.Contains(err.Error(), `node "b"`) {
				t.Fatalf("nothing says what it waits for: %v", err)
			}
			if got := v.fleet.copies(); len(got) != 1 || !strings.HasPrefix(got[0], "b/") {
				t.Fatalf("running %v", got)
			}
			v.restore(t, "b")
			if err := v.pass(t, 5*time.Minute); err != nil || v.left() != "" {
				t.Fatalf("after the node came back: %v, left: %s", err, v.left())
			}
		})
	}
	t.Run("and is taken out of the inventory", func(t *testing.T) {
		v := newVisited(t, routeGoal(3), lossWorld())
		v.watched(t)
		v.lose(t, "b")
		v.goal = v.goal.Leaving()
		if err := v.pass(t, 5*time.Minute); err == nil {
			t.Fatal("done too early")
		}
		v.executor.world.Nodes["b"].Absent = true
		if err := v.pass(t, 5*time.Minute); err != nil {
			t.Fatalf("a node that is gone for good holds it up: %v", err)
		}
	})
}

// A job is stopped in the middle of a run, and does not run again.
func TestLeavingJobStops(t *testing.T) {
	h := newJobHarness(t, jobGoal())
	h.must(t, h.until(t, "13:05"))
	if len(h.fleet.running) != 1 {
		t.Fatalf("running %v", h.fleet.copies())
	}
	h.goal = h.goal.Leaving()
	h.must(t, h.until(t, "13:08"))
	if len(h.fleet.running) != 0 {
		t.Fatalf("still running %v", h.fleet.copies())
	}
	h.must(t, h.until(t, "15:30"))
	if h.fleet.starts != 1 || len(h.world().Allocations) != 0 || len(h.fleet.running) != 0 {
		t.Fatalf("%d starts, %d copies in the world, running %v", h.fleet.starts, len(h.world().Allocations), h.fleet.copies())
	}
}

// Data is only let go of with an operator's approval. Until then the workload is not
// touched at all: it keeps its route and serves.
func TestLeavingKeepsDurableDataUntilApproved(t *testing.T) {
	goal := routeGoal(1)
	goal.Workload.Volumes = []VolumeRef{{Name: "data", MountPath: "/data"}}
	goal.Workload.Stateful = true
	v := newVisited(t, goal, oneNode(1))
	v.watched(t)
	before := v.left()
	v.goal = goal.Leaving()
	err := v.pass(t, 5*time.Minute)
	if err == nil || !strings.Contains(err.Error(), "destroy-stateful") {
		t.Fatalf("got %v", err)
	}
	if after := v.left(); after != before {
		t.Fatalf("had %s, has %s", before, after)
	}
	v.unbroken(t, "while it waits for an approval")

	v.executor.world.Approvals["yes"] = &Approval{
		ID: "yes", GoalID: goal.ID, Scope: "destroy-stateful", IssuedBy: "operator:test", Granted: true,
	}
	if err := v.pass(t, 5*time.Minute); err != nil || v.left() != "" {
		t.Fatalf("after the approval: %v, left: %s\n%s", err, v.left(), v.describe())
	}
	if volume := v.world().Volumes["data"]; volume == nil || volume.Owner != "" {
		t.Fatalf("the volume is %+v", volume)
	}
}

// The kernel holds an agent to the order as well.
func TestKernelKeepsCopiesWhileTheirRouteIsServed(t *testing.T) {
	v := newVisited(t, routeGoal(1), lossWorld())
	v.watched(t)
	world, goal := v.engine.observedWorld(), v.goal.Leaving()
	proposal := Proposal{ID: "p", AgentID: "rollout-agent", GoalID: goal.ID, BasedOnRevision: world.Revision,
		Actions: retire(world.Allocations["web-0"])}
	err := v.engine.Kernel.Authorize(RolloutAgent{}.Descriptor(), goal, world, proposal)
	if err == nil || !strings.Contains(err.Error(), "until the route is removed") {
		t.Fatalf("got %v", err)
	}
}

func TestAgentsOfALeavingGoalFinishTheirTask(t *testing.T) {
	goal, world := agentGoal(), agentWorld(t)
	world.Allocations["triage-0"] = &Allocation{
		ID: "triage-0", Workload: "triage", Node: "base", Image: goal.Workload.Image,
		Resources: goal.Workload.Resources, Phase: AllocationRunning, Task: "task-1",
		Ready: true, ReadyExpiresAt: world.ObservedAt.Add(time.Minute),
	}
	proposal, err := RolloutAgent{}.Propose(goal.Leaving(), world)
	if err != nil || len(proposal.Actions) != 1 || proposal.Actions[0].Kind != ActionDrainAllocation {
		t.Fatalf("proposed %+v, %v", proposal.Actions, err)
	}
}

func TestLeavingChangesNothingAboutTheGoalItself(t *testing.T) {
	goal := agentGoal()
	goal.Workload.Runtime.Queue = "work"
	before := goal.Clone()
	if gone := goal.Leaving(); gone.Workload.Runtime.Queue != "" || !goal.Equal(before) {
		t.Fatalf("queue %q; the goal changed: %v", gone.Workload.Runtime.Queue, !goal.Equal(before))
	}
	scenario := Scenario{Goal: goal.Leaving(), World: agentWorld(t)}
	if err := scenario.NormalizeAndValidate(); err == nil {
		t.Fatal("a goal that asks for nothing can be submitted")
	}
}
