package server

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/arcbjorn/a4s/control"
	"github.com/arcbjorn/a4s/eventlog"
)

// rival is another goal for the workload testGoal runs.
func rival() control.Goal {
	goal := testGoal()
	goal.ID = "rival"
	return goal
}

func openOwned(t *testing.T) (*Server, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "events.jsonl")
	server := openServer(t, path)
	if err := server.Submit(testGoal()); err != nil {
		t.Fatal(err)
	}
	return server, path
}

// Every way a goal gets in is held to the same rule, and withdrawing a goal is
// what gives its workload up.
func TestSecondGoalForAWorkloadIsRefused(t *testing.T) {
	server, path := openOwned(t)
	defer func() { server.Close() }()
	ways := map[string]func() error{
		"submit":      func() error { return server.Submit(rival()) },
		"operator":    func() error { return server.SubmitAs("operator:arc", rival()) },
		"git":         func() error { return server.SubmitAs(SourceGit, rival()) },
		"server file": func() error { _, err := server.SubmitFile(rival()); return err },
	}
	refused := func(when string) {
		t.Helper()
		events := len(server.Events())
		for way, submit := range ways {
			err := submit()
			if err == nil || !strings.Contains(err.Error(), `workload "web" belongs to goal "web-public"`) {
				t.Errorf("%s, by %s: %v", when, way, err)
			}
		}
		if got := len(server.Events()); got != events {
			t.Errorf("%s: refused goals were recorded", when)
		}
	}
	refused("while it is driven")
	server = reopen(t, server, path)
	refused("after a restart")
	if err := server.Submit(goalWithImage(nextImage)); err != nil {
		t.Fatalf("the owner cannot change its own goal: %v", err)
	}
	if err := server.Withdraw("web-public", "", "arc"); err != nil {
		t.Fatal(err)
	}
	if err := server.Submit(rival()); err != nil {
		t.Fatalf("a withdrawn goal still owns its workload: %v", err)
	}
	if err := server.Submit(testGoal()); err == nil {
		t.Fatal("the withdrawn goal took the workload back from its new owner")
	}
}

// History from before ownership was checked can hold two goals for a workload.
// The first keeps it, across an update of either, and the server starts.
func TestRecordedConflictKeepsTheFirstOwner(t *testing.T) {
	server, path := openOwned(t)
	if err := server.Close(); err != nil {
		t.Fatal(err)
	}
	log, err := eventlog.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	updated, late := goalWithImage(nextImage), rival()
	for _, goal := range []control.Goal{late, updated} {
		if _, err := log.AppendNext(control.Event{Type: control.EventGoalSubmitted,
			Actor: "operator:arc", GoalID: goal.ID, Goal: &goal}); err != nil {
			t.Fatal(err)
		}
	}
	if err := log.Close(); err != nil {
		t.Fatal(err)
	}

	server = openServer(t, path)
	defer func() { server.Close() }()
	if goals := server.Goals(); len(goals) != 1 || goals[0].ID != "web-public" || drivenImage(server) != nextImage {
		t.Fatalf("driving %+v", goals)
	}
	if reason := server.SuspendedGoals()["rival"]; !strings.Contains(reason, `belongs to goal "web-public"`) {
		t.Fatalf("the later goal is suspended for %q", reason)
	}
	if err := server.Submit(testGoal()); err != nil || drivenImage(server) != testImage {
		t.Fatalf("the suspended goal keeps the driven one from being updated: %v", err)
	}
	// It still stands, so nobody takes the workload past it unnoticed.
	if err := server.Withdraw("web-public", "", "arc"); err != nil {
		t.Fatal(err)
	}
	if err := server.Submit(testGoal()); err == nil || !strings.Contains(err.Error(), `belongs to goal "rival"`) {
		t.Fatalf("a suspended goal lost its claim: %v", err)
	}
	if err := server.Submit(rival()); err != nil {
		t.Fatalf("the suspended goal cannot be resumed once it is alone: %v", err)
	}
}

// A goal that cannot be driven must not keep a workload from the one that can.
func TestInvalidGoalDoesNotSuspendAValidOne(t *testing.T) {
	path := filepath.Join(t.TempDir(), "events.jsonl")
	log, err := eventlog.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	broken, valid := rival(), testGoal()
	broken.Workload.Image = "registry.example/web:latest"
	for _, goal := range []control.Goal{broken, valid} {
		if _, err := log.AppendNext(control.Event{Type: control.EventGoalSubmitted,
			Actor: "operator:arc", GoalID: goal.ID, Goal: &goal}); err != nil {
			t.Fatal(err)
		}
	}
	if err := log.Close(); err != nil {
		t.Fatal(err)
	}
	server := openServer(t, path)
	defer server.Close()
	if goals := server.Goals(); len(goals) != 1 || goals[0].ID != "web-public" {
		t.Fatalf("driving %+v", goals)
	}
}

// Withdrawing a goal leaves its workload running, so the others keep finding it.
func TestWithdrawnWorkloadKeepsItsName(t *testing.T) {
	server, path := openOwned(t)
	defer func() { server.Close() }()
	executor := control.NewMemoryExecutor(server.World())
	reconcile := func(goal string, allocations ...string) {
		t.Helper()
		if err := server.Reconcile(goal, executorOver{executor}, webProber(executor, allocations...)()); err != nil {
			t.Fatal(err)
		}
	}
	reconcile("web-public", "web-0")
	if err := server.Withdraw("web-public", "", "arc"); err != nil {
		t.Fatal(err)
	}
	other := testGoal()
	other.ID, other.Workload.Name = "other", "other"
	if err := server.Submit(other); err != nil {
		t.Fatal(err)
	}
	reconcile("other", "other-0", "web-0")
	names := func(when string) {
		t.Helper()
		zone := server.ServiceZone("base")
		for _, workload := range []string{"web", "other"} {
			if len(zone.Records[control.ServiceName(workload)]) == 0 {
				t.Errorf("%s: %s has no name", when, workload)
			}
		}
		if got := server.World().Nodes["base"].ZoneFingerprint; got != zone.Fingerprint() {
			t.Errorf("%s: the node was sent another zone", when)
		}
	}
	names("after the withdrawal")
	server = reopen(t, server, path)
	names("after a restart")
}

// A goal that moves on to another workload name leaves the old one running.
// Every goal has to agree on what that means for the names, or they would send
// the node one set after the other for ever.
func TestRenamedWorkloadDoesNotDivideTheGoals(t *testing.T) {
	server, _ := openOwned(t)
	defer server.Close()
	executor := control.NewMemoryExecutor(server.World())
	other := testGoal()
	other.ID, other.Workload.Name = "other", "other"
	if err := server.Submit(other); err != nil {
		t.Fatal(err)
	}
	reconcile := func(goal string) uint64 {
		t.Helper()
		prober := webProber(executor, "web-0", "renamed-0", "other-0")()
		if err := server.Reconcile(goal, executorOver{executor}, prober); err != nil {
			t.Fatal(err)
		}
		return server.World().Revision
	}
	reconcile("web-public")
	reconcile("other")
	renamed := testGoal()
	renamed.Workload.Name = "renamed"
	if err := server.Submit(renamed); err != nil {
		t.Fatal(err)
	}
	reconcile("web-public")
	settled := reconcile("other")
	if got := reconcile("web-public"); got != settled {
		t.Fatal("the renamed goal republished what the other one had just published")
	}
	if got := reconcile("other"); got != settled {
		t.Fatal("the other goal republished what the renamed one had just published")
	}
	if names := server.ServiceZone("base").Records; len(names) != 3 {
		t.Fatalf("want all three workloads named, got %v", names)
	}
}

// A node that restarted between two looks was connected at both of them.
func TestNewSessionIsNoticed(t *testing.T) {
	server, path := openOwned(t)
	defer func() { server.Close() }()
	executor := control.NewMemoryExecutor(server.World())
	settle := func() string {
		t.Helper()
		if err := server.Reconcile("web-public", executorOver{executor}, webProber(executor, "web-0")()); err != nil {
			t.Fatal(err)
		}
		return server.World().Nodes["base"].ZoneFingerprint
	}
	observe := func(session uint64, want string) {
		t.Helper()
		events := len(server.Events())
		if err := server.ObserveSessions(map[string]uint64{"base": session}); err != nil {
			t.Fatal(err)
		}
		if got := server.World().Nodes["base"].ZoneFingerprint; got != want {
			t.Fatalf("session %d: names are taken to be %q, want %q", session, got, want)
		}
		if want != "" && want != control.Unverified && len(server.Events()) != events {
			t.Fatal("seeing the same session again was recorded")
		}
	}
	observe(1, "")
	installed := settle()
	observe(1, installed)
	observe(2, control.Unverified)
	if got := settle(); got != installed {
		t.Fatalf("the names were not sent again: %q", got)
	}
	// A restarted server has not seen this session, and cannot know what
	// happened to the node in the meantime.
	server = reopen(t, server, path)
	observe(2, control.Unverified)
	if got := settle(); got != installed {
		t.Fatalf("after a server restart the names were not sent again: %q", got)
	}
}

// What the API shows as serving is judged when it is asked.
func TestStatusKeepsTheTimeOfTheLastObservation(t *testing.T) {
	server, _ := openOwned(t)
	defer server.Close()
	at := time.Now().Add(-time.Hour).UTC().Truncate(time.Second)
	if err := server.appendObservation("controller", "", "base", "node is answering again", control.Evidence{
		Kind: control.EvidenceNodeReachable, Target: "base", ObservedAt: at,
	}); err != nil {
		t.Fatal(err)
	}
	if got := server.Status().ObservedAt; got.After(at.Add(time.Minute)) {
		t.Fatalf("status claims an observation at %s, the last was at %s", got, at)
	}
	if !server.View().Now().After(at.Add(30 * time.Minute)) {
		t.Fatal("the view is judged at an old moment")
	}
}
