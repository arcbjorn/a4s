package control

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

// failing is a fleet on which chosen actions do not work out.
type failing struct {
	*fleet
	// fail decides whether an action fails, and whether it was carried out
	// before it did.
	fail func(Action) (fails, carriedOut bool)
	// tried counts the attempts at each action.
	tried map[string]int
}

func (f *failing) Execute(action Action) (Evidence, error) {
	f.tried[action.ID]++
	fails, carriedOut := f.fail(action)
	if fails && !carriedOut {
		return Evidence{}, errors.New("the node refused")
	}
	evidence, err := f.fleet.Execute(action)
	if fails {
		return Evidence{}, errors.New("the answer was lost")
	}
	return evidence, err
}

// emptyNodes is a cluster that has yet to pull anything.
func emptyNodes() World {
	world := lossWorld()
	for _, node := range world.Nodes {
		node.Images = nil
	}
	return world
}

func failWith(h *lossHarness, fail func(Action) (bool, bool)) *failing {
	f := &failing{fleet: h.fleet, fail: fail, tried: map[string]int{}}
	h.engine.Executor = f
	return f
}

// Placing a replica takes several steps, and any of them can fail. One that was
// created and never started used to hold its slot for good.
func TestPlacementFinishesWhatItStarted(t *testing.T) {
	for _, kind := range []ActionKind{ActionPullImage, ActionCreateAllocation, ActionCreateVolume,
		ActionAttachVolume, ActionMountSecret, ActionAttachNetwork, ActionStartAllocation} {
		for _, carriedOut := range []bool{false, true} {
			goal := recoveryGoal(2, 0)
			if kind == ActionCreateVolume || kind == ActionAttachVolume {
				goal = recoveryGoal(1, 0)
				goal.Workload.Stateful = true
				goal.Workload.Volumes = []VolumeRef{{Name: "data", MountPath: "/data"}}
			}
			goal.Workload.Secrets = []SecretRef{{Name: "token", Version: "1", MountPath: "/run/token"}}
			h := newLossHarness(t, goal, emptyNodes())
			failed := false
			failWith(h, func(action Action) (bool, bool) {
				if action.Kind == kind && !failed {
					failed = true
					return true, carriedOut
				}
				return false, false
			})
			if err := h.pass(t, 5*time.Minute); err != nil || !failed {
				t.Errorf("%s failed once (carried out: %v) and the goal is still unmet: %v", kind, carriedOut, err)
			}
			if got := h.fleet.copies(); len(got) != goal.Workload.Replicas {
				t.Errorf("%s: running %v", kind, got)
			}
			if left := len(h.engine.Retries.failing); left != 0 {
				t.Errorf("%s: %d failures remembered after it worked", kind, left)
			}
		}
	}
}

// However many steps a replica takes, placement has to stay within what the
// kernel accepts. Two replicas with a port and one secret were already too many.
func TestPlacementStaysWithinTheActionLimit(t *testing.T) {
	for secrets := range 14 {
		goal := recoveryGoal(3, 0)
		for i := range secrets {
			name := fmt.Sprintf("token-%d", i)
			goal.Workload.Secrets = append(goal.Workload.Secrets,
				SecretRef{Name: name, Version: "1", MountPath: "/run/" + name})
		}
		h := newLossHarness(t, goal, emptyNodes())
		if err := h.pass(t, 2*time.Minute); err != nil {
			t.Errorf("%d secrets: %v", secrets, err)
			continue
		}
		for id, allocation := range h.world().Allocations {
			if len(allocation.Secrets) != secrets || allocation.Phase != AllocationRunning {
				t.Errorf("%d secrets: %s is %s with %d of them", secrets, id, allocation.Phase, len(allocation.Secrets))
			}
		}
	}
}

// What was already done is not done again, and the kernel accepts the rest.
func TestResumedPlacementSkipsFinishedSteps(t *testing.T) {
	goal, world := recoveryGoal(1, 0), lossWorld()
	goal.Workload.Secrets = []SecretRef{{Name: "token", Version: "2", MountPath: "/run/token"}}
	world.Allocations["web-0"] = &Allocation{ID: "web-0", Workload: "web", Node: "b", Image: spreadImage,
		Resources: goal.Workload.Resources, Phase: AllocationCreated, Address: "10.42.0.2",
		Secrets: map[string]string{"token": "1"}}
	world.normalize()
	kinds := func() []ActionKind {
		t.Helper()
		proposal, err := PlacementAgent{}.Propose(goal, world)
		if err != nil {
			t.Fatal(err)
		}
		var kinds []ActionKind
		for _, action := range proposal.Actions {
			if action.Node != "b" {
				t.Errorf("%s was moved to node %q", action.ID, action.Node)
			}
			kinds = append(kinds, action.Kind)
		}
		if len(kinds) > 0 {
			if err := (Kernel{Policy: DefaultPolicy()}).Authorize(
				PlacementAgent{}.Descriptor(), goal, world, proposal); err != nil {
				t.Error(err)
			}
		}
		return kinds
	}
	if got := kinds(); !slices.Equal(got, []ActionKind{ActionMountSecret, ActionStartAllocation}) {
		t.Errorf("with an outdated secret: %v", got)
	}
	world.Allocations["web-0"].Secrets["token"] = "2"
	if got := kinds(); !slices.Equal(got, []ActionKind{ActionStartAllocation}) {
		t.Errorf("with everything in place: %v", got)
	}
	world.Allocations["web-0"].Image = strings.Replace(spreadImage, "33", "44", 1)
	if got := kinds(); len(got) != 0 {
		t.Errorf("with an image the goal no longer asks for: %v", got)
	}
	world.Allocations["web-0"].Image = spreadImage
	world.Nodes["b"].Healthy = false
	if got := kinds(); len(got) != 0 {
		t.Errorf("on a node that is not answering: %v", got)
	}
}

// An update has to get past a replica that never started, too.
func TestRolloutClearsWhatNeverStarted(t *testing.T) {
	h := newLossHarness(t, recoveryGoal(2, 0), lossWorld())
	failWith(h, func(action Action) (bool, bool) {
		return action.ID == "start-web-0" && h.goal.Workload.Image == spreadImage, false
	})
	if err := h.pass(t, 2*time.Minute); err == nil {
		t.Fatal("a goal with a replica that cannot start was reported met")
	}
	h.goal.Workload.Image = strings.Replace(spreadImage, "33", "44", 1)
	if err := h.pass(t, 5*time.Minute); err != nil {
		t.Fatalf("the image that works was never tried: %v", err)
	}
}

// Room for some of the replicas is used, and the rest is reported.
func TestPlacementPlacesWhatFits(t *testing.T) {
	goal := recoveryGoal(3, 0)
	world := spreadWorld(map[string]string{"a": ""})
	world.Nodes["a"].Capacity = Resources{CPUMillis: goal.Workload.Resources.CPUMillis, MemoryMB: 8192}
	h := newLossHarness(t, goal, world)
	if err := h.pass(t, time.Minute); err == nil {
		t.Fatal("three replicas were reported in room for one")
	}
	h.want(t, "with room for one", "a/web-0")
	if got := (LogDiagnoser{}).Diagnose(goal.ID, h.engine.Events, h.world()).String(); !strings.Contains(got, "capacity") {
		t.Errorf("the diagnosis does not mention capacity:\n%s", got)
	}
}
