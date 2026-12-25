package control

import (
	"errors"
	"testing"
	"time"
)

// fine reports whether a goal needs nobody: it is met, or it waits on purpose.
func fine(err error) bool {
	var pacing Pacing
	return err == nil || errors.As(err, &pacing) && pacing.Chosen
}

// worst drives the goal and returns the smallest share of any quarter of an hour in which
// it was fine, in percent. An alert that asks for less than half is what this stands for.
func (v *visited) worst(t *testing.T, long time.Duration) int {
	t.Helper()
	const every, window = 20 * time.Second, 45
	var states []bool
	for range int(long / every) {
		states = append(states, fine(v.pass(t, every)))
	}
	least := window
	for i := range len(states) - window + 1 {
		good := 0
		for _, state := range states[i : i+window] {
			if state {
				good++
			}
		}
		least = min(least, good)
	}
	return least * 100 / window
}

// A rollout that takes its time on purpose is no reason to call anybody.
func TestPlannedWaitIsTold(t *testing.T) {
	for _, copies := range []int{2, 4, 6} {
		for _, slow := range []bool{false, true} {
			v := canaryFleet(t, copies, oneNode(copies), 10, 50, 100)
			v.slow = slow
			v.goal.Workload.Image = version(1)
			if share := v.worst(t, 40*time.Minute); share < 70 {
				t.Errorf("%d copies, slow %v: fine for only %d%% of a quarter of an hour", copies, slow, share)
			}
			if err := v.pass(t, time.Minute); err != nil {
				t.Errorf("%d copies, slow %v: not finished: %v", copies, slow, err)
			}
		}
	}

	v := newVisited(t, servedBy("a", 2), linked(lossWorld()))
	v.watched(t)
	v.goal = v.goal.Clone()
	v.goal.Route.Node = "c"
	v.settle(t, "with both")
	v.goal.Workload.Image = version(2)
	if share := v.worst(t, 20*time.Minute); share < 70 {
		t.Errorf("a route that moves: fine for only %d%% of a quarter of an hour", share)
	}
}

// The same wait hides nothing: a version that does not serve is a fault, also while
// a canary holds, and so is a copy of the old one that is gone.
func TestFaultDuringAPlannedWaitIsTold(t *testing.T) {
	for _, copies := range []int{2, 4} {
		v := canaryFleet(t, copies, oneNode(copies), 10, 50, 100)
		v.goal.Workload.Image = version(1)
		if err := v.pass(t, 5*time.Minute); err == nil || !fine(err) {
			t.Fatalf("before: %v", err)
		}
		v.bad[version(1)] = true
		_ = v.pass(t, 2*time.Minute)
		var bad int
		for range 60 {
			if !fine(v.pass(t, 20*time.Second)) {
				bad++
			}
		}
		if bad < 50 {
			t.Errorf("%d copies: the new version serves nobody, and only %d of 60 looks say so", copies, bad)
		}

		v = canaryFleet(t, copies, oneNode(copies), 10, 50, 100)
		old := v.goal.Workload.Image
		v.goal.Workload.Image = version(1)
		_ = v.pass(t, 5*time.Minute)
		v.bad[old] = true
		_ = v.pass(t, 2*time.Minute)
		if err := v.pass(t, 20*time.Second); fine(err) {
			t.Errorf("%d copies: the old version serves nobody, and the goal says %v", copies, err)
		}
	}
}

// Every copy serves, and nobody gets to them: the gateway is down.
func TestDeadRouteDuringAPlannedWaitIsTold(t *testing.T) {
	v := canaryFleet(t, 2, oneNode(2), 10, 50, 100)
	v.goal.Workload.Image = version(1)
	if err := v.pass(t, 5*time.Minute); err == nil || !fine(err) {
		t.Fatalf("before: %v", err)
	}
	world := v.world()
	world.Routes[routeHost].Reachable = false
	pacing, held := Kernel{Policy: DefaultPolicy()}.Paced(v.goal, world)
	if !held || pacing.Chosen {
		t.Fatalf("held %v: %+v", held, pacing)
	}
}

// A backoff is waited for as well, and nobody chose it.
func TestBackoffIsNotChosen(t *testing.T) {
	world := recoveryWorld()
	world.ObservedAt = time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC)
	world.Backoff = map[string]*Backoff{}
	recordFailure(&world, "web-0", world.ObservedAt)
	pacing, held := Kernel{Policy: DefaultPolicy()}.Paced(recoveryGoal(1, 0), world)
	if !held || pacing.Chosen {
		t.Fatalf("held %v: %+v", held, pacing)
	}
}
