package main

import (
	"context"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/arcbjorn/a4s/control"
	a4snode "github.com/arcbjorn/a4s/node"
	"github.com/arcbjorn/a4s/obs"
)

// next returns what a channel has, and fails instead of waiting for ever.
func next[T any](t *testing.T, what string, from <-chan T) T {
	t.Helper()
	select {
	case value := <-from:
		return value
	case <-time.After(5 * time.Second):
		t.Fatalf("no %s", what)
	}
	panic("unreachable")
}

// Whoever submits a goal does not wait for the interval at which all goals are driven.
func TestAChangedGoalIsDrivenAtOnce(t *testing.T) {
	fixture := newRemoteFixture(t)
	signing, err := loadPrivateKey(generatedKey(t, "signing"))
	if err != nil {
		t.Fatal(err)
	}
	registry := a4snode.NewRegistry()
	r := newReconciler(reconcilerConfig{Repairs: 1, Deployments: 1, Deadline: 5 * time.Second},
		slog.New(slog.NewTextHandler(io.Discard, nil)), fixture.instance,
		a4snode.NewRegistryExecutor(registry, "control-1", signing), a4snode.NewRegistryObserver(registry, "control-1", signing),
		registry, obs.NewMetrics(), control.World{})
	ctx := context.Background()
	goal, err := loadGoal(example("web-service.json"))
	if err != nil {
		t.Fatal(err)
	}
	drive := func() driven {
		t.Helper()
		r.start(ctx)
		if _, driving := r.running[goal.ID]; !driving {
			t.Fatal("the goal is not driven")
		}
		return next(t, "result", r.results)
	}

	if err := fixture.instance.Submit(goal); err != nil {
		t.Fatal(err)
	}
	if id := next(t, "announcement of the submitted goal", fixture.instance.Changed()); id != goal.ID {
		t.Fatalf("it announces %q", id)
	}
	r.hasten(goal.ID)

	// It cannot be met without a node, so it is looked at again soon, and after a longer pause.
	r.finish(drive())
	if id := next(t, "second look", r.soon); id != goal.ID || r.hurried[id] != 2*firstLook {
		t.Fatalf("%q is looked at again, and after that in %s", id, r.hurried[id])
	}

	// A change while it is driven counts as well.
	r.due(goal.ID)
	r.start(ctx)
	r.hasten(goal.ID)
	r.finish(next(t, "result", r.results))
	if _, waits := r.waiting[goal.ID]; !waits || len(r.again) != 0 {
		t.Error("a change during the run is forgotten")
	}

	// In the end it is driven at the interval of all others.
	r.hurried[goal.ID] = reconcileInterval
	r.finish(drive())
	if _, hurried := r.hurried[goal.ID]; hurried || len(r.waiting) != 0 {
		t.Error("a goal that is not met is hurried for ever")
	}

	// Removing it may release what others wait for, so all are looked at.
	if _, err := fixture.instance.Remove(goal.ID, "", "ops"); err != nil {
		t.Fatal(err)
	}
	if id := next(t, "announcement of the removal", fixture.instance.Changed()); id != goal.ID {
		t.Fatalf("it announces %q", id)
	}
	r.hasten("")
	if _, waits := r.waiting[goal.ID]; !waits {
		t.Error("nobody looks at the goals after something was released")
	}
	r.finish(drive())
	if id := next(t, "announcement that it is gone", fixture.instance.Changed()); id != "" {
		t.Fatalf("it announces %q", id)
	}
	r.tick(ctx)
	if len(r.hurried)+len(r.again)+len(r.waiting) != 0 {
		t.Errorf("a goal that is gone is remembered: %v %v %v", r.hurried, r.again, r.waiting)
	}
}
