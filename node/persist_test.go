package node

import (
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/arcbjorn/a4s/control"
)

// Fail the actual file replacement, even under root, then restore the original
// path so the test can check retry and restart against the same state file.
func failStateWrite(t *testing.T, path *string, update func() error) {
	t.Helper()
	original := *path
	*path = t.TempDir()
	defer func() { *path = original }()
	if err := update(); err == nil {
		t.Fatal("write to a directory succeeded")
	}
}

func TestQueuePublishesOnlyDurableChanges(t *testing.T) {
	q := testQueue(t, time.Unix(1_700_000_000, 0).UTC())
	b := QueueBroker{Queue: q, Agents: meteredAgents(t, "triage-0")}
	enqueue := func() error { return q.Enqueue("first", "work") }
	failStateWrite(t, &q.path, enqueue)
	if waiting, _ := q.Depth(); waiting != 0 {
		t.Fatal("failed enqueue is visible")
	}
	if err := enqueue(); err != nil {
		t.Fatal(err)
	}
	if err := q.Enqueue("second", "work"); err != nil {
		t.Fatal(err)
	}
	failStateWrite(t, &q.path, func() error { _, _, err := b.Claim("triage-0"); return err })
	task, ok, err := b.Claim("triage-0")
	if err != nil || !ok || task.ID != "first" || task.Attempts != 1 {
		t.Fatalf("retry: %+v, %v", task, err)
	}
	for _, update := range []func() error{
		func() error { return b.Ack("triage-0", "first") },
		func() error { return b.Requeue("triage-0", "first") },
		func() error { return b.Release("triage-0") },
	} {
		failStateWrite(t, &q.path, update)
		if waiting, active := q.Depth(); waiting != 1 || active != 1 || b.Agents.MayClaim("triage-0") == nil {
			t.Fatal("failed update lost claim")
		}
	}
	if err := b.Ack("triage-0", "first"); err != nil {
		t.Fatal(err)
	}
	reopened, err := OpenQueue(q.path, q.Name, q.Workload)
	if err != nil {
		t.Fatal(err)
	}
	if task, ok, err := reopened.Claim("triage-0"); err != nil || !ok || task.ID != "second" {
		t.Fatalf("restart: %+v, %v", task, err)
	}
}

func TestDesiredStatePublishesOnlyDurableChanges(t *testing.T) {
	s, err := OpenDesiredState(filepath.Join(t.TempDir(), "desired"))
	if err != nil {
		t.Fatal(err)
	}
	entry := DesiredAllocation{ID: "app-0", Running: true}
	record := func() error { return s.Record(entry) }
	failStateWrite(t, &s.path, record)
	if _, ok := s.Get(entry.ID); ok {
		t.Fatal("failed intent recorded")
	}
	if err := record(); err != nil {
		t.Fatal(err)
	}
	add := func() error { return s.AddVolume(entry.ID, control.VolumeRef{Name: "data"}) }
	for _, update := range []func() error{
		func() error { return s.SetRunning(entry.ID, false) },
		func() error { return s.recordRestart(entry.ID) },
		func() error { return s.Forget(entry.ID) }, add,
	} {
		failStateWrite(t, &s.path, update)
		if got, ok := s.Get(entry.ID); !ok || !reflect.DeepEqual(got, entry) {
			t.Fatalf("failed update changed intent: %+v", got)
		}
	}
	if err := add(); err != nil {
		t.Fatal(err)
	}
	reopened, err := OpenDesiredState(s.path)
	if err != nil {
		t.Fatal(err)
	}
	if got, ok := reopened.Get(entry.ID); !ok || len(got.Volumes) != 1 || got.Volumes[0].Name != "data" {
		t.Fatalf("retry missing on restart: %+v", got)
	}
}

func TestVolumePublishesOnlyDurableOwnership(t *testing.T) {
	v, root, state := volumeFixture(t)
	for i, action := range []control.Action{
		createAction("data"),
		volumeAction(control.ActionAttachVolume, "app-0", "data"),
		volumeAction(control.ActionDetachVolume, "app-0", "data"),
	} {
		before, exists := v.record("data")
		update := func() error { _, err := v.Execute(t.Context(), action); return err }
		failStateWrite(t, &v.state, update)
		if got, ok := v.record("data"); ok != exists || got != before {
			t.Fatalf("failed %s changed ownership: %+v", action.Kind, got)
		}
		for range 2 {
			if err := update(); err != nil {
				t.Fatal(err)
			}
		}
		reopened, err := OpenVolumes(root, state)
		if err != nil {
			t.Fatal(err)
		}
		owner, generation, ok := reopened.Owner("data")
		if !ok || generation != uint64(i) || (owner == "app-0") != (i == 1) {
			t.Fatalf("restart after %s: %q, generation %d", action.Kind, owner, generation)
		}
	}
}
