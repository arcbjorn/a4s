package control

import (
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

// fleet is a data plane that knows which node runs which copy. The in-memory
// executor alone cannot tell two copies of one allocation apart, and telling
// them apart is the whole subject here.
type fleet struct {
	*MemoryExecutor
	// down nodes cannot be reached. What they run keeps running.
	down map[string]bool
	// broken nodes accept work that then never serves.
	broken map[string]bool
	// rejects are actions every node refuses.
	rejects map[ActionKind]bool
	// after runs once an action of a kind has been carried out.
	after map[ActionKind]func()
	// running holds the copies that exist, by CopyKey.
	running map[string]bool
	starts  int
}

func (f *fleet) Reachable(action Action) error {
	if !action.Kind.ControlPlaneLocal() && f.down[action.Node] {
		return fmt.Errorf("node %q is not connected", action.Node)
	}
	return nil
}

func (f *fleet) Execute(action Action) (Evidence, error) {
	if f.rejects[action.Kind] {
		return Evidence{}, fmt.Errorf("node rejected action %q", action.ID)
	}
	key := CopyKey(action.Node, action.Target)
	switch action.Kind {
	case ActionStartAllocation:
		f.running[key] = true
		f.starts++
	case ActionDeleteAllocation:
		if f.running[key] {
			return Evidence{}, fmt.Errorf("container %q is still running", action.Target)
		}
	case ActionStopAllocation, ActionRemoveAbandoned:
		delete(f.running, key)
	}
	evidence, err := f.MemoryExecutor.Execute(action)
	if then := f.after[action.Kind]; then != nil && err == nil {
		then()
	}
	return evidence, err
}

func (f *fleet) ObserveReadiness(target ProbeTarget) (bool, map[string]string, error) {
	if f.down[target.Node] {
		return false, nil, fmt.Errorf("node %q is not connected", target.Node)
	}
	switch target.Kind {
	case ProbeRoute:
		return f.MemoryExecutor.ObserveReadiness(target)
	case ProbeJob:
		finished, observed, err := f.MemoryExecutor.ObserveReadiness(target)
		if finished {
			delete(f.running, CopyKey(target.Node, target.Allocation))
		}
		return finished, observed, err
	}
	return f.running[CopyKey(target.Node, target.Allocation)] && !f.broken[target.Node],
		map[string]string{"node": target.Node}, nil
}

// copies lists what is running, as node/allocation.
func (f *fleet) copies() []string { return slices.Sorted(maps.Keys(f.running)) }

type lossHarness struct {
	*harness
	fleet *fleet
	base  World
}

func newLossHarness(t *testing.T, goal Goal, world World) *lossHarness {
	t.Helper()
	start := time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC)
	world.ObservedAt = start
	world.normalize()
	h := &lossHarness{harness: &harness{clock: start, goal: goal}, base: cloneWorld(world)}
	h.executor = NewMemoryExecutor(world)
	h.fleet = &fleet{MemoryExecutor: h.executor, down: map[string]bool{}, broken: map[string]bool{},
		rejects: map[ActionKind]bool{}, after: map[ActionKind]func(){}, running: map[string]bool{}}
	for _, allocation := range world.Allocations {
		h.fleet.running[CopyKey(allocation.Node, allocation.ID)] = true
	}
	prober := NewMeasuredProber(h.fleet, map[string]ProbeTarget{})
	prober.Now = func() time.Time { return h.clock }
	h.engine = NewEngineWith(h.fleet, h.executor, RemediationAgent{}, RolloutAgent{},
		PlacementAgent{}, NetworkAgent{}, CleanupAgent{}).WithProbers(prober)
	h.engine.now = func() time.Time { return h.clock }
	h.engine.Retries = &Retries{}
	return h
}

// observe records something nobody proposed, the way the server does.
func (h *lossHarness) observe(t *testing.T, evidence Evidence) {
	t.Helper()
	evidence.ObservedAt = h.clock
	if held := h.world().Allocations[evidence.Target]; held != nil && evidence.Kind == EvidenceAllocationFailed {
		delete(h.fleet.running, CopyKey(held.Node, held.ID))
	}
	if err := h.executor.Project(evidence); err != nil {
		t.Fatal(err)
	}
	h.engine.Events = append(h.engine.Events, Event{
		Type: EventObservationRecorded, Target: evidence.Target, Kind: evidence.Kind, Evidence: &evidence,
	})
}

func (h *lossHarness) lose(t *testing.T, node string) {
	t.Helper()
	h.fleet.down[node] = true
	h.observe(t, Evidence{Kind: EvidenceNodeUnreachable, Target: node})
}

func (h *lossHarness) restore(t *testing.T, node string) {
	t.Helper()
	delete(h.fleet.down, node)
	h.observe(t, Evidence{Kind: EvidenceNodeReachable, Target: node})
}

// pass drives the goal over a stretch of time, as the server's ticker would,
// and returns how the last run ended.
func (h *lossHarness) pass(t *testing.T, d time.Duration) error {
	t.Helper()
	var err error
	for end := h.clock.Add(d); h.clock.Before(end); {
		h.advance(20 * time.Second)
		err = h.run(t)
	}
	return err
}

func (h *lossHarness) want(t *testing.T, when string, copies ...string) {
	t.Helper()
	if got := h.fleet.copies(); !slices.Equal(got, copies) {
		t.Fatalf("%s: running %v, want %v", when, got, copies)
	}
}

// lossWorld has three equal nodes, so placement takes them in order.
func lossWorld() World { return spreadWorld(map[string]string{"a": "", "b": "", "c": ""}) }

func TestLostNodeIsReplacedAndCleanedUpWhenItReturns(t *testing.T) {
	h := newLossHarness(t, recoveryGoal(2, 1), lossWorld())
	if err := h.pass(t, time.Minute); err != nil {
		t.Fatal(err)
	}
	h.want(t, "at first", "a/web-0", "b/web-1")

	h.lose(t, "a")
	if err := h.pass(t, NodeFailureGrace-time.Minute); err == nil {
		t.Fatal("a goal with a replica nobody can reach was reported met")
	}
	h.want(t, "within the grace", "a/web-0", "b/web-1")
	if h.world().Nodes["a"].Cordoned || len(h.world().Abandoned) != 0 {
		t.Fatal("a node was given up on within the grace")
	}

	if err := h.pass(t, 2*time.Minute); err != nil {
		t.Fatalf("the goal did not recover without the node: %v", err)
	}
	// The original is still running, because nobody could stop it.
	h.want(t, "after the grace", "a/web-0", "b/web-1", "c/web-0")
	world := h.world()
	if left := world.Abandoned["a/web-0"]; left == nil || left.Ready {
		t.Fatalf("the original was not remembered: %+v", world.Abandoned)
	}
	if world.Nodes["a"].Used != h.goal.Workload.Resources {
		t.Fatalf("the lost node's capacity was released while its copy may run: %+v", world.Nodes["a"].Used)
	}
	if len(world.Disruptions) != 0 {
		t.Fatalf("replacing lost work spent the disruption budget: %+v", world.Disruptions)
	}

	h.restore(t, "a")
	if err := h.pass(t, time.Minute); err != nil {
		t.Fatal(err)
	}
	h.want(t, "once the node is back", "b/web-1", "c/web-0")
	world = h.world()
	if node := world.Nodes["a"]; !node.Schedulable() || node.Used != (Resources{}) || node.CordonAutomatic {
		t.Fatalf("the node did not return to service clean: %+v", node)
	}
	if len(world.Abandoned) != 0 {
		t.Fatalf("copies left behind: %+v", world.Abandoned)
	}

	// History alone has to lead to the same place.
	replayed, err := NewDurableProjector(h.base, evidenceSource(h.engine.Events))
	if err != nil {
		t.Fatal(err)
	}
	got := replayed.World()
	if !reflect.DeepEqual(got.Allocations, world.Allocations) || len(got.Abandoned) != 0 ||
		!reflect.DeepEqual(got.Nodes, world.Nodes) {
		t.Fatalf("replay reached another world:\n%+v\n%+v", got, world)
	}
}

type evidenceSource []Event

func (s evidenceSource) ReplayEvidence() ([]Evidence, error) {
	var found []Evidence
	for _, event := range s {
		if event.Evidence != nil {
			found = append(found, *event.Evidence)
		}
	}
	return found, nil
}

// A replica nothing replaced is taken back as it is, not started again.
func TestUnreplacedReplicaIsReclaimed(t *testing.T) {
	h := newLossHarness(t, recoveryGoal(2, 1), lossWorld())
	if err := h.pass(t, time.Minute); err != nil {
		t.Fatal(err)
	}
	h.engine.Kernel.Policy.MaxAllocations = 2 // the original still counts
	h.lose(t, "a")
	if err := h.pass(t, 2*NodeFailureGrace); err == nil {
		t.Fatal("the ceiling did not hold the replacement back")
	}
	h.want(t, "while away", "a/web-0", "b/web-1")
	if h.world().Abandoned["a/web-0"] == nil {
		t.Fatal("the replica was not given up on")
	}
	starts := h.fleet.starts

	h.restore(t, "a")
	if err := h.pass(t, time.Minute); err != nil {
		t.Fatal(err)
	}
	h.want(t, "once back", "a/web-0", "b/web-1")
	if world := h.world(); h.fleet.starts != starts || len(world.Abandoned) != 0 ||
		world.Allocations["web-0"].Node != "a" || !world.Nodes["a"].Schedulable() {
		t.Fatalf("the returned replica was not simply counted again: %+v", world.Nodes["a"])
	}
}

// Every reason not to replace, asked of the kernel, which no agent can talk
// round.
func TestKernelRefusesToAbandon(t *testing.T) {
	lost := func() (Goal, World) {
		world := lossWorld()
		world.ObservedAt = time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC)
		goal := recoveryGoal(1, 0)
		world.Allocations["web-0"] = &Allocation{ID: "web-0", Workload: "web", Node: "a",
			Image: spreadImage, Phase: AllocationRunning, Resources: goal.Workload.Resources}
		node := world.Nodes["a"]
		node.Healthy, node.Cordoned, node.CordonAutomatic = false, true, true
		node.UnhealthySince = world.ObservedAt.Add(-NodeFailureGrace)
		return goal, world
	}
	for _, test := range []struct {
		name   string
		change func(*Goal, *World)
		denied string
	}{
		{"lost", func(*Goal, *World) {}, ""},
		{"lost while stopped", func(_ *Goal, w *World) { w.Allocations["web-0"].Phase = AllocationStopped }, ""},
		{"no longer wanted and no room", func(g *Goal, w *World) {
			w.Allocations["web-0"].Replica = 4
			w.Nodes["b"].Cordoned, w.Nodes["c"].Cordoned = true, true
		}, ""},
		{"answering", func(_ *Goal, w *World) { w.Nodes["a"].Healthy = true }, "is answering"},
		{"within the grace", func(_ *Goal, w *World) {
			w.Nodes["a"].UnhealthySince = w.ObservedAt.Add(time.Second - NodeFailureGrace)
		}, "less than 5m0s"},
		{"not cordoned", func(_ *Goal, w *World) { w.Nodes["a"].Cordoned = false }, "cordoned first"},
		{"still measured ready", func(_ *Goal, w *World) {
			w.Allocations["web-0"].Ready = true
			w.Allocations["web-0"].ReadyExpiresAt = w.ObservedAt.Add(time.Second)
		}, "has not expired"},
		{"stateful", func(_ *Goal, w *World) { w.Allocations["web-0"].Stateful = true }, "second writer"},
		{"holds a volume", func(_ *Goal, w *World) {
			w.Allocations["web-0"].Volumes = map[string]uint64{"data": 1}
		}, "second writer"},
		{"goal declares a volume", func(g *Goal, _ *World) {
			g.Workload.Volumes = []VolumeRef{{Name: "data", MountPath: "/data"}}
		}, "second writer"},
		{"goal declares an engine", func(g *Goal, _ *World) { g.Workload.Engine = "postgres" }, "second writer"},
		{"opted out", func(g *Goal, _ *World) { g.Workload.NodeLoss = NodeLossWait }, "node_loss"},
		{"no room", func(_ *Goal, w *World) {
			w.Nodes["b"].Cordoned, w.Nodes["c"].Cordoned = true, true
		}, "nowhere to go"},
		{"everything is out of contact", func(_ *Goal, w *World) {
			w.Nodes["b"].Healthy, w.Nodes["c"].Healthy = false, false
		}, "no node is answering"},
		{"most of a larger cluster is", func(_ *Goal, w *World) {
			w.Nodes["b"].Healthy = false
			w.Nodes["d"] = &Node{ID: "d"}
			w.Nodes["e"] = &Node{ID: "e", Healthy: true, Capacity: w.Nodes["c"].Capacity}
		}, "own network"},
	} {
		goal, world := lost()
		test.change(&goal, &world)
		err := validateAction(goal, world, Action{
			ID: "abandon", Kind: ActionAbandonAllocation, Target: "web-0", Workload: "web", Node: "a",
		})
		if test.denied == "" && err != nil {
			t.Errorf("%s: refused: %v", test.name, err)
		}
		if test.denied != "" && (err == nil || !strings.Contains(err.Error(), test.denied)) {
			t.Errorf("%s: want a denial about %q, got %v", test.name, test.denied, err)
		}
	}

	goal, world := lost()
	goal.Workload.Name = "billing"
	if err := validateAction(goal, world, Action{
		ID: "abandon", Kind: ActionAbandonAllocation, Target: "web-0", Node: "a",
	}); err == nil {
		t.Error("one goal gave up on another's replica")
	}
}

func TestMassOutage(t *testing.T) {
	for _, test := range []struct {
		down, up, absent int
		want             bool
	}{
		{1, 1, 0, false}, // half of two, and one of them has to be able to fail
		{2, 1, 0, false}, // two may always be lost
		{3, 2, 0, true},  // 60%
		{3, 3, 0, false}, // 50%
		{6, 5, 0, false}, // 54.5%
		{11, 9, 0, true}, // exactly 55%
		{1, 0, 0, true},
		{1, 4, 9, false}, // retired nodes are expected to be silent
	} {
		world := World{Nodes: map[string]*Node{}}
		add := func(count int, node Node) {
			for range count {
				node := node
				node.ID = fmt.Sprint(len(world.Nodes))
				world.Nodes[node.ID] = &node
			}
		}
		add(test.down, Node{})
		add(test.up, Node{Healthy: true})
		add(test.absent, Node{Absent: true})
		if down, total, got := massOutage(world); got != test.want {
			t.Errorf("%d down, %d up, %d absent: %d of %d, too many = %v", test.down, test.up, test.absent, down, total, got)
		}
	}
}

func TestWorkThatMustNotRunTwiceWaits(t *testing.T) {
	goal := recoveryGoal(1, 0)
	goal.Workload.NodeLoss = NodeLossWait
	h := newLossHarness(t, goal, lossWorld())
	if err := h.pass(t, time.Minute); err != nil {
		t.Fatal(err)
	}
	h.lose(t, "a")
	if err := h.pass(t, 4*NodeFailureGrace); err == nil {
		t.Fatal("the goal was reported met without its replica")
	}
	h.want(t, "while away", "a/web-0")
	diagnosis := LogDiagnoser{}.Diagnose(goal.ID, h.engine.Events, h.world())
	if text := diagnosis.String(); !strings.Contains(text, "node_loss") {
		t.Fatalf("the diagnosis does not say what it is waiting for:\n%s", text)
	}

	h.restore(t, "a")
	if err := h.pass(t, time.Minute); err != nil {
		t.Fatal(err)
	}
	h.want(t, "once back", "a/web-0")
	if !h.world().Nodes["a"].Schedulable() {
		t.Fatal("the node was not returned to service")
	}
}

// A measurement of the copy on the old node must not vouch for its replacement.
func TestOldCopyCannotVouchForItsReplacement(t *testing.T) {
	h := newLossHarness(t, recoveryGoal(1, 0), lossWorld())
	if err := h.pass(t, time.Minute); err != nil {
		t.Fatal(err)
	}
	h.lose(t, "a")
	// The node answers again, and its copy serves, just as it is given up on.
	// The replacement does not come up.
	h.fleet.after[ActionAbandonAllocation] = func() { delete(h.fleet.down, "a") }
	h.fleet.broken["b"], h.fleet.broken["c"] = true, true
	for range 20 {
		h.advance(20 * time.Second)
		err := h.run(t)
		if err == nil {
			// Readiness measured before the loss stands until it expires.
			if h.world().Allocations["web-0"].Node == "a" {
				continue
			}
			t.Fatal("the goal was reported met by a copy that no longer counts")
		}
		if strings.Contains(err.Error(), "measured on node") {
			t.Fatalf("the old node was asked about the replacement: %v", err)
		}
	}
	if replacement := h.world().Allocations["web-0"]; replacement.Node == "a" || replacement.Ready {
		t.Fatalf("the replacement was called ready: %+v", replacement)
	}

	world := h.world()
	check := Check{Kind: CheckAllocationReady, Target: "web-0", Want: "true"}
	evidence := Evidence{Kind: EvidenceAllocationReady, Target: "web-0", Observed: map[string]string{"node": "a"}}
	if err := admitProbe(world, check, evidence); err == nil {
		t.Fatal("a measurement from the old node was admitted")
	}
	evidence.Observed["node"] = world.Allocations["web-0"].Node
	if err := admitProbe(world, check, evidence); err != nil {
		t.Fatal(err)
	}
}

// The copy on a returned node may be the only one that works, so it is kept
// until its replacement is measured serving.
func TestAbandonedCopyOutlivesAFailingReplacement(t *testing.T) {
	h := newLossHarness(t, recoveryGoal(1, 0), lossWorld())
	if err := h.pass(t, time.Minute); err != nil {
		t.Fatal(err)
	}
	h.lose(t, "a")
	h.fleet.broken["b"], h.fleet.broken["c"] = true, true
	_ = h.pass(t, 2*NodeFailureGrace)
	h.restore(t, "a")
	_ = h.pass(t, time.Minute)
	if !h.fleet.running["a/web-0"] {
		t.Fatalf("the only working copy was destroyed; running %v", h.fleet.copies())
	}
	if err := validateAction(h.goal, h.world(), Action{
		ID: "remove", Kind: ActionRemoveAbandoned, Target: "web-0", Workload: "web", Node: "a",
	}); err == nil || !strings.Contains(err.Error(), "not serving yet") {
		t.Fatalf("the kernel would have allowed it: %v", err)
	}
	clear(h.fleet.broken)
	if err := h.pass(t, time.Minute); err != nil {
		t.Fatal(err)
	}
	if got := h.fleet.copies(); len(got) != 1 || got[0] == "a/web-0" {
		t.Fatalf("running %v after the replacement came up", got)
	}
}

// A node that comes back unable to do anything holds up its own cleanup only.
func TestFailedCleanupDoesNotHoldUpRepair(t *testing.T) {
	h := newLossHarness(t, recoveryGoal(2, 1), lossWorld())
	if err := h.pass(t, time.Minute); err != nil {
		t.Fatal(err)
	}
	h.lose(t, "a")
	if err := h.pass(t, NodeFailureGrace+time.Minute); err != nil {
		t.Fatal(err)
	}
	h.fleet.rejects[ActionRemoveAbandoned] = true
	h.restore(t, "a")
	if err := h.run(t); err == nil || !strings.Contains(err.Error(), "remove-abandoned-web-0") {
		t.Fatalf("a failed cleanup was not reported: %v", err)
	}
	h.advance(time.Second)
	if err := h.run(t); err != nil {
		t.Fatalf("a met goal was reported unmet between attempts: %v", err)
	}
	if got := (LogDiagnoser{}).Diagnose(h.goal.ID, h.engine.Events, h.world()).String(); !strings.Contains(got, "a daemon from before event log schema 3") {
		t.Fatalf("the diagnosis does not mention the copy:\n%s", got)
	}
	if h.world().Nodes["a"].Schedulable() {
		t.Fatal("the node returned to service with an abandoned copy on it")
	}

	h.goal.Workload.Replicas, h.goal.Workload.Placement = 3, nil
	_ = h.pass(t, time.Minute)
	if world := h.world(); world.Allocations["web-2"] == nil || !world.Allocations["web-2"].Ready {
		t.Fatal("the cleanup held up a replica that had nothing to do with it")
	}
	// The state of the replacement is not the state of what it replaced.
	if state := Explain(h.engine.Events, "web-0").Status; state != StateServing {
		t.Fatalf("web-0 reads as %s because its old copy could not be removed", state)
	}

	clear(h.fleet.rejects)
	if err := h.pass(t, 5*time.Minute); err != nil {
		t.Fatal(err)
	}
	if !h.world().Nodes["a"].Schedulable() || h.fleet.running["a/web-0"] {
		t.Fatal("the cleanup did not finish once the node could do it")
	}
}

func TestKernelGuardsAbandoned(t *testing.T) {
	goal := recoveryGoal(1, 0)
	base := func() World {
		world := lossWorld()
		world.Abandoned = map[string]*Allocation{"a/web-0": {ID: "web-0", Workload: "web", Node: "a",
			Image: spreadImage, Phase: AllocationRunning, Resources: goal.Workload.Resources}}
		return world
	}
	action := func(kind ActionKind, node string) Action {
		return Action{ID: "x", Kind: kind, Target: "web-0", Workload: "web", Node: node,
			Image: spreadImage, Resources: goal.Workload.Resources, Port: goal.Workload.Port}
	}
	replaced := base()
	replaced.Allocations["web-0"] = &Allocation{ID: "web-0", Workload: "web", Node: "b",
		Phase: AllocationRunning, Ready: true}
	away := base()
	away.Nodes["a"].Healthy = false
	foreign := base()
	foreign.Abandoned["a/web-0"].Workload = "billing"
	extra := base()
	extra.Abandoned["a/web-0"].Replica = 3

	for _, test := range []struct {
		name   string
		world  World
		action Action
		denied string
	}{
		{"reclaim", base(), action(ActionReclaimAllocation, "a"), ""},
		{"reclaim what was replaced", replaced, action(ActionReclaimAllocation, "a"), "already replaced"},
		{"reclaim from a node that is away", away, action(ActionReclaimAllocation, "a"), "not answering"},
		{"reclaim nothing", base(), action(ActionReclaimAllocation, "b"), "no abandoned copy"},
		{"reclaim an extra replica", extra, action(ActionReclaimAllocation, "a"), "outside goal"},
		{"reclaim another workload's", foreign, action(ActionReclaimAllocation, "a"), "belongs to workload"},
		{"remove", replaced, action(ActionRemoveAbandoned, "a"), ""},
		{"remove an extra replica", extra, action(ActionRemoveAbandoned, "a"), ""},
		{"remove the only copy", base(), action(ActionRemoveAbandoned, "a"), "not serving yet"},
		{"remove the replacement", replaced, action(ActionRemoveAbandoned, "b"), "no abandoned copy"},
		{"remove another workload's", foreign, action(ActionRemoveAbandoned, "a"), "belongs to workload"},
		{"create beside one", base(), action(ActionCreateAllocation, "a"), "abandoned copy"},
		{"create elsewhere", base(), action(ActionCreateAllocation, "b"), ""},
	} {
		err := validateAction(goal, test.world, test.action)
		if test.denied == "" && err != nil {
			t.Errorf("%s: refused: %v", test.name, err)
		}
		if test.denied != "" && (err == nil || !strings.Contains(err.Error(), test.denied)) {
			t.Errorf("%s: want a denial about %q, got %v", test.name, test.denied, err)
		}
	}

	if got := Commitment(replaced).Allocations; got != 2 {
		t.Errorf("a copy that may be spending was left out of the cluster total: %d", got)
	}
	if got := base().ProtectedImages(); !slices.Equal(got, []string{spreadImage}) {
		t.Errorf("the image an abandoned copy runs is not protected: %v", got)
	}
	// Evidence from the replacement's node must not be taken for the old copy's.
	if err := AdmitActionEvidence(action(ActionRemoveAbandoned, "a"), Evidence{
		Kind: EvidenceAbandonedRemoved, Target: "web-0", Observed: map[string]string{"node": "b"},
	}); err == nil {
		t.Error("another node's answer was accepted for the old copy")
	}
}

func TestCordonDrainsAHealthyNode(t *testing.T) {
	h := newLossHarness(t, recoveryGoal(1, 0), lossWorld())
	if err := h.pass(t, time.Minute); err != nil {
		t.Fatal(err)
	}
	h.want(t, "at first", "a/web-0")
	cordon := Evidence{Kind: EvidenceNodeCordoned, Target: "a", Source: "operator:ops",
		Observed: map[string]string{"node": "a", "reason": "replacing a disk"}}
	h.observe(t, cordon)

	plan := DryRun(h.engine.Kernel, h.world(), h.goal, h.engine.Agents...)
	if plan.Achieved || len(plan.Steps) == 0 || plan.Steps[0].Kind != ActionStopAllocation {
		t.Fatalf("the plan does not show the drain: %+v", plan)
	}

	if err := h.pass(t, 5*time.Minute); err != nil {
		t.Fatal(err)
	}
	if got := h.fleet.copies(); len(got) != 1 || got[0] == "a/web-0" {
		t.Fatalf("the node was not drained: %v", got)
	}
	if evacuation := PlanEvacuation(h.world(), "a"); !evacuation.Empty() {
		t.Fatalf("the node still holds %+v", evacuation)
	}
	if !h.world().Nodes["a"].Cordoned {
		t.Fatal("an operator's cordon was lifted by an agent")
	}
	if plan := DryRun(h.engine.Kernel, h.world(), h.goal, h.engine.Agents...); !plan.Achieved || len(plan.Steps) != 0 {
		t.Fatalf("a drained cluster still has a plan: %+v", plan)
	}
}

// Draining the one node a workload fits on would be an outage, so it stays, and
// the operator is told why although the goal is met.
func TestDrainWaitsForRoom(t *testing.T) {
	h := newLossHarness(t, recoveryGoal(1, 0), spreadWorld(map[string]string{"a": ""}))
	if err := h.pass(t, time.Minute); err != nil {
		t.Fatal(err)
	}
	h.observe(t, Evidence{Kind: EvidenceNodeCordoned, Target: "a", Source: "operator:ops"})
	if err := h.pass(t, 5*time.Minute); err != nil {
		t.Fatalf("a goal that is still met was reported otherwise: %v", err)
	}
	h.want(t, "with nowhere to go", "a/web-0")
	diagnosis := LogDiagnoser{}.Diagnose(h.goal.ID, h.engine.Events, h.world())
	if text := diagnosis.String(); !strings.Contains(text, "stays on cordoned node") || !diagnosis.Converged {
		t.Fatalf("nothing says why the drain is not finishing:\n%s", text)
	}
}

// One dead node must not keep an operator from draining another.
func TestDrainPassesOverADeadNode(t *testing.T) {
	goal := recoveryGoal(2, 1)
	goal.Workload.NodeLoss = NodeLossWait
	h := newLossHarness(t, goal, spreadWorld(map[string]string{"a": "", "b": "", "c": "", "d": ""}))
	if err := h.pass(t, time.Minute); err != nil {
		t.Fatal(err)
	}
	h.lose(t, "a")
	h.observe(t, Evidence{Kind: EvidenceNodeCordoned, Target: "a", Source: "operator:ops"})
	target, err := evacuableAllocation(goal, h.world())
	if target != "" || err != nil {
		t.Fatalf("tried to drain a node that does not answer: %q, %v", target, err)
	}
	h.observe(t, Evidence{Kind: EvidenceNodeCordoned, Target: "b", Source: "operator:ops"})
	if target, err = evacuableAllocation(goal, h.world()); target != "web-1" || err != nil {
		t.Fatalf("the node that does answer was passed over: %q, %v", target, err)
	}
}

func TestRouteFollowsItsWorkload(t *testing.T) {
	goal := recoveryGoal(1, 0)
	goal.Route = &RouteSpec{Host: "app.example.com", Port: 8080, Exposure: "public"}
	world := lossWorld()
	approve := func(at time.Time) Evidence {
		return Evidence{Kind: EvidenceApprovalGranted, Target: "route", ExpiresAt: at.Add(time.Hour),
			Observed: map[string]string{"goal": goal.ID, "scope": "public-route", "issued_by": "ops"}}
	}
	h := newLossHarness(t, goal, world)
	h.observe(t, approve(h.clock))
	if err := h.pass(t, time.Minute); err != nil {
		t.Fatal(err)
	}
	if route := h.world().Routes["app.example.com"]; route.Node != "a" {
		t.Fatalf("the route does not say where it is served: %+v", route)
	}

	h.advance(2 * time.Hour) // the approval has lapsed
	h.lose(t, "a")
	if err := h.pass(t, 2*NodeFailureGrace); err == nil {
		t.Fatal("a route on a dead node satisfied the goal")
	}
	if route := h.world().Routes["app.example.com"]; route.Node != "a" {
		t.Fatalf("a public route was opened on another node without approval: %+v", route)
	}
	h.observe(t, approve(h.clock))
	if err := h.pass(t, time.Minute); err != nil {
		t.Fatal(err)
	}
	if route, replica := h.world().Routes["app.example.com"], h.world().Allocations["web-0"]; route.Node == "a" ||
		route.Node != replica.Node {
		t.Fatalf("the route is on %q and its workload on %q", route.Node, replica.Node)
	}

}

func TestNodeLossIsValidated(t *testing.T) {
	for _, test := range []struct {
		value    string
		stateful bool
		ok       bool
	}{
		{"", false, true}, {NodeLossReplace, false, true}, {NodeLossWait, false, true},
		{"", true, true}, {NodeLossWait, true, true}, {NodeLossReplace, true, false},
		{"ignore", false, false},
	} {
		if err := validateNodeLoss(WorkloadSpec{NodeLoss: test.value, Stateful: test.stateful}); (err == nil) != test.ok {
			t.Errorf("node_loss %q, stateful %v: %v", test.value, test.stateful, err)
		}
	}
	scenario := Scenario{Goal: recoveryGoal(1, 0), World: lossWorld()}
	if err := scenario.NormalizeAndValidate(); err != nil {
		t.Fatal(err)
	}
	scenario.Goal.Workload.NodeLoss = "ignore"
	if err := scenario.NormalizeAndValidate(); err == nil {
		t.Fatal("a goal with an unknown node_loss was accepted")
	}
}

// A node that history mentions and the inventory does not has been retired. What
// it held is replaced like any lost node's work.
func TestRetiredNodesWorkIsReplaced(t *testing.T) {
	h := newLossHarness(t, recoveryGoal(1, 0), lossWorld())
	if err := h.pass(t, time.Minute); err != nil {
		t.Fatal(err)
	}
	without := lossWorld()
	delete(without.Nodes, "a")
	projector, err := NewDurableProjector(without, evidenceSource(h.engine.Events))
	if err != nil {
		t.Fatal(err)
	}
	world := projector.World()
	if node := world.Nodes["a"]; node == nil || !node.Absent {
		t.Fatalf("the retired node is not marked absent: %+v", node)
	}
	next := newLossHarness(t, h.goal, world)
	next.clock = h.clock
	next.fleet.down["a"] = true
	if err := next.pass(t, 2*time.Minute); err != nil {
		t.Fatal(err)
	}
	if replica := next.world().Allocations["web-0"]; replica.Node == "a" {
		t.Fatal("the replica is still assigned to a node nobody has any more")
	}
}

// Only the cleanup agent may destroy a copy, and it may do nothing else.
func TestCleanupIsItsOwnGrant(t *testing.T) {
	grants := DefaultPolicy().Grants
	for agent, kinds := range grants {
		if kinds[ActionRemoveAbandoned] != (agent == "cleanup-agent") {
			t.Errorf("%s: remove_abandoned granted = %v", agent, kinds[ActionRemoveAbandoned])
		}
	}
	if len(grants["cleanup-agent"]) != 1 {
		t.Errorf("the cleanup agent holds %v", grants["cleanup-agent"])
	}
	for _, agent := range []Agent{RemediationAgent{}, CleanupAgent{}, NetworkAgent{}} {
		descriptor := agent.Descriptor()
		if !descriptor.Upkeep {
			t.Errorf("%s is not asked once the goal is met", descriptor.ID)
		}
		for _, kind := range descriptor.Capabilities {
			if !grants[descriptor.ID][kind] {
				t.Errorf("%s claims %s without a grant", descriptor.ID, kind)
			}
		}
	}
	for _, agent := range []Agent{RolloutAgent{}, PlacementAgent{}} {
		if descriptor := agent.Descriptor(); descriptor.Upkeep {
			t.Errorf("%s would act on goals that are met", descriptor.ID)
		}
	}
}

// The rungs that act on a node leave alone the ones they cannot act on, rather
// than proposing what the kernel or the node will refuse every round.
func TestRepairSkipsWhatItCannotReach(t *testing.T) {
	goal := recoveryGoal(1, 0)
	base := func() World {
		world := lossWorld()
		world.Allocations["web-0"] = &Allocation{ID: "web-0", Workload: "web", Node: "a", Image: spreadImage,
			Phase: AllocationRunning, Ready: true, Resources: goal.Workload.Resources}
		world.Nodes["a"].Cordoned, world.Nodes["a"].CordonAutomatic = true, true
		return world
	}

	// A returned node goes back into service with what it holds. It is not
	// being emptied, whichever goal is looked at first.
	if target, err := evacuableAllocation(goal, base()); target != "" || err != nil {
		t.Errorf("a returned node is being drained: %q, %v", target, err)
	}
	world := base()
	if node := recoveredNode(world); node != "a" {
		t.Errorf("a returned node was not found: %q", node)
	}
	world.Abandoned = map[string]*Allocation{"a/api-0": {ID: "api-0", Workload: "api", Node: "a"}}
	if node := recoveredNode(world); node != "" {
		t.Errorf("node %q would return to service with an abandoned copy on it", node)
	}

	stopped := base()
	stopped.Allocations["web-0"].Phase = AllocationStopped
	if target := retirableAllocation(stopped, "web"); target != "web-0" {
		t.Errorf("a stopped allocation was not retired: %q", target)
	}
	stopped.Nodes["a"].Healthy = false
	if target := retirableAllocation(stopped, "web"); target != "" {
		t.Errorf("deleting %q was proposed to a node that is not answering", target)
	}
}

// Authorization works on a copy of the world. Abandoned are part of it.
func TestSimulationLeavesAbandonedAlone(t *testing.T) {
	world := lossWorld()
	world.Abandoned = map[string]*Allocation{"a/web-0": {ID: "web-0", Workload: "web", Node: "a"}}
	clone := cloneWorld(world)
	if err := reclaimAllocation(&clone, "a", "web-0"); err != nil {
		t.Fatal(err)
	}
	clone.Allocations["web-0"].Phase = AllocationStopped
	if left := world.Abandoned["a/web-0"]; left == nil || left.Phase != "" {
		t.Fatalf("simulating a reclaim changed the world it was simulated from: %+v", left)
	}
}

// One node that cannot clean up must not keep the others from doing so, and its
// failed attempts must not fill the event log.
func TestOneBrokenNodeDoesNotStopTheOthersCleanup(t *testing.T) {
	h := newLossHarness(t, recoveryGoal(2, 1),
		spreadWorld(map[string]string{"a": "", "b": "", "c": "", "d": "", "e": ""}))
	if err := h.pass(t, time.Minute); err != nil {
		t.Fatal(err)
	}
	h.want(t, "at first", "a/web-0", "b/web-1")
	h.lose(t, "a")
	h.lose(t, "b")
	if err := h.pass(t, NodeFailureGrace+2*time.Minute); err != nil {
		t.Fatal(err)
	}
	h.engine.Executor = refusingNode{h.fleet, "a"}
	h.restore(t, "a")
	h.restore(t, "b")
	before := len(h.engine.Events)
	_ = h.pass(t, 30*time.Minute)
	if h.fleet.running["b/web-1"] || !h.world().Nodes["b"].Schedulable() {
		t.Fatalf("b was held up by a: running %v", h.fleet.copies())
	}
	attempts := 0
	for _, event := range h.engine.Events[before:] {
		if event.Type == EventActionDispatched && event.ActionID == "remove-abandoned-web-0" {
			attempts++
		}
	}
	if attempts < 3 || attempts > 10 {
		t.Fatalf("%d attempts in half an hour", attempts)
	}
}

// refusingNode is a fleet with one node that will not remove anything, as a
// daemon that does not know the action would not.
type refusingNode struct {
	*fleet
	node string
}

func (r refusingNode) Execute(action Action) (Evidence, error) {
	if action.Node == r.node && action.Kind == ActionRemoveAbandoned {
		return Evidence{}, fmt.Errorf("node %q does not know %s", r.node, action.Kind)
	}
	return r.fleet.Execute(action)
}

// An agent may cordon a node that is already cordoned, because a retry must not
// be refused. That must not turn an operator's cordon into one it can lift.
func TestOperatorCordonCannotBeTakenOver(t *testing.T) {
	world := lossWorld()
	world.normalize()
	executor := NewMemoryExecutor(world)
	if err := executor.Project(Evidence{Kind: EvidenceNodeCordoned, Target: "a",
		Observed: map[string]string{"node": "a", "reason": "replacing a disk"}}); err != nil {
		t.Fatal(err)
	}
	goal, agent := recoveryGoal(1, 0), RemediationAgent{}.Descriptor()
	propose := func(kinds ...ActionKind) error {
		world := executor.World()
		proposal := Proposal{ID: "p", AgentID: agent.ID, GoalID: goal.ID, BasedOnRevision: world.Revision}
		for _, kind := range kinds {
			proposal.Actions = append(proposal.Actions, Action{ID: string(kind), Kind: kind, Target: "a"})
		}
		if err := (Kernel{Policy: DefaultPolicy()}).Authorize(agent, goal, world, proposal); err != nil {
			return err
		}
		for _, action := range proposal.Actions {
			evidence, err := executor.Execute(action)
			if err != nil {
				return err
			}
			if err := executor.Project(evidence); err != nil {
				return err
			}
		}
		return nil
	}
	if err := propose(ActionCordonNode, ActionUncordonNode); err == nil {
		t.Error("cordoning and uncordoning in one proposal lifted an operator's cordon")
	}
	if err := propose(ActionCordonNode); err != nil {
		t.Fatalf("a repeated cordon was refused: %v", err)
	}
	if err := propose(ActionUncordonNode); err == nil {
		t.Error("an operator's cordon was lifted after being placed again")
	}
	if node := executor.World().Nodes["a"]; !node.Cordoned || node.CordonAutomatic || node.CordonReason != "replacing a disk" {
		t.Errorf("the operator's cordon was changed: %+v", node)
	}
	// The kernel decides on the world it saw. An operator may act after that.
	if err := executor.Project(Evidence{Kind: EvidenceNodeUncordoned, Target: "a",
		Observed: map[string]string{"node": "a", "automatic": "true"}}); err != nil {
		t.Fatal(err)
	}
	if !executor.World().Nodes["a"].Cordoned {
		t.Error("an uncordon authorized earlier lifted an operator's cordon")
	}
}

// Taking a node out of the inventory says it is gone for good. Its copies must
// not count against the cluster for ever after.
func TestRetiredNodeStopsCounting(t *testing.T) {
	h := newLossHarness(t, recoveryGoal(2, 1), lossWorld())
	if err := h.pass(t, time.Minute); err != nil {
		t.Fatal(err)
	}
	h.lose(t, "a")
	if err := h.pass(t, NodeFailureGrace+time.Minute); err != nil {
		t.Fatal(err)
	}
	if world := h.world(); Commitment(world).Allocations != 3 || AbandonedCopies(world) != 1 {
		t.Fatalf("a lost node's copy is not counted: %+v", Commitment(world))
	}
	base := cloneWorld(h.base)
	delete(base.Nodes, "a")
	projector, err := NewDurableProjector(base, evidenceSource(h.engine.Events))
	if err != nil {
		t.Fatal(err)
	}
	world := projector.World()
	if len(world.Abandoned) != 1 {
		t.Fatalf("the copy was forgotten: %+v", world.Abandoned)
	}
	if Commitment(world).Allocations != 2 || AbandonedCopies(world) != 0 {
		t.Fatalf("a retired node's copy still counts: %+v", Commitment(world))
	}
}

// Two replicas given up on at once need two places to go.
func TestAbandoningNeedsRoomForEveryReplacement(t *testing.T) {
	goal, world := recoveryGoal(2, 0), lossWorld()
	world.ObservedAt = time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC)
	for replica := range 2 {
		id := AllocationID("web", replica)
		world.Allocations[id] = &Allocation{ID: id, Replica: replica, Workload: "web", Node: "a",
			Image: spreadImage, Phase: AllocationRunning, Resources: goal.Workload.Resources}
	}
	lost := world.Nodes["a"]
	lost.Healthy, lost.Cordoned, lost.CordonAutomatic = false, true, true
	lost.UnhealthySince = world.ObservedAt.Add(-NodeFailureGrace)
	world.Nodes["c"].Cordoned = true
	world.Nodes["b"].Capacity = goal.Workload.Resources
	world.normalize()
	agent := RemediationAgent{}.Descriptor()
	abandon := func(replicas ...int) error {
		proposal := Proposal{ID: "p", AgentID: agent.ID, GoalID: goal.ID, BasedOnRevision: world.Revision}
		for _, replica := range replicas {
			id := AllocationID("web", replica)
			proposal.Actions = append(proposal.Actions, Action{ID: "abandon-" + id,
				Kind: ActionAbandonAllocation, Target: id, Workload: "web", Node: "a"})
		}
		return Kernel{Policy: DefaultPolicy()}.Authorize(agent, goal, world, proposal)
	}
	if err := abandon(0); err != nil {
		t.Fatalf("one replica with one place to go was refused: %v", err)
	}
	if err := abandon(0, 1); err == nil {
		t.Fatal("two replicas were given up on with room for one")
	}
	world.Nodes["b"].Capacity = goal.Workload.Resources.Add(goal.Workload.Resources)
	if err := abandon(0, 1); err != nil {
		t.Fatalf("two replicas with room for both were refused: %v", err)
	}
}

// An update started while a node is away has to finish, and so does one that is
// already under way when the node is lost.
func TestUpdateWhileANodeIsAway(t *testing.T) {
	next := strings.Replace(spreadImage, "33", "44", 1)
	for _, during := range []time.Duration{0, time.Minute, NodeFailureGrace + time.Minute} {
		h := newLossHarness(t, recoveryGoal(3, 1),
			spreadWorld(map[string]string{"a": "", "b": "", "c": "", "d": ""}))
		if err := h.pass(t, time.Minute); err != nil {
			t.Fatal(err)
		}
		h.lose(t, "a")
		_ = h.pass(t, during)
		h.goal.Workload.Image = next
		if err := h.pass(t, 20*time.Minute); err != nil {
			t.Fatalf("lost for %s: the update did not finish: %v", during, err)
		}
		h.restore(t, "a")
		if err := h.pass(t, 5*time.Minute); err != nil {
			t.Fatal(err)
		}
		if got := h.fleet.copies(); len(got) != 3 || len(h.world().Abandoned) != 0 {
			t.Fatalf("lost for %s: running %v after the node returned", during, got)
		}
		for id, allocation := range h.world().Allocations {
			if allocation.Image != next {
				t.Errorf("lost for %s: %s was not updated", during, id)
			}
		}
	}
}

// A completion that cannot be written must not take effect. The world would
// otherwise hold something a restart does not know about.
func TestUnrecordedEvidenceDoesNotTakeEffect(t *testing.T) {
	h := newLossHarness(t, recoveryGoal(1, 0), lossWorld())
	projector, err := NewDurableProjector(h.base, nil)
	if err != nil {
		t.Fatal(err)
	}
	h.engine.WithWorld(projector).WithEventSink(&fullDisk{refuse: EventActionCompleted})
	if err := h.run(t); err == nil || !strings.Contains(err.Error(), "disk full") {
		t.Fatalf("got %v", err)
	}
	if world := projector.World(); world.Revision != h.base.Revision {
		t.Fatalf("the world moved to revision %d without a record of it", world.Revision)
	}
}

type fullDisk struct {
	next   uint64
	refuse EventType
}

func (f *fullDisk) NextSequence() uint64 { return f.next + 1 }
func (f *fullDisk) Append(event Event) error {
	if event.Type == f.refuse {
		return fmt.Errorf("disk full")
	}
	f.next = event.Sequence
	return nil
}
