package control

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

type fixedEvidence []Evidence

func (f fixedEvidence) ReplayEvidence() ([]Evidence, error) { return f, nil }

// historyOnNodeB is what a stateful workload leaves behind on node-b.
func historyOnNodeB() fixedEvidence {
	at := time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC)
	return fixedEvidence{
		{Kind: EvidenceImagePresent, Target: spreadImage, Source: "node:node-b", ObservedAt: at,
			Observed: map[string]string{"node": "node-b", "image": spreadImage}},
		{Kind: EvidenceAllocationCreated, Target: "web-0", Source: "node:node-b", ObservedAt: at,
			Observed: map[string]string{"node": "node-b", "workload": "web", "replica": "0",
				"image": spreadImage, "cpu_millis": "100", "memory_mb": "128"}},
		{Kind: EvidenceVolumeCreated, Target: "data", Source: "node:node-b", ObservedAt: at,
			Observed: map[string]string{"node": "node-b"}},
		{Kind: EvidenceAllocationRunning, Target: "web-0", Source: "node:node-b", ObservedAt: at,
			Observed: map[string]string{"running": "true"}},
		{Kind: EvidenceNodeUnreachable, Target: "node-b", Source: "controller", ObservedAt: at,
			Observed: map[string]string{"node": "node-b"}},
	}
}

// Removing a retired machine from the inventory used to stop the server from
// starting, because replay refused the first event that mentioned it.
func TestReplayStandsInForAbsentNodes(t *testing.T) {
	base := spreadWorld(map[string]string{"node-a": "rack-1"})
	projector, err := NewDurableProjector(base, historyOnNodeB())
	if err != nil {
		t.Fatalf("history naming a removed node could not be replayed: %v", err)
	}
	check := func(world World) {
		t.Helper()
		node := world.Nodes["node-b"]
		if node == nil || node.Schedulable() || !node.Cordoned || node.CordonReason != AbsentNodeReason ||
			node.Capacity != (Resources{}) {
			t.Fatalf("the absent node was not taken out of service: %+v", node)
		}
		// Forgetting these would start the workload again on an empty volume.
		if allocation := world.Allocations["web-0"]; allocation == nil || allocation.Node != "node-b" {
			t.Fatalf("the allocation there was forgotten: %+v", allocation)
		}
		if volume := world.Volumes["data"]; volume == nil || volume.Node != "node-b" {
			t.Fatalf("the data there was forgotten: %+v", volume)
		}
		if !world.Nodes["node-a"].Schedulable() {
			t.Fatal("another node was affected")
		}
	}
	check(projector.World())
	if err := projector.Rebuild(historyOnNodeB()); err != nil {
		t.Fatal(err)
	}
	check(projector.World())

	// Describing the node again is all it takes to bring it back.
	restored, err := NewDurableProjector(
		spreadWorld(map[string]string{"node-a": "rack-1", "node-b": "rack-2"}), historyOnNodeB())
	if err != nil {
		t.Fatal(err)
	}
	if node := restored.World().Nodes["node-b"]; node.Cordoned || node.Capacity == (Resources{}) {
		t.Fatalf("a described node was stood in for: %+v", node)
	}
}

func TestNothingIsPlacedOnAnAbsentNode(t *testing.T) {
	base := spreadWorld(map[string]string{"node-a": "rack-1"})
	projector, err := NewDurableProjector(base, historyOnNodeB())
	if err != nil {
		t.Fatal(err)
	}
	world := projector.World()
	// Even uncordoned and answering, there is no capacity known to exist there.
	world.Nodes["node-b"].Cordoned, world.Nodes["node-b"].Healthy = false, true
	goal := spreadGoal(2, 0)
	err = validateAction(goal, world, Action{
		ID: "create", Kind: ActionCreateAllocation, Target: "web-1", Workload: "web",
		Node: "node-b", Image: spreadImage, Replica: 1, Resources: goal.Workload.Resources,
		Port: goal.Workload.Port,
	})
	if err == nil || !strings.Contains(err.Error(), "capacity") {
		t.Fatalf("want placement refused for want of capacity, got %v", err)
	}
}

// Standing in is for history. A node nobody described must not enter the world
// by reporting about itself.
func TestLiveEvidenceDoesNotAddNodes(t *testing.T) {
	projector, err := NewDurableProjector(spreadWorld(map[string]string{"node-a": "rack-1"}), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, evidence := range historyOnNodeB() {
		if evidence.Kind == EvidenceAllocationRunning {
			continue // names an allocation, not a node
		}
		if err := projector.Project(evidence); err == nil || !strings.Contains(err.Error(), "unknown node") {
			t.Errorf("%s from an undescribed node: %v", evidence.Kind, err)
		}
	}
	if len(projector.World().Nodes) != 1 {
		t.Fatal("live evidence added a node")
	}
}

func TestReplayStillRefusesBrokenHistory(t *testing.T) {
	at := time.Now()
	for name, evidence := range map[string]Evidence{
		"no node named":      {Kind: EvidenceImagePresent, Target: spreadImage, ObservedAt: at, Source: "x", Observed: map[string]string{"image": spreadImage}},
		"unknown allocation": {Kind: EvidenceAllocationRunning, Target: "ghost", ObservedAt: at, Source: "x", Observed: map[string]string{}},
		"unknown node, then broken": {Kind: EvidenceImagePresent, Target: spreadImage, ObservedAt: at, Source: "x",
			Observed: map[string]string{"node": "node-z"}},
	} {
		if _, err := NewDurableProjector(World{}, fixedEvidence{evidence}); err == nil {
			t.Errorf("%s: replayed", name)
		} else if !strings.Contains(fmt.Sprint(err), "replay evidence 1") {
			t.Errorf("%s: the error does not say where history is broken: %v", name, err)
		}
	}
}
