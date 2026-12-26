package node

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/arcbjorn/a4s/control"
)

type stepNode struct {
	t       *testing.T
	path    string
	backend *groupBackend
	steps   *InitSteps
	entry   DesiredAllocation
	now     time.Time
}

func newStepNode(t *testing.T) *stepNode {
	t.Helper()
	runtime, backend, entry := groupRuntime(t)
	entry.Running = false
	desired, err := OpenDesiredState(filepath.Join(t.TempDir(), "desired.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if err := desired.Record(entry); err != nil {
		t.Fatal(err)
	}
	runtime.Record = desired.Get
	n := &stepNode{t: t, path: filepath.Join(t.TempDir(), "journal.jsonl"), backend: backend, entry: entry, now: time.Now().UTC()}
	n.steps = &InitSteps{Runtime: runtime, Desired: desired, Now: func() time.Time { return n.now }}
	n.restart()
	return n
}

// restart is another process with the same disk.
func (n *stepNode) restart() {
	n.t.Helper()
	journal, err := OpenStepJournal(n.path)
	if err != nil {
		n.t.Fatal(err)
	}
	n.steps.Journal = journal
}

func (n *stepNode) start(attempt int) error {
	_, err := n.steps.Start(context.Background(), n.entry, control.InitAttempt{Step: "migrate", Attempt: attempt})
	return err
}

func (n *stepNode) state(attempt int) (control.InitPhase, map[string]string) {
	n.t.Helper()
	_, observed, err := n.steps.ObserveReadiness(control.ProbeTarget{
		Allocation: "app-0", Kind: control.ProbeInit, Init: &control.InitAttempt{Step: "migrate", Attempt: attempt},
	})
	if err != nil {
		n.t.Fatal(err)
	}
	return control.InitPhase(observed["state"]), observed
}

func (n *stepNode) expect(attempt int, want control.InitPhase) {
	n.t.Helper()
	if got, observed := n.state(attempt); got != want {
		n.t.Fatalf("attempt %d is %s, want %s: %v", attempt, got, want, observed)
	}
}

func TestStepRunsOnceAndIsReported(t *testing.T) {
	n := newStepNode(t)
	n.expect(1, control.InitWaiting)
	if err := n.start(1); err != nil {
		t.Fatal(err)
	}
	n.expect(1, control.InitRunning)
	// The server lost the answer and asks again, also of a node that was restarted.
	n.restart()
	if err := n.start(1); err != nil {
		t.Fatal(err)
	}
	if len(n.backend.started) != 1 {
		t.Fatalf("the step ran %d times", len(n.backend.started))
	}
	n.backend.ends("app-0.migrate", 0)
	n.expect(1, control.InitSucceeded)
	n.restart()
	n.expect(1, control.InitSucceeded)
	if _, observed := n.state(1); observed["uid"] != "al-1" || observed["exit_code"] != "0" {
		t.Fatalf("reported %v", observed)
	}
}

// However it is interrupted, the process of an attempt exists at most once.
func TestStepIsNeverRepeatedAfterAnInterruption(t *testing.T) {
	record := StepRecord{UID: "al-1", Allocation: "app-0", Step: "migrate", Attempt: 1, At: time.Now()}
	for name, test := range map[string]struct {
		state StepState
		left  BackendState
		want  control.InitPhase
	}{
		"before the container was made":  {stepStarting, BackendState{}, control.InitUnknown},
		"before the process was started": {stepStarting, BackendState{Exists: true}, control.InitUnknown},
		"right after it was started":     {stepStarting, BackendState{Exists: true, Running: true}, control.InitRunning},
		"after it had ended well":        {stepStarting, BackendState{Exists: true, Exited: true}, control.InitSucceeded},
		"after it had failed":            {stepStarted, BackendState{Exists: true, Exited: true, ExitCode: 4}, control.InitFailed},
		"by a restart of the machine":    {stepStarted, BackendState{Exists: true}, control.InitUnknown},
	} {
		t.Run(name, func(t *testing.T) {
			n := newStepNode(t)
			record := record
			record.State = test.state
			if err := n.steps.Journal.Put(record); err != nil {
				t.Fatal(err)
			}
			n.backend.states["app-0.migrate"] = test.left
			n.restart()
			if err := n.start(1); err != nil {
				t.Fatal(err)
			}
			if len(n.backend.started) != 0 {
				t.Fatal("the step was started again")
			}
			n.expect(1, test.want)
		})
	}
}

// A start that failed before there was a process is no attempt.
func TestStepThatCouldNotStartMayBeTriedAgain(t *testing.T) {
	n := newStepNode(t)
	n.backend.refuse = "app-0.migrate"
	if err := n.start(1); err == nil || !strings.Contains(err.Error(), "no such program") {
		t.Fatalf("got %v", err)
	}
	n.expect(1, control.InitWaiting)
	n.backend.refuse = ""
	if err := n.start(1); err != nil {
		t.Fatal(err)
	}
	n.expect(1, control.InitRunning)
}

// The exit code of the attempt before must not be taken for that of the next one.
func TestNextAttemptStartsFromNothing(t *testing.T) {
	n := newStepNode(t)
	if err := n.start(1); err != nil {
		t.Fatal(err)
	}
	n.backend.ends("app-0.migrate", 9)
	n.expect(1, control.InitFailed)
	if err := n.start(2); err != nil {
		t.Fatal(err)
	}
	n.expect(2, control.InitRunning)
	n.expect(1, control.InitFailed)
}

// The supervisor ends a step that takes too long, also while the server is away. A look
// at the step does not.
func TestStepIsEndedInTime(t *testing.T) {
	n := newStepNode(t)
	if err := n.start(1); err != nil {
		t.Fatal(err)
	}
	n.now = n.now.Add(59 * time.Second)
	if err := n.steps.Settle(context.Background()); err != nil {
		t.Fatal(err)
	}
	n.expect(1, control.InitRunning)
	n.now = n.now.Add(2 * time.Second)
	n.expect(1, control.InitRunning)
	if err := n.steps.Settle(context.Background()); err != nil {
		t.Fatal(err)
	}
	n.expect(1, control.InitFailed)
	if _, observed := n.state(1); !strings.Contains(observed["reason"], "1m0s") {
		t.Fatalf("the reason is %q", observed["reason"])
	}
}

func TestJournalForgetsWithTheCopy(t *testing.T) {
	n := newStepNode(t)
	if err := n.start(1); err != nil {
		t.Fatal(err)
	}
	if err := n.steps.Journal.Forget("app-0"); err != nil {
		t.Fatal(err)
	}
	n.restart()
	if _, known := n.steps.Journal.Get("al-1", "migrate", 1); known {
		t.Fatal("the attempt outlived its copy")
	}
}

func TestDamagedJournalIsNotStartedWith(t *testing.T) {
	path := filepath.Join(t.TempDir(), "journal.jsonl")
	for _, content := range []string{"{", `{"uid":"al-1"}`} {
		if err := writeAtomic(path, []byte(content+"\n")); err != nil {
			t.Fatal(err)
		}
		if _, err := OpenStepJournal(path); err == nil {
			t.Errorf("%s was read as a journal", content)
		}
	}
}

// A server that was restored from a backup takes the copy over that runs, and then asks for
// its steps, which it does not know to be over. Running them would migrate a second time,
// beside the application.
func TestStepsOfARunningCopyAreOver(t *testing.T) {
	n := newStepNode(t)
	n.entry.Running = true
	if err := n.steps.Desired.Record(n.entry); err != nil {
		t.Fatal(err)
	}
	if err := n.start(1); err != nil {
		t.Fatal(err)
	}
	if len(n.backend.started) != 0 {
		t.Fatalf("started %v", n.backend.started)
	}
	n.expect(1, control.InitSucceeded)
}

// A server whose history was restored makes a copy that it does not know in the slot of one
// that was at its steps. Whatever became of a step there, it is not made a second time.
func TestStepOfAnUnknownCopyIsNotRepeated(t *testing.T) {
	for name, test := range map[string]struct {
		ends func(*stepNode)
		want control.InitPhase
	}{
		"while it runs":      {func(*stepNode) {}, control.InitRunning},
		"when it is over":    {func(n *stepNode) { n.backend.ends("app-0.migrate", 0) }, control.InitSucceeded},
		"when it had failed": {func(n *stepNode) { n.backend.ends("app-0.migrate", 3) }, control.InitFailed},
	} {
		n := newStepNode(t)
		if err := n.start(1); err != nil {
			t.Fatal(err)
		}
		test.ends(n)
		if err := n.steps.Settle(context.Background()); err != nil {
			t.Fatal(err)
		}
		n.entry.UID = "al-2"
		if err := n.steps.Desired.Record(n.entry); err != nil {
			t.Fatal(err)
		}
		if err := n.start(1); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if len(n.backend.started) != 1 {
			t.Fatalf("%s: the step ran %d times", name, len(n.backend.started))
		}
		n.expect(1, test.want)
		if _, known := n.steps.Journal.Get("al-1", "migrate", 1); known {
			t.Errorf("%s: the copy before still has the attempt", name)
		}
	}
}

// Another step under the same name is another step, and waits until the first is over.
func TestAnotherStepWaitsForTheOneOfAnUnknownCopy(t *testing.T) {
	n := newStepNode(t)
	if err := n.start(1); err != nil {
		t.Fatal(err)
	}
	n.entry = n.entry.clone()
	n.entry.UID = "al-2"
	n.entry.Group.Init[0].Args = []string{"--other"}
	if err := n.steps.Desired.Record(n.entry); err != nil {
		t.Fatal(err)
	}
	if err := n.start(1); err == nil || !strings.Contains(err.Error(), "still at work") {
		t.Fatalf("two steps at once: %v", err)
	}
	n.backend.ends("app-0.migrate", 0)
	if err := n.steps.Settle(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := n.start(1); err != nil || len(n.backend.started) != 2 {
		t.Fatalf("started %d times, %v", len(n.backend.started), err)
	}
}

// The copy of a job is the one of its run, for a server that does not know it as well.
func TestJobCopyIsTakenOverForItsRun(t *testing.T) {
	n := newLaunchNode(t)
	create := control.Action{Kind: control.ActionCreateAllocation, Workload: "web", Image: testImage, Job: jobTerms,
		Resources: control.Resources{CPUMillis: 100, MemoryMB: 128}, UID: "al-1"}
	start := startWeb
	start.UID = "al-1"
	for _, action := range []control.Action{create, {Kind: control.ActionAttachNetwork, Workload: "web", UID: "al-1"}, start} {
		if err := n.dispatch(action); err != nil {
			t.Fatalf("%s: %v", action.Kind, err)
		}
	}
	n.exit(0)
	if finished, _ := n.outcome(); !finished {
		t.Fatal("the run has not ended")
	}
	starts := n.backend.starts
	create.UID, start.UID = "al-2", "al-2"
	for _, action := range []control.Action{create, start} {
		if err := n.dispatch(action); err != nil {
			t.Fatalf("%s: %v", action.Kind, err)
		}
	}
	if entry, _ := n.desired.Get("web-0"); entry.UID != "al-2" || entry.Exit == nil || n.backend.starts != starts {
		t.Fatalf("the run was made again: %+v", entry)
	}
}

// The copy of a job did the work of one run. It is not taken for the copy of another one.
func TestJobCopyIsNotTakenForAnotherRun(t *testing.T) {
	n := newLaunchNode(t)
	create := control.Action{Kind: control.ActionCreateAllocation, Workload: "web", Image: testImage, Job: jobTerms,
		Resources: control.Resources{CPUMillis: 100, MemoryMB: 128}, UID: "al-1"}
	start := startWeb
	start.UID = "al-1"
	for _, action := range []control.Action{create, {Kind: control.ActionAttachNetwork, Workload: "web", UID: "al-1"}, start} {
		if err := n.dispatch(action); err != nil {
			t.Fatalf("%s: %v", action.Kind, err)
		}
	}
	next := *jobTerms
	next.Slot = next.Slot.Add(24 * time.Hour)
	create.UID, create.Job = "al-2", &next
	if err := n.dispatch(create); err == nil || !strings.Contains(err.Error(), "may still be running") {
		t.Fatalf("while the other run may be going on: %v", err)
	}
	n.exit(0)
	if finished, _ := n.outcome(); !finished {
		t.Fatal("the run has not ended")
	}
	if err := n.dispatch(create); err != nil {
		t.Fatal(err)
	}
	if entry, _ := n.desired.Get("web-0"); entry.UID != "al-2" || entry.Launched || entry.Exit != nil {
		t.Fatalf("the new copy begins as %+v", entry)
	}
}

// The id in an action is that of a slot. The node goes by the copy that is in it.
func TestNodeRefusesActionsForAnotherCopy(t *testing.T) {
	n := newLaunchNode(t)
	create := control.Action{Kind: control.ActionCreateAllocation, Workload: "web", Image: testImage, Port: 8080,
		Resources: control.Resources{CPUMillis: 100, MemoryMB: 128}, UID: "al-1"}
	network := control.Action{Kind: control.ActionAttachNetwork, Workload: "web", Port: 8080, UID: "al-1"}
	start, late := startWeb, startWeb
	start.UID, late.UID = "al-1", "al-0"
	for _, action := range []control.Action{create, network, start} {
		if err := n.dispatch(action); err != nil {
			t.Fatalf("%s: %v", action.Kind, err)
		}
	}
	if err := n.dispatch(late); err == nil || !strings.Contains(err.Error(), "this node has copy al-1") {
		t.Fatalf("a start for the copy before: %v", err)
	}
	// Taking away a copy that is gone is done already, and leaves the one that is there.
	for _, kind := range []control.ActionKind{control.ActionStopAllocation, control.ActionDetachVolume, control.ActionDeleteAllocation} {
		if err := n.dispatch(control.Action{Kind: kind, Workload: "web", UID: "al-0", Volume: &control.VolumeRef{Name: "data"}}); err != nil {
			t.Fatalf("%s of a copy that is gone: %v", kind, err)
		}
		if entry, known := n.desired.Get("web-0"); !known || !entry.Running || entry.UID != "al-1" || !n.backend.states["web-0"].Running {
			t.Fatalf("%s of the copy before reached the one that is there: %+v", kind, entry)
		}
	}

	// A server whose history was restored asks for the same thing under another uid.
	starts := n.backend.starts
	create.UID = "al-2"
	if err := n.dispatch(create); err != nil {
		t.Fatal(err)
	}
	entry, _ := n.desired.Get("web-0")
	if entry.UID != "al-2" || !entry.Running || entry.Address == "" || n.backend.starts != starts {
		t.Fatalf("the running copy was not taken over as it is: %+v", entry)
	}
	// And one that asks for something else gets room for it.
	create.UID, create.Resources.MemoryMB = "al-3", 256
	if err := n.dispatch(create); err == nil {
		if entry, _ := n.desired.Get("web-0"); entry.UID != "al-3" || entry.Running {
			t.Fatalf("the slot holds %+v", entry)
		}
	}
}
