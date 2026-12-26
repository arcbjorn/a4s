package eventlog

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/arcbjorn/a4s/control"
)

// headBefore is the hash of the last of these events as computed by the build from before
// goals had generations and containers. History is encoded again when it is verified, so a
// new field that is written where it used to be absent makes every log unreadable.
const headBefore = "8da259b76ed15e2f1d315f59d68b463719e11e87a21f251c99e0f7891ee1b12d"

func eventsBefore() []control.Event {
	at := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	const image = "registry.example/web@sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"
	goal := control.Goal{
		APIVersion: control.APIVersion, ID: "web-public", Objective: "keep one web replica reachable",
		Workload: control.WorkloadSpec{
			Name: "web", Image: image, Replicas: 1, Port: 8080,
			Resources:  control.Resources{CPUMillis: 100, MemoryMB: 128},
			LaunchSpec: control.LaunchSpec{Env: []control.EnvVar{{Name: "MODE", Value: "a"}}, User: "101:101"},
			Secrets:    []control.SecretRef{{Name: "token", Version: "v1", MountPath: "/run/token"}},
			Volumes:    []control.VolumeRef{{Name: "web-data", MountPath: "/data"}},
		},
		Route:       &control.RouteSpec{Host: "web.example.com", Port: 443, Exposure: "public"},
		Constraints: control.Constraints{AllowedNodes: []string{"base"}},
	}
	return []control.Event{
		{Sequence: 1, At: at, Type: control.EventGoalSubmitted, Actor: "operator:arc",
			GoalID: goal.ID, Target: "web", Message: goal.Objective, Goal: &goal},
		{Sequence: 2, At: at.Add(time.Second), Type: control.EventActionCompleted, Actor: "node-executor",
			GoalID: goal.ID, ProposalID: "placement-agent-r1", ActionID: "create-web-0", Target: "web-0",
			Kind: "create_allocation", WorldRevision: 2, Message: "create_allocation",
			Evidence: &control.Evidence{
				Kind: control.EvidenceAllocationCreated, Target: "web-0", Source: "node:base", ObservedAt: at.Add(time.Second),
				Observed: map[string]string{
					"node": "base", "workload": "web", "image": image, "replica": "0", "cpu_millis": "100", "memory_mb": "128",
				},
			}},
		{Sequence: 3, At: at.Add(2 * time.Second), Type: control.EventGoalWithdrawn, Actor: "operator:arc",
			GoalID: goal.ID, WorldRevision: 2, Message: "goal withdrawn"},
	}
}

func TestHistoryFromBeforeKeepsItsHashes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "events.db")
	log, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, event := range eventsBefore() {
		if err := log.Append(event); err != nil {
			t.Fatal(err)
		}
	}
	if head := log.Head().Hash; head != headBefore {
		t.Fatalf("the head is %s, and an earlier build made %s: it could not open a log of this one, nor this one of it", head, headBefore)
	}
	if err := log.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer reopened.Close()
	if err := reopened.Verify(); err != nil {
		t.Fatal(err)
	}
}

func TestOneChangedByteBreaksTheHash(t *testing.T) {
	events := eventsBefore()
	before, err := eventHash("", events[0])
	if err != nil {
		t.Fatal(err)
	}
	events[0].Goal.Objective += "."
	after, err := eventHash("", events[0])
	if err != nil {
		t.Fatal(err)
	}
	if before == after {
		t.Fatal("another objective has the same hash")
	}
}
