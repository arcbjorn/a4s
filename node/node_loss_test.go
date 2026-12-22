package node

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/arcbjorn/a4s/control"
)

// A returned node is told to remove a copy that was replaced while it was away.
// This drives it from the agent to a node over a socket, because the simulation
// has only one place for a copy to be.
func TestReturnedNodeRemovesAnAbandonedCopy(t *testing.T) {
	fixture := newEnrollFixture(t)
	defer fixture.stop()
	fixture.dispatcher.Runtime = &CompositeRuntime{Containers: fixture.dispatcher.Runtime.(*ContainerRuntime)}
	fixture.backend.states["web-0"] = BackendState{Exists: true, Running: true}
	desired := fixture.dispatcher.Desired
	if err := desired.Record(DesiredAllocation{ID: "web-0", Workload: "web", Running: true}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		_ = DialServer(ctx, "tcp", fixture.listener.Addr().String(), "base",
			fixture.nodeKey, fixture.dispatcher, 2*time.Second)
	}()
	waitForNode(t, fixture.registry, "base")

	resources := control.Resources{CPUMillis: 100, MemoryMB: 128}
	copyOn := func(node string) *control.Allocation {
		return &control.Allocation{ID: "web-0", Workload: "web", Node: node, Image: testImage,
			Phase: control.AllocationRunning, Resources: resources}
	}
	world := control.World{
		Nodes: map[string]*control.Node{
			"base": {ID: "base", Healthy: true, Cordoned: true, CordonAutomatic: true,
				Capacity: control.Resources{CPUMillis: 4000, MemoryMB: 8192}, Used: resources},
			"spare": {ID: "spare", Healthy: true,
				Capacity: control.Resources{CPUMillis: 4000, MemoryMB: 8192}, Used: resources},
		},
		Allocations: map[string]*control.Allocation{"web-0": copyOn("spare")},
		Abandoned:   map[string]*control.Allocation{control.CopyKey("base", "web-0"): copyOn("base")},
	}
	world.Allocations["web-0"].Ready = true
	projector, err := control.NewDurableProjector(world, nil)
	if err != nil {
		t.Fatal(err)
	}
	engine := control.NewEngineWith(NewRegistryExecutor(fixture.registry, "control-1", fixture.serverKey),
		projector, control.RemediationAgent{}, control.CleanupAgent{})
	goal := control.Goal{
		APIVersion: control.APIVersion, ID: "web-public", Objective: "serve web",
		Workload: control.WorkloadSpec{Name: "web", Image: testImage, Replicas: 1, Resources: resources},
	}
	if err := engine.Run(goal, 5); err != nil {
		t.Fatal(err)
	}

	if fixture.backend.stoppedID != "web-0" || fixture.backend.deletedID != "web-0" {
		t.Fatal("the node did not stop and delete its copy")
	}
	if len(desired.List()) != 0 {
		t.Fatalf("the node would start it again: %+v", desired.List())
	}
	after := projector.World()
	if len(after.Abandoned) != 0 || !after.Nodes["base"].Schedulable() ||
		after.Nodes["base"].Used != (control.Resources{}) {
		t.Fatalf("the node did not return to service clean: %+v", after.Nodes["base"])
	}
	if replacement := after.Allocations["web-0"]; replacement == nil || replacement.Node != "spare" || !replacement.Ready {
		t.Fatalf("removing the old copy touched its replacement: %+v", replacement)
	}
}

func TestRemoveAbandonedLeavesNothingBehind(t *testing.T) {
	action := control.Action{ID: "remove", Kind: control.ActionRemoveAbandoned, Target: "web-0", Node: "base"}
	backend := &supervisedBackend{states: map[string]BackendState{}}
	runtime := &CompositeRuntime{Containers: NewContainerRuntime(backend)}

	// A rebooted node has nothing left to stop, and a retry finds the same.
	for range 2 {
		evidence, err := runtime.Execute(context.Background(), action)
		if err != nil {
			t.Fatal(err)
		}
		if evidence.Kind != control.EvidenceAbandonedRemoved || evidence.Target != "web-0" {
			t.Fatalf("evidence = %+v", evidence)
		}
	}

	// A copy that is still there is not reported removed.
	backend.deleteErr = errors.New("snapshot is busy")
	if evidence, err := runtime.Execute(context.Background(), action); err == nil {
		t.Fatalf("a failed delete was reported as %+v", evidence)
	}
	if _, err := (&CompositeRuntime{}).Execute(context.Background(), action); err == nil {
		t.Fatal("a node without containers reported one removed")
	}
}

// The spend ceiling of the cluster is measured against what nodes report having
// reserved. An omitted budget reads as an agent that cannot spend anything.
func TestCreationReportsTheAgentBudget(t *testing.T) {
	budget := control.Budget{Tokens: 1000, CostMillis: 5, WallSeconds: 60, ToolCalls: 7}
	action := control.Action{ID: "create-web-0", Kind: control.ActionCreateAllocation, Target: "web-0",
		Workload: "web", Node: "base", Image: testImage,
		Resources: control.Resources{CPUMillis: 100, MemoryMB: 128}, Budget: budget}
	dispatcher := &Dispatcher{NodeID: "base", Now: time.Now}
	evidence := dispatcher.attribute(control.Evidence{Kind: control.EvidenceAllocationCreated, Target: "web-0"}, action)
	world := control.World{Nodes: map[string]*control.Node{"base": {ID: "base", Healthy: true}},
		Allocations: map[string]*control.Allocation{}}
	next, err := control.Project(world, evidence)
	if err != nil {
		t.Fatal(err)
	}
	if got := control.Commitment(next).Budget; got != budget {
		t.Fatalf("the cluster counts %+v, want %+v", got, budget)
	}
}
