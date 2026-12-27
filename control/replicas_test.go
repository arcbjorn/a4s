package control

import (
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"
)

func everyNodeGoal() Goal {
	goal := recoveryGoal(1, 0)
	goal.Workload.Placement = &Placement{EveryNode: true}
	return goal
}

// clusterGoal has three copies with a volume each, and may replace them without an approval.
func clusterGoal(t *testing.T, h func(Goal) *lossHarness) *lossHarness {
	t.Helper()
	goal := recoveryGoal(3, 0)
	goal.Workload.Volumes = []VolumeRef{{Name: "data", MountPath: "/data", Each: true}}
	goal.Workload.Stateful = true
	harness := h(goal)
	harness.approve(t, "destroy-stateful")
	return harness
}

func (h *lossHarness) approve(t *testing.T, scope string) {
	t.Helper()
	h.observe(t, Evidence{Kind: EvidenceApprovalGranted, Target: "ok-" + scope, Observed: map[string]string{
		"goal": h.goal.ID, "scope": scope, "issued_by": "operator:test", "expires_at": h.clock.Add(1000 * time.Hour).Format(time.RFC3339Nano)}})
}

// check fails if two copies of one that runs on every node share a node, or if a copy holds data
// that is not its own.
func (h *lossHarness) check(t *testing.T, when string) {
	t.Helper()
	world, on := h.world(), map[string]string{}
	for _, id := range sortedNames(world.Allocations) {
		held := world.Allocations[id]
		if h.goal.everyNode() {
			if other := on[held.Node]; other != "" {
				t.Fatalf("%s: %s and %s are both on node %s", when, other, id, held.Node)
			}
			on[held.Node] = id
		}
		for name := range held.Volumes {
			volume := world.Volumes[name]
			if !slices.ContainsFunc(h.goal.Workload.volumesOf(held.Replica), func(ref VolumeRef) bool { return ref.Name == name }) ||
				volume.Node != held.Node || volume.Owner != id {
				t.Fatalf("%s: %s on node %s holds volume %q, which is %+v", when, id, held.Node, name, volume)
			}
		}
	}
}

// why is what the last run said about what holds the goal up.
func (h *lossHarness) why() string {
	var said []string
	for _, event := range slices.Backward(h.engine.Events) {
		if event.Type == EventGoalBlocked && len(said) > 0 {
			break
		}
		if event.Message != "" {
			said = append(said, event.Message)
		}
		if len(said) > 8 {
			break
		}
	}
	return strings.Join(said, "; ")
}

func TestACopyOnEveryNode(t *testing.T) {
	h := newLossHarness(t, everyNodeGoal(), lossWorld())
	if err := h.pass(t, 2*time.Minute); err != nil {
		t.Fatal(err)
	}
	h.want(t, "at first", "a/web-0", "b/web-1", "c/web-2")

	// A node is lost. Nothing is started elsewhere, and the goal is about the nodes that answer.
	h.lose(t, "b")
	if err := h.pass(t, 3*NodeFailureGrace); err != nil {
		t.Fatalf("a lost node holds the others up: %v", err)
	}
	h.want(t, "without b", "a/web-0", "b/web-1", "c/web-2")
	if len(h.world().Abandoned) != 0 {
		t.Fatalf("a copy was given up on: %v", h.world().Abandoned)
	}

	// Meanwhile there is a new version. The others get it one at a time, and b does when it is back.
	old := h.goal.Workload.Image
	h.goal.Workload.Image = strings.Replace(old, "33", "44", 1)
	if err := h.pass(t, 5*time.Minute); err != nil {
		t.Fatal(err)
	}
	if world := h.world(); world.Allocations["web-0"].Image == old || world.Allocations["web-2"].Image == old || world.Allocations["web-1"].Image != old {
		t.Fatalf("the update went to the wrong nodes: %+v", world.Allocations["web-1"])
	}
	h.restore(t, "b")
	if err := h.pass(t, 5*time.Minute); err != nil {
		t.Fatal(err)
	}
	h.want(t, "with b again", "a/web-0", "b/web-1", "c/web-2")
	if h.world().Allocations["web-1"].Image == old {
		t.Fatal("the node that came back kept the old version")
	}
	h.check(t, "in the end")
}

func TestANewNodeGetsACopyAndARemovedOneLosesIt(t *testing.T) {
	world := lossWorld()
	delete(world.Nodes, "c")
	h := newLossHarness(t, everyNodeGoal(), world)
	if err := h.pass(t, time.Minute); err != nil {
		t.Fatal(err)
	}
	h.want(t, "with two nodes", "a/web-0", "b/web-1")

	added := *h.world().Nodes["a"]
	added.ID, added.Used, added.Domain = "c", Resources{}, ""
	h.executor.world.Nodes["c"] = &added
	if err := h.pass(t, time.Minute); err != nil {
		t.Fatal(err)
	}
	h.want(t, "with a third", "a/web-0", "b/web-1", "c/web-2")

	// The one in the middle is taken out of the inventory for good.
	h.lose(t, "b")
	h.executor.world.Nodes["b"].Absent = true
	if err := h.pass(t, 3*NodeFailureGrace); err != nil {
		t.Fatalf("a node that is gone for good holds the goal up: %v", err)
	}
	if world := h.world(); world.Allocations["web-1"] != nil || world.Allocations["web-0"] == nil || world.Allocations["web-2"] == nil {
		t.Fatalf("copies %v", sortedNames(world.Allocations))
	}
}

// An operator empties a node. What belongs to it stays, and is updated afterwards.
func TestACopyOnEveryNodeStaysOnACordonedOne(t *testing.T) {
	h := newLossHarness(t, everyNodeGoal(), lossWorld())
	if err := h.pass(t, 2*time.Minute); err != nil {
		t.Fatal(err)
	}
	node := h.executor.world.Nodes["b"]
	node.cordon("maintenance", false)
	old := h.goal.Workload.Image
	h.goal.Workload.Image = strings.Replace(old, "33", "44", 1)
	if err := h.pass(t, 5*time.Minute); err != nil {
		t.Fatal(err)
	}
	h.want(t, "while cordoned", "a/web-0", "b/web-1", "c/web-2")
	world := h.world().WithGoals([]Goal{h.goal})
	if world.Allocations["web-1"].Image != old || world.Allocations["web-2"].Image == old {
		t.Fatal("the copy on the cordoned node was replaced, or another one was not")
	}
	if report := PlanEvacuation(world, "b"); !report.Empty() || !slices.Equal(report.Staying, []string{"web-1"}) {
		t.Fatalf("what is left there: %+v", report)
	}
	if serving, wanted, _ := Copies(h.goal, world); wanted != 2 || serving < 2 {
		t.Fatalf("%d of %d", serving, wanted)
	}
	h.executor.world.Nodes["b"].uncordon(false)
	if err := h.pass(t, 3*time.Minute); err != nil || h.world().Allocations["web-1"].Image == old {
		t.Fatalf("it is not updated once the node is back: %v", err)
	}
}

// One node without room is named, and the others get their copies.
func TestANodeWithoutRoomDoesNotHoldUpTheOthers(t *testing.T) {
	world := lossWorld()
	world.Nodes["a"].Capacity = Resources{CPUMillis: 1, MemoryMB: 1}
	h := newLossHarness(t, everyNodeGoal(), world)
	err := h.pass(t, 2*time.Minute)
	if err == nil || !strings.Contains(h.why(), `node "a" has no replica`) {
		t.Fatalf("it says %q", h.why())
	}
	h.want(t, "without room on a", "b/web-1", "c/web-2")

	limited := everyNodeGoal()
	limited.Constraints.AllowedNodes = []string{"b", "c"}
	h = newLossHarness(t, limited, lossWorld())
	if err := h.pass(t, 2*time.Minute); err != nil {
		t.Fatal(err)
	}
	h.want(t, "on two nodes", "b/web-0", "c/web-1")
	// The goal leaves, and so does every copy.
	h.goal = h.goal.Leaving()
	if err := h.pass(t, 3*time.Minute); err != nil {
		t.Fatal(err)
	}
	h.want(t, "after it has left")
}

func TestEachReplicaHasItsOwnVolume(t *testing.T) {
	h := clusterGoal(t, func(goal Goal) *lossHarness { return newLossHarness(t, goal, lossWorld()) })
	if err := h.pass(t, 3*time.Minute); err != nil {
		t.Fatal(err)
	}
	// They go apart without being told to: losing one node must leave two copies.
	h.want(t, "at first", "a/web-0", "b/web-1", "c/web-2")
	if got := sortedNames(h.world().Volumes); !slices.Equal(got, []string{"data", "data-1", "data-2"}) {
		t.Fatalf("volumes %v", got)
	}
	h.check(t, "at first")

	// A lost node keeps its data, so nobody starts a second copy without it.
	h.lose(t, "b")
	if err := h.pass(t, 3*NodeFailureGrace); err == nil || !strings.Contains(h.why(), "its data is on that node") {
		t.Fatalf("it says %q", h.why())
	}
	h.want(t, "without b", "a/web-0", "b/web-1", "c/web-2")
	h.restore(t, "b")
	if err := h.pass(t, 3*time.Minute); err != nil {
		t.Fatal(err)
	}

	// An update goes through them one at a time, and each finds its data again.
	h.goal.Workload.Image = strings.Replace(h.goal.Workload.Image, "33", "44", 1)
	for range 40 {
		if err := h.pass(t, 20*time.Second); err == nil {
			break
		}
		serving, _, _ := Copies(h.goal, h.world())
		if serving < 2 {
			t.Fatalf("only %d copies serve during an update", serving)
		}
		h.check(t, "during the update")
	}
	for id, held := range h.world().Allocations {
		if held.Image != h.goal.Workload.Image {
			t.Errorf("%s was not updated", id)
		}
	}
	h.want(t, "after the update", "a/web-0", "b/web-1", "c/web-2")

	// Fewer of them leave the volume, and more of them find it again.
	h.goal.Workload.Replicas = 2
	if err := h.pass(t, 3*time.Minute); err != nil {
		t.Fatal(err)
	}
	h.want(t, "with two", "a/web-0", "b/web-1")
	generation := h.world().Volumes["data-2"].Generation
	h.goal.Workload.Replicas = 3
	if err := h.pass(t, 3*time.Minute); err != nil {
		t.Fatal(err)
	}
	h.want(t, "with three again", "a/web-0", "b/web-1", "c/web-2")
	if volume := h.world().Volumes["data-2"]; volume.Generation <= generation || volume.Owner != "web-2" {
		t.Fatalf("the volume from before was not used: %+v", volume)
	}
}

// A database with one copy gets two more. The one there is keeps running, with its data.
func TestAWorkloadKeepsItsVolumeWhenItGetsMoreReplicas(t *testing.T) {
	goal := recoveryGoal(1, 0)
	goal.Workload.Volumes, goal.Workload.Stateful = []VolumeRef{{Name: "data", MountPath: "/data"}}, true
	h := newLossHarness(t, goal, lossWorld())
	if err := h.pass(t, time.Minute); err != nil {
		t.Fatal(err)
	}
	h.want(t, "alone", "a/web-0")
	starts := h.fleet.starts
	h.goal.Workload.Replicas, h.goal.Workload.Volumes = 3, []VolumeRef{{Name: "data", MountPath: "/data", Each: true}}
	if err := h.pass(t, 3*time.Minute); err != nil {
		t.Fatal(err)
	}
	h.want(t, "with two more", "a/web-0", "b/web-1", "c/web-2")
	if h.fleet.starts != starts+2 {
		t.Fatalf("%d starts, so the first copy was started again", h.fleet.starts-starts)
	}
}

func TestReplicasStartInOrderTheFirstTime(t *testing.T) {
	h := clusterGoal(t, func(goal Goal) *lossHarness {
		goal.Workload.StartOrder = StartOrderByReplica
		h := newLossHarness(t, goal, lossWorld())
		h.fleet.broken["a"] = true
		return h
	})
	if err := h.pass(t, time.Minute); err == nil || !strings.Contains(h.why(), `replica 1 starts once "web-0" is ready`) {
		t.Fatalf("it says %q", h.why())
	}
	h.want(t, "while the first is not ready", "a/web-0")
	delete(h.fleet.broken, "a")
	if err := h.pass(t, 20*time.Minute); err != nil {
		t.Fatal(err)
	}
	h.want(t, "one after the other", "a/web-0", "b/web-1", "c/web-2")

	// Later nobody waits: the third is started again although the first is broken.
	h.fleet.broken["a"] = true
	h.observe(t, Evidence{Kind: EvidenceAllocationFailed, Target: "web-2", Observed: map[string]string{"node": "c"}})
	_ = h.pass(t, 2*time.Minute)
	if held := h.world().Allocations["web-2"]; held == nil || held.Phase != AllocationRunning {
		t.Fatalf("it waits for the first: %+v", held)
	}
}

// The kernel does not take the word of an agent for which copy belongs where.
func TestTheKernelKnowsWhichReplicaBelongsWhere(t *testing.T) {
	goal := everyNodeGoal()
	goal.Workload.Volumes = []VolumeRef{{Name: "data", MountPath: "/data", Each: true}}
	world := lossWorld()
	world.normalize()
	// b has the data of replica 0.
	world.Volumes["data"] = &Volume{Name: "data", Node: "b", Generation: 1}
	goal = goal.Sized(world)
	if places := placesByNode(goal, world); fmt.Sprint(places) != "map[a:1 b:0 c:2]" {
		t.Fatalf("places %v", places)
	}
	for _, each := range []struct {
		node    string
		replica int
		fits    bool
	}{{"a", 1, true}, {"b", 0, true}, {"c", 2, true}, {"a", 0, false}, {"b", 1, false}, {"a", 7, false}} {
		if err := checkPlace(goal, world, Action{Node: each.node, Replica: each.replica}); (err == nil) != each.fits {
			t.Errorf("replica %d on %s: %v", each.replica, each.node, err)
		}
	}

	world.Allocations["web-1"] = &Allocation{ID: "web-1", Workload: "web", Replica: 1, Node: "a", Phase: AllocationCreated}
	world.Volumes["data-1"] = &Volume{Name: "data-1", Node: "a"}
	attach := func(ref VolumeRef) error {
		return validateAttachVolume(goal, world, Action{Kind: ActionAttachVolume, Target: "web-1", Node: "a", Volume: &ref})
	}
	if err := attach(VolumeRef{Name: "data-1", As: "data", MountPath: "/data"}); err != nil {
		t.Errorf("its own volume: %v", err)
	}
	for _, wrong := range []VolumeRef{{Name: "data", MountPath: "/data"}, {Name: "data-1", MountPath: "/data"}, {Name: "data-01", As: "data"}, {Name: "data-2", As: "data"}} {
		if err := attach(wrong); err == nil {
			t.Errorf("replica 1 may have %+v", wrong)
		}
	}
}

func TestNamesOfVolumesAndReplicas(t *testing.T) {
	each, one := VolumeRef{Name: "data", Each: true}, VolumeRef{Name: "data"}
	for name, want := range map[string]int{"data": 0, "data-1": 1, "data-12": 12, "data-0": -1, "data-01": -1, "data-x": -1, "data-": -1, "data-1-2": -1, "other": -1} {
		if replica, own := each.replica(name); own != (want >= 0) || own && replica != want {
			t.Errorf("%s: %d, %t", name, replica, own)
		}
	}
	if _, own := one.replica("data-1"); own {
		t.Error("a volume that all have in common has a second name")
	}
	for name, want := range map[string]string{"db": "db/", "db-0.db": "db/db-0", "db-12.db": "db/db-12", "db-2-1.db-2": "db-2/db-2-1",
		"db-0.other": "", "db-01.db": "", "x.db": "", "a.db-0.db": "", "": "", "db.": ""} {
		workload, allocation, ok := SplitReplicaName(name)
		if got := workload + "/" + allocation; ok != (want != "") || ok && got != want {
			t.Errorf("%q: %q, %t", name, got, ok)
		}
	}
	for name, want := range map[string]string{"db-1.db.a4s.internal": "db-1.db", "DB-1.db.a4s.internal.": "db-1.db", "db.a4s.internal": "db", "x.y.a4s.internal": ""} {
		if got, ok := ParseServiceName(name); ok != (want != "") || ok && got != want {
			t.Errorf("%q: %q, %t", name, got, ok)
		}
	}
	job := VolumeRef{Name: "data-1", Shared: true, ReadOnly: true}
	if !sameVolume(each, VolumeRef{Name: "data-3"}) || !sameVolume(VolumeRef{Name: "data-3", Each: true}, each) || sameVolume(one, VolumeRef{Name: "data-3"}) || sameVolume(each, job) {
		t.Error("who has which volume")
	}
}

// A copy with data has a name of its own on every node, before it is ready.
func TestReplicasHaveNames(t *testing.T) {
	h := clusterGoal(t, func(goal Goal) *lossHarness { return newLossHarness(t, goal, lossWorld()) })
	for id, address := range map[string]string{"a": "100.64.0.1", "b": "100.64.0.2", "c": "100.64.0.3"} {
		node := h.executor.world.Nodes[id]
		node.Address, node.GatewayPort, node.Identity = address, 7476, "key-"+id
	}
	if err := h.pass(t, 3*time.Minute); err != nil {
		t.Fatal(err)
	}
	world := h.world().WithGoals([]Goal{h.goal})
	world.Allocations["web-1"].Ready = false
	zone := world.ServiceZone("a")
	if got := len(zone.Records["web.a4s.internal"]); got != 2 {
		t.Errorf("%d copies serve", got)
	}
	for name, node := range map[string]string{"web-0.web.a4s.internal": "a", "web-1.web.a4s.internal": "b", "web-2.web.a4s.internal": "c"} {
		found := zone.Records[name]
		if len(found) != 1 || found[0].Node != node || found[0].Local != (node == "a") {
			t.Errorf("%s leads to %+v", name, found)
		}
	}
	plain := world.WithGoals([]Goal{recoveryGoal(3, 0)}).ServiceZone("a")
	if len(plain.Records) != 1 {
		t.Errorf("copies that are all the same have names: %v", sortedNames(plain.Records))
	}
}

func TestReplicaSettingsThatContradict(t *testing.T) {
	data := func(each bool) []VolumeRef { return []VolumeRef{{Name: "data", MountPath: "/data", Each: each}} }
	every := &Placement{EveryNode: true}
	for name, each := range map[string]struct {
		change func(*WorkloadSpec)
		says   string
	}{
		"each alone":          {func(w *WorkloadSpec) { w.Volumes = data(true) }, ""},
		"every node":          {func(w *WorkloadSpec) { w.Placement = every }, ""},
		"every node, volumes": {func(w *WorkloadSpec) { w.Placement, w.Volumes = every, data(true) }, ""},
		"in order":            {func(w *WorkloadSpec) { w.Replicas, w.Volumes, w.StartOrder = 3, data(true), "by_replica" }, ""},
		"one for three":       {func(w *WorkloadSpec) { w.Replicas, w.Volumes = 3, data(false) }, "set each"},
		"one for every node":  {func(w *WorkloadSpec) { w.Placement, w.Volumes = every, data(false) }, "set each"},
		"two on every node":   {func(w *WorkloadSpec) { w.Placement, w.Replicas = every, 2 }, "set replicas to 1"},
		"both limits":         {func(w *WorkloadSpec) { w.Placement = &Placement{EveryNode: true, MaxPerDomain: 1} }, "max_per_domain"},
		"replaced elsewhere":  {func(w *WorkloadSpec) { w.Placement, w.NodeLoss = every, NodeLossReplace }, "node_loss"},
		"beside itself":       {func(w *WorkloadSpec) { w.Placement, w.Replace = every, ReplaceStartFirst }, "replace"},
		"an odd order":        {func(w *WorkloadSpec) { w.Volumes, w.StartOrder = data(true), "random" }, "start_order"},
		"order without data":  {func(w *WorkloadSpec) { w.Replicas, w.StartOrder = 3, "by_replica" }, "start_order"},
		"as":                  {func(w *WorkloadSpec) { w.Volumes = data(true); w.Volumes[0].As = "x" }, "control plane"},
		"a long name": {func(w *WorkloadSpec) {
			w.Replicas, w.Volumes = 2, data(true)
			w.Volumes[0].Name = strings.Repeat("d", 60)
		}, "too long"},
	} {
		scenario := Scenario{Goal: recoveryGoal(1, 0), World: lossWorld()}
		scenario.Goal.Workload.Placement = nil
		each.change(&scenario.Goal.Workload)
		err := scenario.NormalizeAndValidate()
		if each.says == "" && err != nil || each.says != "" && (err == nil || !strings.Contains(err.Error(), each.says)) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// Whatever happens to the nodes, no two copies are ever on one of them, no copy ever gets the data
// of another, and once the nodes are back the goal is met.
func TestReplicasThroughRandomTrouble(t *testing.T) {
	seeds := uint64(30)
	if testing.Short() {
		seeds = 12
	}
	for seed := range seeds {
		random := rand.New(rand.NewPCG(seed, 7))
		goal := everyNodeGoal()
		if seed%2 == 0 {
			goal.Workload.Volumes, goal.Workload.Stateful = []VolumeRef{{Name: "data", MountPath: "/data", Each: true}}, true
		}
		if seed%4 == 0 {
			goal.Workload.Placement, goal.Workload.Replicas = nil, 3
		}
		h := newLossHarness(t, goal, spreadWorld(map[string]string{"a": "", "b": "", "c": "", "d": ""}))
		h.approve(t, "destroy-stateful")
		nodes := []string{"a", "b", "c", "d"}
		for step := range 25 {
			node, when := nodes[random.IntN(4)], fmt.Sprintf("seed %d, step %d", seed, step)
			switch what := random.IntN(7); {
			case what == 0 && !h.fleet.down[node]:
				h.lose(t, node)
			case what <= 2 && h.fleet.down[node]:
				h.restore(t, node)
			case what == 3:
				h.executor.world.Nodes[node].cordon("maintenance", false)
			case what == 4:
				h.executor.world.Nodes[node].uncordon(false)
			case what == 5:
				h.goal.Workload.Image = strings.Replace(spreadImage, "33", fmt.Sprint(40+random.IntN(9)), 1)
			case what == 6 && goal.Workload.Placement == nil:
				h.goal.Workload.Replicas = 1 + random.IntN(4)
			}
			_ = h.pass(t, time.Duration(1+random.IntN(8))*time.Minute)
			h.check(t, when)
		}
		for _, node := range nodes {
			if h.fleet.down[node] {
				h.restore(t, node)
			}
			h.executor.world.Nodes[node].uncordon(false)
		}
		if err := h.pass(t, 40*time.Minute); err != nil {
			world := h.world()
			t.Errorf("seed %d: with all nodes back: %s", seed, h.why())
			for _, id := range sortedNames(world.Allocations) {
				held := world.Allocations[id]
				t.Logf("  %s on %s, %s, ready %t, current %t", id, held.Node, held.Phase, held.ReadyAt(h.clock), current(h.goal, world, held))
			}
			for _, name := range sortedNames(world.Volumes) {
				t.Logf("  %s on %s of %q", name, world.Volumes[name].Node, world.Volumes[name].Owner)
			}
			for _, id := range sortedNames(world.Nodes) {
				t.Logf("  node %s: healthy %t, cordoned %t %q, abandoned %v", id, world.Nodes[id].Healthy, world.Nodes[id].Cordoned, world.Nodes[id].CordonReason, AbandonedOn(world, id))
			}
		}
		h.check(t, fmt.Sprintf("seed %d, in the end", seed))
	}
}

// ---- what a review found

// cluster of three with data, which may be replaced.
func threeWithData(t *testing.T, change func(*Goal)) *lossHarness {
	t.Helper()
	h := clusterGoal(t, func(goal Goal) *lossHarness {
		if change != nil {
			change(&goal)
		}
		return newLossHarness(t, goal, lossWorld())
	})
	if err := h.pass(t, 3*time.Minute); err != nil {
		t.Fatal(err)
	}
	return h
}

func (h *lossHarness) end(t *testing.T, id string) {
	t.Helper()
	h.observe(t, Evidence{Kind: EvidenceAllocationFailed, Target: id, Observed: map[string]string{"node": h.world().Allocations[id].Node}})
}

// One copy waits for its node. The others are repaired all the same.
func TestACopyWithoutItsNodeDoesNotHoldUpTheOthers(t *testing.T) {
	h := threeWithData(t, nil)
	h.executor.world.Nodes["b"].cordon("maintenance", false)
	h.end(t, "web-1")
	_ = h.pass(t, 5*time.Minute)
	h.end(t, "web-2")
	h.end(t, "web-0")
	if err := h.pass(t, 10*time.Minute); err == nil || !strings.Contains(h.why(), `the data of "web-1" is on node "b"`) {
		t.Fatalf("it says %q", h.why())
	}
	h.want(t, "without the second", "a/web-0", "c/web-2")
	h.executor.world.Nodes["b"].uncordon(false)
	if err := h.pass(t, 10*time.Minute); err != nil {
		t.Fatal(err)
	}
	h.want(t, "with it again", "a/web-0", "b/web-1", "c/web-2")
	h.check(t, "in the end")
}

// A node that cannot pull the image does not keep it from the others.
func TestANodeThatRefusesDoesNotHoldUpTheOthers(t *testing.T) {
	h := newLossHarness(t, everyNodeGoal(), lossWorld())
	for _, node := range h.executor.world.Nodes {
		node.Images = nil
	}
	refuses := &noImagesOn{fleet: h.fleet, node: "a"}
	h.engine.Executor = refuses
	if err := h.pass(t, 30*time.Minute); err == nil {
		t.Fatal("a node without a copy counts as met")
	}
	h.want(t, "with one that refuses", "b/web-1", "c/web-2")
	refuses.node = ""
	if err := h.pass(t, time.Hour); err != nil {
		t.Fatal(err)
	}
	h.want(t, "once it does not", "a/web-0", "b/web-1", "c/web-2")
}

type noImagesOn struct {
	*fleet
	node string
}

func (r *noImagesOn) Execute(action Action) (Evidence, error) {
	if action.Kind == ActionPullImage && action.Node == r.node {
		return Evidence{}, fmt.Errorf("the registry does not answer")
	}
	return r.fleet.Execute(action)
}

// A copy on a node that is out of service is not one of those that are asked for: it neither makes up
// for one that is missing, nor lets one more go during an update.
func TestACopyOutOfServiceDoesNotCount(t *testing.T) {
	h := newLossHarness(t, everyNodeGoal(), lossWorld())
	if err := h.pass(t, 2*time.Minute); err != nil {
		t.Fatal(err)
	}
	h.executor.world.Nodes["b"].cordon("maintenance", false)
	added := *h.world().Nodes["a"]
	added.ID, added.Used = "d", Resources{}
	h.executor.world.Nodes["d"] = &added
	if err := h.pass(t, 2*time.Minute); err != nil {
		t.Fatal(err)
	}
	h.want(t, "with a new node", "a/web-0", "b/web-1", "c/web-2", "d/web-3")
	h.end(t, "web-0")
	_ = h.pass(t, 20*time.Minute)
	h.want(t, "after one has ended", "a/web-0", "b/web-1", "c/web-2", "d/web-3")

	// A version that never serves. One copy is lost to it, as without the maintenance.
	old := h.goal.Workload.Image
	h.goal.Workload.Image = strings.Replace(old, "33", "44", 1)
	h.fleet.after[ActionStartAllocation] = func() {
		for _, held := range h.world().Allocations {
			if held.Image != old {
				h.fleet.broken[held.Node] = true
			}
		}
	}
	_ = h.pass(t, 30*time.Minute)
	if len(h.fleet.broken) != 1 {
		t.Fatalf("copies were replaced by a version that does not serve on %v", h.fleet.broken)
	}
}

// A copy with data cannot leave its node, so a cordon takes neither its requests nor its name away.
func TestACordonDoesNotIsolateACopyWithData(t *testing.T) {
	h := threeWithData(t, nil)
	h.executor.world.Nodes["b"].cordon("maintenance", false)
	_ = h.pass(t, 30*time.Minute)
	h.want(t, "while cordoned", "a/web-0", "b/web-1", "c/web-2")
	world := h.world().WithGoals([]Goal{h.goal})
	zone := world.ServiceZone("b")
	if len(zone.Records["web-1.web.a4s.internal"]) != 1 || !slices.ContainsFunc(zone.Records["web.a4s.internal"], func(e ResolvedEndpoint) bool { return e.Allocation == "web-1" }) {
		t.Fatalf("the copy has no name any more: %+v", zone.Records)
	}
}

// A copy with data on a node that the goal has left is only removed with an approval, also if the node
// was away for a while.
func TestDataIsNotEndedByAnAbsence(t *testing.T) {
	goal := everyNodeGoal()
	goal.Workload.Volumes, goal.Workload.Stateful = []VolumeRef{{Name: "data", MountPath: "/data", Each: true}}, true
	h := newLossHarness(t, goal, lossWorld())
	if err := h.pass(t, 3*time.Minute); err != nil {
		t.Fatal(err)
	}
	h.lose(t, "b")
	h.goal.Constraints.AllowedNodes = []string{"a", "c"}
	_ = h.pass(t, 3*NodeFailureGrace)
	h.restore(t, "b")
	_ = h.pass(t, 30*time.Minute)
	h.want(t, "without an approval", "a/web-0", "b/web-1", "c/web-2")
	h.approve(t, "destroy-stateful")
	if err := h.pass(t, 30*time.Minute); err != nil {
		t.Fatal(err)
	}
	h.want(t, "with one", "a/web-0", "c/web-2")

	// A node that was taken out of the inventory by mistake comes back, and its copy goes on.
	h = newLossHarness(t, goal, lossWorld())
	if err := h.pass(t, 3*time.Minute); err != nil {
		t.Fatal(err)
	}
	starts := h.fleet.starts
	h.lose(t, "b")
	h.executor.world.Nodes["b"].Absent = true
	if err := h.pass(t, 3*NodeFailureGrace); err != nil {
		t.Fatal(err)
	}
	if len(h.world().Abandoned) != 1 {
		t.Fatal("it was not given up on")
	}
	h.executor.world.Nodes["b"].Absent = false
	h.restore(t, "b")
	if err := h.pass(t, 5*time.Minute); err != nil {
		t.Fatal(err)
	}
	h.want(t, "back again", "a/web-0", "b/web-1", "c/web-2")
	if h.fleet.starts != starts || len(h.world().Abandoned) != 0 {
		t.Fatalf("%d starts, abandoned %v", h.fleet.starts-starts, h.world().Abandoned)
	}
}

// Three interchangeable copies, two of them on one node, become one on every node.
func TestSeveralCopiesBecomeOneOnEveryNode(t *testing.T) {
	goal := recoveryGoal(3, 0)
	world := lossWorld()
	world.Nodes["b"].Cordoned, world.Nodes["c"].Cordoned = true, true
	h := newLossHarness(t, goal, world)
	if err := h.pass(t, 2*time.Minute); err != nil {
		t.Fatal(err)
	}
	h.want(t, "all on one", "a/web-0", "a/web-1", "a/web-2")
	h.executor.world.Nodes["b"].uncordon(false)
	h.executor.world.Nodes["c"].uncordon(false)
	h.goal.Workload.Replicas, h.goal.Workload.Placement = 1, &Placement{EveryNode: true}
	if err := h.pass(t, 20*time.Minute); err != nil {
		t.Fatalf("%v: %s", err, h.why())
	}
	h.check(t, "on every node")
	if len(h.fleet.copies()) != 3 {
		t.Fatalf("copies %v", h.fleet.copies())
	}
}

// A number behind a name leads to a volume that somebody else has left behind.
func TestAReplicaDoesNotTakeTheDataOfAnotherWorkload(t *testing.T) {
	goal := recoveryGoal(2, 0)
	goal.Workload.Volumes, goal.Workload.Stateful = []VolumeRef{{Name: "data", MountPath: "/data", Each: true}}, true
	world := lossWorld()
	world.Volumes = map[string]*Volume{"data-1": {Name: "data-1", Node: "c", Generation: 4, Held: []string{"other"}}}
	h := newLossHarness(t, goal, world)
	if err := h.pass(t, 5*time.Minute); err == nil || !strings.Contains(h.why(), `has the data of workload "other"`) {
		t.Fatalf("it says %q", h.why())
	}
	h.want(t, "with foreign data", "a/web-0")

	// The same workload under another name brings all of its volumes along.
	h = threeWithData(t, nil)
	h.goal = h.goal.Leaving()
	if err := h.pass(t, 10*time.Minute); err != nil {
		t.Fatal(err)
	}
	renamed := recoveryGoal(3, 0)
	renamed.Workload.Name, renamed.ID = "site", "site"
	renamed.Workload.Volumes, renamed.Workload.Stateful = goal.Workload.Volumes, true
	h.goal = renamed
	if err := h.pass(t, 10*time.Minute); err != nil {
		t.Fatalf("%v: %s", err, h.why())
	}
	h.want(t, "under another name", "a/site-0", "b/site-1", "c/site-2")
	if got := h.world().Volumes["data-2"].Held; !slices.Equal(got, []string{"web", "site"}) {
		t.Fatalf("held by %v", got)
	}
}

// Going down to two is possible although the third is on a machine that is gone for good.
func TestFewerReplicasWithoutTheNodeOfTheLast(t *testing.T) {
	h := threeWithData(t, nil)
	h.lose(t, "c")
	h.executor.world.Nodes["c"].Absent = true
	h.goal.Workload.Replicas = 2
	if err := h.pass(t, 3*NodeFailureGrace); err != nil {
		t.Fatalf("%v: %s", err, h.why())
	}
	if copies := sortedNames(h.world().Allocations); !slices.Equal(copies, []string{"web-0", "web-1"}) {
		t.Fatalf("copies %v", copies)
	}

	// Without an approval the same happens, except that the third is not ended if it comes back.
	goal := recoveryGoal(3, 0)
	goal.Workload.Volumes, goal.Workload.Stateful = []VolumeRef{{Name: "data", MountPath: "/data", Each: true}}, true
	h = newLossHarness(t, goal, lossWorld())
	if err := h.pass(t, 3*time.Minute); err != nil {
		t.Fatal(err)
	}
	h.lose(t, "c")
	h.executor.world.Nodes["c"].Absent = true
	h.goal.Workload.Replicas = 2
	if err := h.pass(t, 3*NodeFailureGrace); err != nil {
		t.Fatal(err)
	}
	h.executor.world.Nodes["c"].Absent = false
	h.restore(t, "c")
	_ = h.pass(t, 30*time.Minute)
	h.want(t, "the third is back", "a/web-0", "b/web-1", "c/web-2")
	h.approve(t, "destroy-stateful")
	_ = h.pass(t, 30*time.Minute)
	h.want(t, "and may go", "a/web-0", "b/web-1")
}

func TestTheKernelHoldsReplicasToTheirRules(t *testing.T) {
	goal := recoveryGoal(3, 0)
	goal.Workload.StartOrder = StartOrderByReplica
	goal.Workload.Volumes, goal.Workload.Stateful = []VolumeRef{{Name: "data", MountPath: "/data", Each: true}}, true
	world := lossWorld()
	world.normalize()
	atOnce := goal
	atOnce.Workload.StartOrder = ""
	plan, err := PlacementAgent{}.Propose(atOnce, world)
	if err != nil {
		t.Fatal(err)
	}
	created := 0
	for _, action := range plan.Actions {
		if action.Kind != ActionCreateAllocation {
			continue
		}
		for replica := range 3 {
			action.Replica, action.Target = replica, AllocationID("web", replica)
			if err := validateCreateAllocation(atOnce, world, action); err != nil {
				t.Errorf("replica %d: %v", replica, err)
			}
			if err := validateCreateAllocation(goal, world, action); (err == nil) != (replica == 0) {
				t.Errorf("replica %d in order: %v", replica, err)
			}
			created++
		}
	}
	if created != 3 {
		t.Fatalf("%d copies were looked at", created)
	}
	volume := func(name, node string) error {
		return validateCreateVolume(goal, world, Action{Kind: ActionCreateVolume, Target: name, Node: node, Volume: &VolumeRef{Name: name}})
	}
	world.Allocations["web-1"] = &Allocation{ID: "web-1", Workload: "web", Replica: 1, Node: "b", Phase: AllocationCreated}
	if err := volume("data-1", "b"); err != nil {
		t.Errorf("its own volume: %v", err)
	}
	for name, node := range map[string]string{"data-7": "a", "data-1": "a", "data": "a"} {
		if err := volume(name, node); err == nil {
			t.Errorf("volume %s may be made on node %s", name, node)
		}
	}

	every := everyNodeGoal().Sized(world)
	world.Abandoned = map[string]*Allocation{"b/web-5": {ID: "web-5", Workload: "web", Replica: 5, Node: "b"}}
	if mayReturn(every, world, world.Abandoned["b/web-5"]) {
		t.Error("a node gets a second copy back")
	}
}

func TestNamesThatWouldMeanTwoThings(t *testing.T) {
	scenario := Scenario{Goal: recoveryGoal(2, 0), World: lossWorld()}
	scenario.Goal.Workload.Volumes = []VolumeRef{{Name: "data", MountPath: "/a", Each: true}, {Name: "data-1", MountPath: "/b", Each: true}}
	if err := scenario.NormalizeAndValidate(); err == nil || !strings.Contains(err.Error(), "a name in common") {
		t.Errorf("volumes: %v", err)
	}
	service := ServiceAlias{Name: "db.shop.svc.cluster.local", Replicas: "db"}
	for name, own := range map[string]bool{"db-1.db.shop.svc.cluster.local": true, "shop-db-0.db.shop.svc.cluster.local": true,
		"db.shop.svc.cluster.local": false, "db-x.db.shop.svc.cluster.local": false, "other-1.db.shop.svc.cluster.local": false} {
		if service.names("shop-db", name) != own {
			t.Errorf("%s: %t", name, !own)
		}
	}
	a, b := recoveryGoal(2, 0), recoveryGoal(1, 0)
	a.Workload.Services = []ServiceAlias{service}
	b.ID, b.Workload.Name, b.Workload.Services = "b", "b", []ServiceAlias{{Name: "db-1.db.shop.svc.cluster.local"}}
	if CheckOwnership(a, []Goal{b}) == nil || CheckOwnership(b, []Goal{a}) == nil {
		t.Error("two goals have one name")
	}
}

// Two workloads have a name together, and what leads there follows them without a restart.
func TestWorkloadsShareAName(t *testing.T) {
	const all, first = "db-r.shop.svc.cluster.local", "db-rw.shop.svc.cluster.local"
	world := lossWorld()
	world.normalize()
	world.ObservedAt = time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC)
	var goals []Goal
	for i, name := range []string{"db-1", "db-2"} {
		goal := recoveryGoal(1, 0)
		goal.ID, goal.Workload.Name, goal.Workload.Names = name, name, []string{all}
		if i == 0 {
			goal.Workload.Names = append(goal.Workload.Names, first)
		}
		goals = append(goals, goal)
		world.Allocations[name+"-0"] = &Allocation{ID: name + "-0", Workload: name, Node: "a", Phase: AllocationRunning, Ready: true, Port: 8080,
			ReadyExpiresAt: world.ObservedAt.Add(time.Hour), Address: fmt.Sprintf("10.42.0.%d", i+5)}
	}
	leads := func(name string) (to []string) {
		for _, endpoint := range newZones(world, goals).of("a").Records[name] {
			to = append(to, endpoint.Allocation)
		}
		return to
	}
	if !slices.Equal(leads(all), []string{"db-1-0", "db-2-0"}) || !slices.Equal(leads(first), []string{"db-1-0"}) {
		t.Fatalf("%v and %v", leads(all), leads(first))
	}
	before := goals[1].Workload.Digest()
	goals[0].Workload.Names, goals[1].Workload.Names = goals[1].Workload.Names, goals[0].Workload.Names
	if !slices.Equal(leads(first), []string{"db-2-0"}) || goals[1].Workload.Digest() != before {
		t.Fatalf("after the second took over: %v", leads(first))
	}
	if err := CheckOwnership(goals[0], goals[1:]); err != nil {
		t.Fatal(err)
	}
	goals[1].Workload.Services = []ServiceAlias{{Name: all}}
	if CheckOwnership(goals[0], goals[1:]) == nil {
		t.Error("a shared name belongs to one of them as well")
	}
	for _, wrong := range [][]string{{"example.com"}, {all, all}, {""}} {
		if validateNames(WorkloadSpec{Name: "x", Names: wrong}) == nil {
			t.Errorf("%q", wrong)
		}
	}
}
