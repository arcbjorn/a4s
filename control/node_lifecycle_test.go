package control

import (
	"strings"
	"testing"
	"time"
)

func lifecycleWorld() World {
	world := spreadWorld(map[string]string{"node-a": "rack-1", "node-b": "rack-2"})
	world.Allocations["web-0"] = &Allocation{
		ID: "web-0", Workload: "web", Node: "node-a", Image: spreadImage,
		Phase: AllocationRunning, Ready: true,
		Resources: Resources{CPUMillis: 100, MemoryMB: 128},
	}
	world.Allocations["db-0"] = &Allocation{
		ID: "db-0", Workload: "db", Node: "node-a", Image: spreadImage,
		Phase: AllocationRunning, Ready: true, Stateful: true,
		Resources: Resources{CPUMillis: 100, MemoryMB: 128},
	}
	return world
}

// Health and cordon mean different things. A node that healed mid-evacuation
// must stay out of service until something decides otherwise.
func TestCordonIsIndependentOfHealth(t *testing.T) {
	node := &Node{ID: "node-a", Healthy: true}
	if !node.Schedulable() {
		t.Fatal("a healthy uncordoned node is not schedulable")
	}
	node.Cordoned = true
	if node.Schedulable() {
		t.Fatal("a cordoned node is still schedulable")
	}
	node.Healthy = false
	node.Cordoned = false
	if node.Schedulable() {
		t.Fatal("an unhealthy node is schedulable")
	}
}

// The kernel refuses to place on a cordoned node, whoever proposed it. A cordon
// only the proposing agent respected would be advisory.
func TestKernelRefusesPlacementOnACordonedNode(t *testing.T) {
	world := lifecycleWorld()
	world.Nodes["node-a"].Cordoned = true
	world.Nodes["node-a"].CordonReason = "disk failing"
	goal := spreadGoal(2, 0)

	err := validateAction(goal, world, Action{
		ID: "create", Kind: ActionCreateAllocation, Target: "web-1",
		Workload: "web", Node: "node-a", Image: spreadImage, Replica: 1,
		Resources: goal.Workload.Resources,
	})
	if err == nil || !strings.Contains(err.Error(), "cordoned") {
		t.Fatalf("expected a cordon denial, got %v", err)
	}
	if !strings.Contains(err.Error(), "disk failing") {
		t.Fatalf("the denial did not carry the reason: %v", err)
	}
}

// New durable state must not land on a node being emptied, or the drain never
// finishes.
func TestKernelRefusesNewVolumeOnACordonedNode(t *testing.T) {
	world := lifecycleWorld()
	world.Nodes["node-b"].Cordoned = true
	goal := spreadGoal(1, 0)
	goal.Workload.Volumes = []VolumeRef{{Name: "data", MountPath: "/data"}}

	err := validateAction(goal, world, Action{
		ID: "create-volume", Kind: ActionCreateVolume, Target: "data",
		Workload: "web", Node: "node-b", Volume: &VolumeRef{Name: "data", MountPath: "/data"},
	})
	if err == nil || !strings.Contains(err.Error(), "cordoned") {
		t.Fatalf("expected a cordon denial for new storage, got %v", err)
	}
}

// The placement agent must not select a cordoned node, or every round would
// propose work the kernel refuses.
func TestPlacementAgentSkipsCordonedNodes(t *testing.T) {
	world := spreadWorld(map[string]string{"node-a": "rack-1", "node-b": "rack-2"})
	world.Nodes["node-a"].Cordoned = true

	proposal, err := (PlacementAgent{}).Propose(spreadGoal(1, 0), world)
	if err != nil {
		t.Fatal(err)
	}
	for _, action := range proposal.Actions {
		if action.Node == "node-a" {
			t.Fatalf("action %q was placed on a cordoned node", action.ID)
		}
	}
}

// Cordoning is idempotent, because a retry after an ambiguous failure must not
// be refused.
func TestCordonIsIdempotent(t *testing.T) {
	world := lifecycleWorld()
	action := Action{ID: "cordon", Kind: ActionCordonNode, Target: "node-a", Reason: "maintenance"}
	if err := validateAction(spreadGoal(1, 0), world, action); err != nil {
		t.Fatalf("first cordon refused: %v", err)
	}
	world.Nodes["node-a"].Cordoned = true
	if err := validateAction(spreadGoal(1, 0), world, action); err != nil {
		t.Fatalf("repeating a cordon was refused: %v", err)
	}
	if err := validateAction(spreadGoal(1, 0), world, Action{
		ID: "cordon", Kind: ActionCordonNode, Target: "ghost",
	}); err == nil {
		t.Fatal("cordoning an unknown node was accepted")
	}
}

// An agent may lift the control plane's own cordon once the node is back and
// clean, and never one an operator placed.
func TestAgentsLiftOnlyTheirOwnCordon(t *testing.T) {
	for _, test := range []struct {
		name   string
		change func(*World, *Node)
		denied string
	}{
		{"back and clean", func(*World, *Node) {}, ""},
		{"already in service", func(_ *World, n *Node) { n.Cordoned, n.CordonAutomatic = false, false }, ""},
		{"an operator's", func(_ *World, n *Node) { n.CordonAutomatic = false }, "only an operator"},
		{"still away", func(_ *World, n *Node) { n.Healthy = false }, "not answering"},
		{"not cleaned up", func(w *World, _ *Node) {
			w.Abandoned = map[string]*Allocation{
				CopyKey("node-a", "web-0"): {ID: "web-0", Workload: "web", Node: "node-a"},
			}
		}, "abandoned copies of web-0"},
	} {
		world := lifecycleWorld()
		node := world.Nodes["node-a"]
		node.Healthy, node.Cordoned, node.CordonAutomatic = true, true, true
		test.change(&world, node)
		err := validateAction(spreadGoal(1, 0), world, Action{
			ID: "uncordon", Kind: ActionUncordonNode, Target: "node-a",
		})
		if test.denied == "" && err != nil {
			t.Errorf("%s: refused: %v", test.name, err)
		}
		if test.denied != "" && (err == nil || !strings.Contains(err.Error(), test.denied)) {
			t.Errorf("%s: want a denial about %q, got %v", test.name, test.denied, err)
		}
	}
}

// Cordon must settle in the control plane. Taking an unresponsive node out of
// service cannot require that node's cooperation.
func TestCordonIsControlPlaneLocal(t *testing.T) {
	if !ActionCordonNode.ControlPlaneLocal() || !ActionUncordonNode.ControlPlaneLocal() {
		t.Fatal("cordon actions are not control-plane local")
	}
	for _, kind := range []ActionKind{
		ActionCreateAllocation, ActionStartAllocation, ActionStopAllocation, ActionPullImage,
	} {
		if kind.ControlPlaneLocal() {
			t.Fatalf("%s was treated as control-plane local", kind)
		}
	}

	evidence, err := LocalEvidence(Action{
		Kind: ActionCordonNode, Target: "node-a", Reason: "disk failing",
	})
	if err != nil {
		t.Fatal(err)
	}
	if evidence.Kind != EvidenceNodeCordoned || evidence.Target != "node-a" {
		t.Fatalf("unexpected evidence %+v", evidence)
	}
	if evidence.Observed["reason"] != "disk failing" {
		t.Fatal("the reason did not reach the evidence")
	}
	if _, err := LocalEvidence(Action{Kind: ActionCordonNode}); err == nil {
		t.Fatal("cordon evidence without a node was accepted")
	}
}

// The cordon must survive a rebuild, because it is what holds a drain in place
// across a control-plane restart.
func TestCordonProjectsAndPersists(t *testing.T) {
	world := lifecycleWorld()
	next, err := Project(world, Evidence{
		Kind: EvidenceNodeCordoned, Target: "node-a",
		Observed: map[string]string{"reason": "draining"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !next.Nodes["node-a"].Cordoned || next.Nodes["node-a"].CordonReason != "draining" {
		t.Fatalf("cordon did not project: %+v", next.Nodes["node-a"])
	}
	if world.Nodes["node-a"].Cordoned {
		t.Fatal("Project mutated the world it was given")
	}

	back, err := Project(next, Evidence{Kind: EvidenceNodeUncordoned, Target: "node-a"})
	if err != nil {
		t.Fatal(err)
	}
	if back.Nodes["node-a"].Cordoned || back.Nodes["node-a"].CordonReason != "" {
		t.Fatal("uncordon did not clear the cordon")
	}
	if _, err := Project(world, Evidence{Kind: EvidenceNodeCordoned, Target: "ghost"}); err == nil {
		t.Fatal("cordon evidence for an unknown node was projected")
	}
}

// Evacuation reports what a drain would cost, and separates the allocations that
// cannot simply be recreated elsewhere.
func TestEvacuationSeparatesStatefulWork(t *testing.T) {
	world := lifecycleWorld()
	evacuation := PlanEvacuation(world, "node-a")
	if len(evacuation.Allocations) != 2 {
		t.Fatalf("expected two allocations to move, got %v", evacuation.Allocations)
	}
	if len(evacuation.Stateful) != 1 || evacuation.Stateful[0] != "db-0" {
		t.Fatalf("stateful set = %v, want [db-0]", evacuation.Stateful)
	}

	// A stopped allocation needs no evacuation.
	world.Allocations["web-0"].Phase = AllocationStopped
	if got := PlanEvacuation(world, "node-a"); len(got.Allocations) != 1 {
		t.Fatalf("a stopped allocation was counted: %v", got.Allocations)
	}
	if empty := PlanEvacuation(world, "node-b"); !empty.Empty() {
		t.Fatalf("an empty node reported work: %v", empty.Allocations)
	}
}

// Automatic cordoning must consider each unhealthy node once, or it would
// re-propose the same decision every round.
func TestFailedNodesExcludesAlreadyCordoned(t *testing.T) {
	world := lifecycleWorld()
	world.Nodes["node-a"].Healthy = false
	if got := FailedNodes(world); len(got) != 1 || got[0] != "node-a" {
		t.Fatalf("FailedNodes = %v, want [node-a]", got)
	}
	world.Nodes["node-a"].Cordoned = true
	if got := FailedNodes(world); len(got) != 0 {
		t.Fatalf("an already-cordoned node was reported again: %v", got)
	}
}

// Losing contact with a node is ordinary: its daemon is upgraded, the machine
// reboots, or the server itself restarts. Only a node that stays away has
// failed, because the cordon that follows outlives the outage and drains it.
func TestNodeIsNotFailedUntilTheGraceHasPassed(t *testing.T) {
	start := time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC)
	observe := func(world World, kind string, at time.Time) World {
		t.Helper()
		next, err := Project(world, Evidence{
			Kind: kind, Target: "node-a", Source: "controller", ObservedAt: at,
			Observed: map[string]string{"node": "node-a"},
		})
		if err != nil {
			t.Fatal(err)
		}
		return next
	}
	world := observe(lifecycleWorld(), EvidenceNodeUnreachable, start)
	if node := world.Nodes["node-a"]; node.Schedulable() || !node.UnhealthySince.Equal(start) {
		t.Fatalf("losing contact must stop placement at once and date the outage: %+v", node)
	}

	at := func(world World, now time.Time) []string {
		world.ObservedAt = now
		return FailedNodes(world)
	}
	if got := at(world, start.Add(NodeFailureGrace-time.Second)); len(got) != 0 {
		t.Fatalf("the node failed inside its grace: %v", got)
	}
	if got := at(world, start.Add(NodeFailureGrace)); len(got) != 1 || got[0] != "node-a" {
		t.Fatalf("the node never failed: %v", got)
	}

	// Repeating the observation must not restart the clock, or a node observed
	// often enough would never be declared failed.
	repeated := observe(world, EvidenceNodeUnreachable, start.Add(time.Minute))
	if got := repeated.Nodes["node-a"].UnhealthySince; !got.Equal(start) {
		t.Fatalf("a repeated observation moved the outage to %s", got)
	}

	// Coming back clears it, so the next outage is measured from its own start.
	back := observe(world, EvidenceNodeReachable, start.Add(2*time.Minute))
	if node := back.Nodes["node-a"]; !node.Schedulable() || !node.UnhealthySince.IsZero() {
		t.Fatalf("the node did not return to service: %+v", node)
	}
	later := start.Add(time.Hour)
	again := observe(back, EvidenceNodeUnreachable, later)
	if got := at(again, later.Add(time.Minute)); len(got) != 0 {
		t.Fatalf("a new outage inherited the age of the last one: %v", got)
	}
}

// An action on an allocation is sent to the node it names. The simulation has
// no nodes to send to and accepted actions that named none, so the remediation
// agent passed its tests while every one of its repairs was refused on a real
// cluster. The kernel now holds both to the same rule.
func TestKernelRequiresTheNodeHoldingTheAllocation(t *testing.T) {
	goal := spreadGoal(1, 0)
	for _, kind := range []ActionKind{
		ActionStopAllocation, ActionDeleteAllocation, ActionStartAllocation,
		ActionAttachNetwork, ActionDrainAllocation,
	} {
		for _, node := range []string{"", "node-b", "nowhere"} {
			err := validateAction(goal, lifecycleWorld(), Action{
				ID: "act", Kind: kind, Target: "web-0", Workload: "web", Node: node,
			})
			if err == nil || !strings.Contains(err.Error(), `is on node "node-a"`) {
				t.Fatalf("%s addressed to %q: want the wrong node refused, got %v", kind, node, err)
			}
		}
	}
}
