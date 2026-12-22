package node

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/arcbjorn/a4s/control"
)

// The remediation agent was only ever tested against the simulation, which has
// no nodes to send to. This drives it through the executor a server uses, over
// a socket, to a node that has to carry the repair out.
func TestRepairsReachARealNode(t *testing.T) {
	fixture := newEnrollFixture(t)
	defer fixture.stop()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		_ = DialServer(ctx, "tcp", fixture.listener.Addr().String(), "base",
			fixture.nodeKey, fixture.dispatcher, 2*time.Second)
	}()
	waitForNode(t, fixture.registry, "base")

	resources := control.Resources{CPUMillis: 100, MemoryMB: 128}
	goal := control.Goal{
		APIVersion: control.APIVersion, ID: "web-public", Objective: "serve web",
		Workload: control.WorkloadSpec{Name: "web", Image: testImage, Replicas: 1, Resources: resources},
	}
	repair := func(change func(*control.World)) (control.World, *control.Engine, error) {
		t.Helper()
		world := control.World{
			Nodes: map[string]*control.Node{"base": {ID: "base", Healthy: true,
				Capacity: control.Resources{CPUMillis: 4000, MemoryMB: 8192}, Used: resources}},
			Allocations: map[string]*control.Allocation{"web-0": {ID: "web-0", Workload: "web",
				Node: "base", Image: testImage, Phase: control.AllocationRunning, Resources: resources}},
		}
		change(&world)
		projector, err := control.NewDurableProjector(world, nil)
		if err != nil {
			t.Fatal(err)
		}
		engine := control.NewEngineWith(
			NewRegistryExecutor(fixture.registry, "control-1", fixture.serverKey),
			projector, control.RemediationAgent{})
		// One round, because nothing here places a replacement.
		err = engine.Run(goal, 1)
		return projector.World(), engine, err
	}

	t.Run("retire", func(t *testing.T) {
		world, _, err := repair(func(w *control.World) {
			w.Allocations["web-0"].Phase = control.AllocationStopped
		})
		if _, held := world.Allocations["web-0"]; held {
			t.Fatalf("the stopped allocation was not retired: %v", err)
		}
	})

	t.Run("cordon a node that is gone", func(t *testing.T) {
		cancel()
		waitForNoNodes(t, fixture.registry)
		world, engine, err := repair(func(w *control.World) {
			w.Nodes["base"].Healthy = false
			w.Nodes["base"].UnhealthySince = time.Now().Add(-2 * control.NodeFailureGrace)
		})
		if !world.Nodes["base"].Cordoned {
			t.Fatalf("a node that cannot be reached could not be cordoned: %v", err)
		}
		for _, event := range engine.Events {
			if strings.Contains(event.Message, "not connected") {
				t.Fatalf("the cordon was held to reaching the node: %+v", event)
			}
		}
	})
}
