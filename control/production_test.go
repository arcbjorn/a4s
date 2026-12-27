package control

import (
	"math"
	"strings"
	"testing"
	"time"
)

func productionGoal() Goal {
	goal := hungGoal()
	goal.Workload.User = "1000:1000"
	goal.Workload.Policy = &NetworkPolicy{}
	goal.Constraints.AllowedNodes = []string{"a"}
	return goal
}

func TestProductionWantsDecisions(t *testing.T) {
	if err := CheckProduction(productionGoal(), nil); err != nil {
		t.Fatal(err)
	}
	for want, change := range map[string]func(*Goal){
		"network policy":            func(g *Goal) { g.Workload.Policy = nil },
		"states no user":            func(g *Goal) { g.Workload.User = "" },
		"starts as root":            func(g *Goal) { g.Workload.User = "0:1000" },
		"constraints.allowed_nodes": func(g *Goal) { g.Constraints.AllowedNodes = nil },
		"name the node":             func(g *Goal) { g.Route = &RouteSpec{Host: "a.example", Port: 443, Exposure: "public"} },
	} {
		goal := productionGoal()
		change(&goal)
		if err := CheckProduction(goal, nil); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v", want, err)
		}
	}
	goal := productionGoal()
	goal.Workload.User = ""
	granted := &WorkloadPolicy{Grants: []WorkloadGrant{{Goal: goal.ID, Workload: goal.Workload.Name, Root: true}}}
	if err := CheckProduction(goal, granted); err != nil {
		t.Errorf("a workload that may start as root is refused: %v", err)
	}
}

// A stricter rule must not take away what it would not let back in.
func TestProductionLeavesUnfitCopiesAlone(t *testing.T) {
	kernel := Kernel{Policy: DefaultPolicy()}
	kernel.Policy.Environment = Production
	goal := productionGoal()
	goal.Workload.Policy = nil
	stop := Proposal{Actions: []Action{{Kind: ActionStopAllocation}}}
	if err := kernel.checkProduction(goal, stop); err == nil {
		t.Error("a copy that could not be made again is stopped")
	}
	if err := kernel.checkProduction(goal.Leaving(), stop); err != nil {
		t.Errorf("a goal cannot be ended: %v", err)
	}
}

// Room that one goal is about to use is not there for another, and is there again when
// the plan has ended.
func TestPlansKeepTheirRoom(t *testing.T) {
	leases := NewLeaseManager()
	wanted := Resources{CPUMillis: 3000, MemoryMB: 1024}
	leases.reserve("one", "first", []Action{{Kind: ActionCreateAllocation, Target: "a-0", Node: "a", Resources: wanted}})
	for _, test := range []struct {
		goal string
		used Resources
	}{{"first", Resources{}}, {"second", wanted}} {
		world := spreadWorld(map[string]string{"a": ""})
		leases.reserved(test.goal, &world)
		if world.Nodes["a"].Used != test.used || Commitment(world).Resources != test.used {
			t.Errorf("goal %s sees %v used", test.goal, world.Nodes["a"].Used)
		}
	}
	leases.Release("one")
	world := spreadWorld(map[string]string{"a": ""})
	if leases.reserved("second", &world); world.Nodes["a"].Used != (Resources{}) {
		t.Error("the room is kept after the plan has ended")
	}
}

// Which controller goes on, and which has to stop, is decided by the epoch alone.
func TestEpochs(t *testing.T) {
	first, err := NextEpoch("")
	if err != nil {
		t.Fatal(err)
	}
	second, err := NextEpoch(first)
	if err != nil {
		t.Fatal(err)
	}
	twin, err := NextEpoch(first)
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		served, offered string
		refused         bool
	}{
		{"", "", false}, {"", first, false}, {first, first, false}, {first, second, false},
		{first, "", true}, {second, first, true}, {second, twin, true},
	} {
		if got := Outranks(test.served, test.offered); got != test.refused {
			t.Errorf("served %q, offered %q: refused %v", test.served, test.offered, got)
		}
	}
	// A number that is too high for a measurement is the highest, and not the lowest. Nothing comes after it.
	const highest = "18446744073709551615-ff"
	if !Outranks(highest, second) || Outranks(second, highest) || EpochNumber(highest) != math.MaxInt64 {
		t.Errorf("%s counts as %d", highest, EpochNumber(highest))
	}
	if next, err := NextEpoch(highest); err == nil {
		t.Errorf("after the last one comes %s", next)
	}
	events := []Event{EpochStarted(first, "a", "b", time.Now()), {Type: EventGoalSubmitted}, EpochStarted(second, "a", "b", time.Now())}
	if got := CurrentEpoch(events); got != second {
		t.Errorf("the history is in epoch %q", got)
	}
}
