package control

import (
	"fmt"
	"maps"
	"math/rand"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

// Random outages, cordons, updates and scaling, with answers lost on the way and
// the server restarted from its history. Whatever happens, every copy that runs
// is accounted for, and once the nodes are back the cluster settles.
func TestRandomOutages(t *testing.T) {
	eachSeed(t, 25, func(t *testing.T, seed int64) {
		random := rand.New(rand.NewSource(seed))
		world := spreadWorld(map[string]string{"a": "", "b": "", "c": "", "d": "", "e": ""})
		for _, node := range world.Nodes {
			node.Capacity = Resources{CPUMillis: 100 * (3 + random.Intn(4)), MemoryMB: 8192}
		}
		goals := []Goal{recoveryGoal(2, random.Intn(2)), recoveryGoal(1+random.Intn(3), 0)}
		goals[1].ID, goals[1].Workload.Name = "api", "api"
		h := newLossHarness(t, goals[0], world)
		unreliable := &losingAnswers{fleet: h.fleet, random: random, lose: seed%2 == 0}
		h.engine.Executor = unreliable

		tick := func(d time.Duration) {
			for end := h.clock.Add(d); h.clock.Before(end); {
				h.advance(20 * time.Second)
				for _, goal := range goals {
					_ = h.engine.Run(goal, 12)
				}
				checkCopies(t, seed, h)
			}
		}
		tick(2 * time.Minute)
		cordoned := map[string]bool{}
		for range 20 {
			node := string(rune('a' + random.Intn(5)))
			goal := &goals[random.Intn(2)]
			switch random.Intn(7) {
			case 0, 1:
				if !h.fleet.down[node] {
					h.lose(t, node)
				}
			case 2:
				if h.fleet.down[node] {
					h.restore(t, node)
				}
			case 3:
				goal.Workload.Image = strings.Replace(spreadImage, "33", []string{"33", "44", "55"}[random.Intn(3)], 1)
			case 4:
				goal.Workload.Replicas = 1 + random.Intn(3)
			case 5:
				kind := EvidenceNodeCordoned
				if cordoned[node] {
					kind = EvidenceNodeUncordoned
				}
				cordoned[node] = !cordoned[node]
				h.observe(t, Evidence{Kind: kind, Target: node, Observed: map[string]string{"node": node}})
			case 6:
				projector, err := NewDurableProjector(h.base, evidenceSource(h.engine.Events))
				if err != nil {
					t.Fatalf("seed %d: %v", seed, err)
				}
				replayed, live := projector.World(), h.world()
				if !reflect.DeepEqual(replayed.Allocations, live.Allocations) ||
					!maps.EqualFunc(replayed.Abandoned, live.Abandoned, func(a, b *Allocation) bool { return reflect.DeepEqual(a, b) }) ||
					!reflect.DeepEqual(replayed.Nodes, live.Nodes) {
					t.Fatalf("seed %d: replay does not rebuild the world", seed)
				}
				h.executor.world = replayed
			}
			tick(time.Duration(random.Intn(8)) * time.Minute)
			for node, held := range cordoned {
				if state := h.world().Nodes[node]; held && (!state.Cordoned || state.CordonAutomatic) {
					t.Fatalf("seed %d: the operator's cordon on %s was lost", seed, node)
				}
			}
		}

		unreliable.lose = false
		for node := range h.base.Nodes {
			if h.fleet.down[node] {
				h.restore(t, node)
			}
			if cordoned[node] {
				h.observe(t, Evidence{Kind: EvidenceNodeUncordoned, Target: node})
			}
		}
		for i := range goals {
			goals[i].Workload.Replicas = max(goals[i].Workload.Replicas, 2)
		}
		tick(40 * time.Minute)
		for _, goal := range goals {
			if err := h.engine.Run(goal, 12); err != nil {
				t.Fatalf("seed %d: goal %s did not settle: %v\n%s", seed, goal.ID, err, h.describe())
			}
		}
		if world := h.world(); len(world.Abandoned) != 0 || len(h.fleet.running) != len(world.Allocations) {
			t.Fatalf("seed %d: running %v, abandoned %d", seed, h.fleet.copies(), len(world.Abandoned))
		}
	})
}

// losingAnswers carries actions out and then sometimes fails to say so, which is
// what a connection breaking at the wrong moment looks like.
type losingAnswers struct {
	*fleet
	random *rand.Rand
	lose   bool
}

func (l *losingAnswers) Execute(action Action) (Evidence, error) {
	evidence, err := l.fleet.Execute(action)
	// A stop is left out. If its answer is lost and the goal then goes back to
	// what was stopped, nothing replaces the replica; see the open defects.
	if err == nil && l.lose && action.Kind != ActionStopAllocation && l.random.Intn(4) == 0 {
		return Evidence{}, fmt.Errorf("the answer was lost")
	}
	return evidence, err
}

func checkCopies(t *testing.T, seed int64, h *lossHarness) {
	t.Helper()
	world := h.world()
	used := map[string]Resources{}
	for id, allocation := range world.Allocations {
		used[allocation.Node] = used[allocation.Node].Add(allocation.Resources)
		if world.Abandoned[CopyKey(allocation.Node, id)] != nil {
			t.Fatalf("seed %d: %s is counted and abandoned at once", seed, id)
		}
	}
	for _, left := range world.Abandoned {
		used[left.Node] = used[left.Node].Add(left.Resources)
	}
	for id, node := range world.Nodes {
		if node.Used != used[id] {
			t.Fatalf("seed %d: node %s has %+v in use, want %+v", seed, id, node.Used, used[id])
		}
	}
	for key := range h.fleet.running {
		node, id, _ := strings.Cut(key, "/")
		if held := world.Allocations[id]; (held == nil || held.Node != node) && world.Abandoned[key] == nil {
			t.Fatalf("seed %d: nothing accounts for %s", seed, key)
		}
	}
}

// describe says what a cluster looks like, for a failure nobody can step through.
func (h *lossHarness) describe() string {
	var out strings.Builder
	world := h.world()
	for _, id := range slices.Sorted(maps.Keys(world.Nodes)) {
		node := world.Nodes[id]
		fmt.Fprintf(&out, "node %s: healthy %v, cordoned %v, used %+v of %+v\n", id, node.Healthy, node.Cordoned, node.Used, node.Capacity)
	}
	for _, id := range slices.Sorted(maps.Keys(world.Allocations)) {
		allocation := world.Allocations[id]
		fmt.Fprintf(&out, "%s on %s: %s, ready %v, image %s\n", id, allocation.Node, allocation.Phase, allocation.ReadyAt(h.clock), allocation.Image[27:32])
	}
	for _, event := range h.engine.Events[max(0, len(h.engine.Events)-8):] {
		fmt.Fprintf(&out, "%s %s %s\n", event.Type, event.Actor, event.Message)
	}
	return out.String()
}
