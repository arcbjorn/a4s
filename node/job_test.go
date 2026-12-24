package node

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/arcbjorn/a4s/control"
)

var jobTerms = &control.JobTerms{
	Slot: time.Date(2026, 7, 1, 13, 0, 0, 0, time.UTC), Completions: 1, Deadline: control.Duration(time.Hour),
}

// jobNode has one copy of a job, created and connected.
func jobNode(t *testing.T) *launchNode {
	t.Helper()
	n := newLaunchNode(t)
	for _, action := range []control.Action{
		{Kind: control.ActionCreateAllocation, Workload: "web", Image: testImage, Job: jobTerms,
			Resources: control.Resources{CPUMillis: 100, MemoryMB: 128}},
		{Kind: control.ActionAttachNetwork, Workload: "web"},
	} {
		if err := n.dispatch(action); err != nil {
			t.Fatalf("%s: %v", action.Kind, err)
		}
	}
	return n
}

// outcome is what a server that asks is told.
func (n *launchNode) outcome() (bool, map[string]string) {
	n.t.Helper()
	finished, observed, err := n.dispatcher.Observer.ObserveReadiness(control.ProbeTarget{Allocation: "web-0", Kind: control.ProbeJob})
	if err != nil {
		n.t.Fatal(err)
	}
	return finished, observed
}

func (n *launchNode) exit(code uint32) time.Time {
	at := time.Now().UTC().Add(-time.Minute)
	n.backend.states["web-0"] = BackendState{Exists: true, Exited: true, ExitCode: code, ExitedAt: at}
	return at
}

func TestJobIsNotRestartedWhenItEnds(t *testing.T) {
	n := jobNode(t)
	if finished, _ := n.outcome(); finished {
		t.Fatal("a job that has not started was reported finished")
	}
	if err := n.dispatch(startWeb); err != nil {
		t.Fatal(err)
	}
	if n.backend.created.Namespace == "" {
		t.Fatal("the job has no network")
	}
	if finished, _ := n.outcome(); finished || len(n.reconcile()) != 0 {
		t.Fatal("a running job was reported finished")
	}
	at := n.exit(3)
	reported := n.reconcile()
	if len(reported) != 1 || reported[0].Kind != control.EvidenceJobObserved || reported[0].Observed["exit_code"] != "3" {
		t.Fatalf("the node noted %+v", reported)
	}
	for range 3 {
		if again := n.reconcile(); len(again) != 0 {
			t.Fatalf("the end of the job was noted twice: %+v", again)
		}
	}
	if n.backend.starts != 1 {
		t.Fatalf("%d starts", n.backend.starts)
	}
	// The runtime forgets the exit code with the reboot, and the node does not.
	n.reboot()
	n.backend.states["web-0"] = BackendState{Exists: true}
	finished, observed := n.outcome()
	if !finished || observed["exit_code"] != "3" || observed["finished_at"] != at.Format(time.RFC3339Nano) {
		t.Fatalf("after a reboot the job was reported as %t %v", finished, observed)
	}
	if len(n.reconcile()) != 0 || n.backend.starts != 1 {
		t.Fatal("the reboot started the job again")
	}
}

// A reboot in the middle of a job leaves no exit code. The attempt is over, and
// whether to make another is not for the node to say.
func TestJobCutShortByARebootIsReported(t *testing.T) {
	n := jobNode(t)
	if err := n.dispatch(startWeb); err != nil {
		t.Fatal(err)
	}
	n.reboot()
	finished, observed := n.outcome()
	if _, known := observed["exit_code"]; !finished || known || !strings.Contains(observed["reason"], "restart of the node") {
		t.Fatalf("reported %t %v", finished, observed)
	}
	if n.reconcile(); n.backend.starts != 1 {
		t.Fatalf("%d starts", n.backend.starts)
	}
}

// failingStart is a runtime whose start fails, with or without a process.
type failingStart struct {
	*launchNode
	leaves BackendState
}

func (f failingStart) Launch(context.Context, DesiredAllocation) (control.Evidence, error) {
	f.backend.states["web-0"] = f.leaves
	return control.Evidence{}, errors.New("the runtime did not answer")
}

// The process of a job is started at most once, whatever is lost on the way.
func TestJobIsStartedAtMostOnce(t *testing.T) {
	for _, test := range []struct {
		name    string
		happens func(*launchNode)
		starts  int
	}{
		{"the answer was lost", func(n *launchNode) {
			if err := n.dispatch(startWeb); err != nil {
				n.t.Fatal(err)
			}
			n.restart()
		}, 1},
		{"the node process ended during the start", func(n *launchNode) {
			if err := n.desired.SetLaunched("web-0", true); err != nil {
				n.t.Fatal(err)
			}
			n.restart()
		}, 0},
		{"the start failed after the process began", func(n *launchNode) {
			_, err := n.dispatcher.Jobs.Start(context.Background(), failingStart{n, BackendState{Exists: true, Running: true}}, "web-0")
			if err == nil {
				n.t.Fatal("the failure was hidden")
			}
		}, 0},
		{"the job was over before the start was answered", func(n *launchNode) {
			_, _ = n.dispatcher.Jobs.Start(context.Background(), failingStart{n, BackendState{Exists: true, Exited: true}}, "web-0")
		}, 0},
		// Nothing ran, so nothing speaks against another attempt.
		{"the start failed before there was a process", func(n *launchNode) {
			_, _ = n.dispatcher.Jobs.Start(context.Background(), failingStart{n, BackendState{Exists: true}}, "web-0")
			if finished, _ := n.outcome(); finished {
				n.t.Fatal("a job that never started was reported finished")
			}
		}, 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			n := jobNode(t)
			test.happens(n)
			if err := n.dispatch(startWeb); err != nil {
				t.Fatal(err)
			}
			n.reconcile()
			if n.backend.starts != test.starts {
				t.Fatalf("%d starts, want %d", n.backend.starts, test.starts)
			}
		})
	}
}

// slowStart lets a test look at a job in the middle of its start.
type slowStart struct {
	*launchNode
	during func()
}

func (s slowStart) Launch(ctx context.Context, entry DesiredAllocation) (control.Evidence, error) {
	s.during()
	return s.runtime.Launch(ctx, entry)
}

func TestJobBeingStartedHasNotFinished(t *testing.T) {
	n := jobNode(t)
	looked := false
	_, err := n.dispatcher.Jobs.Start(context.Background(), slowStart{n, func() {
		done := make(chan struct{})
		go func() {
			defer close(done)
			if exit, found, err := n.dispatcher.Jobs.Settle(context.Background(), "web-0"); exit != nil || found || err != nil {
				t.Errorf("a job being started was settled: %+v %t %v", exit, found, err)
			}
		}()
		<-done
		looked = true
	}}, "web-0")
	if err != nil || !looked {
		t.Fatal(looked, err)
	}
	if entry, _ := n.desired.Get("web-0"); entry.Exit != nil {
		t.Fatalf("recorded %+v", entry.Exit)
	}
}

// Without the part that knows jobs, a node would keep one running for ever.
func TestNodeWithoutJobsRefusesOne(t *testing.T) {
	n := newLaunchNode(t)
	n.dispatcher.Jobs = nil
	err := n.dispatch(control.Action{Kind: control.ActionCreateAllocation, Workload: "web", Image: testImage, Job: jobTerms})
	if err == nil || !strings.Contains(err.Error(), "cannot run jobs") {
		t.Fatalf("got %v", err)
	}
	if len(n.desired.List()) != 0 {
		t.Fatal("the refused job was recorded")
	}
}

func jobAcceptanceGoal() control.Goal {
	goal := acceptanceGoal()
	goal.Route, goal.Workload.Port = nil, 0
	// Due once a year, so no second run is due while the test runs.
	goal.Workload.Schedule = &control.Schedule{Cron: "0 0 1 1 *", Deadline: control.Duration(time.Hour)}
	goal.AcceptedAt = time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	return goal
}

// The whole way: the server plans, signs, and asks; the node starts, measures,
// and attests; and the outcome is in the history the server restarts from.
func TestAcceptanceJobRunsOnce(t *testing.T) {
	for _, code := range []uint32{0, 4} {
		rig := newAcceptanceRig(t)
		defer rig.stop()
		goal := jobAcceptanceGoal()
		if err := rig.engine.Run(goal, 8); err != nil {
			t.Fatal(err)
		}
		if rig.backend.starts != 1 || !rig.backend.states["web-0"].Running {
			t.Fatalf("%d starts, state %+v", rig.backend.starts, rig.backend.states["web-0"])
		}
		rig.backend.states["web-0"] = BackendState{Exists: true, Exited: true, ExitCode: code, ExitedAt: time.Now()}
		var failed *control.JobFailed
		for range 2 {
			if err := rig.engine.Run(goal, 8); errors.As(err, &failed) != (code != 0) || code == 0 && err != nil {
				t.Fatalf("a job that exited with %d ended as %v", code, err)
			}
		}
		if rig.backend.starts != 1 {
			t.Fatalf("a job that exited with %d was started %d times", code, rig.backend.starts)
		}
		run := rig.projector.World().Jobs["web"]
		if run == nil || run.Done() != (code == 0) || (run.Failed == 1) != (code != 0) {
			t.Fatalf("the server recorded %+v", run)
		}
		if len(rig.projector.World().Allocations) != 0 || len(rig.desired.List()) != 0 {
			t.Fatal("the copy that ended was not removed")
		}
	}
}
