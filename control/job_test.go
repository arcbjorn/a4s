package control

import (
	"errors"
	"fmt"
	"math/rand"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

// jobGoal asks for a run every hour, on the hour, that may be repeated once.
func jobGoal() Goal {
	goal := recoveryGoal(1, 0)
	goal.Workload.Name, goal.Workload.Port = "export", 0
	goal.Workload.Schedule = &Schedule{Cron: "0 * * * *", Deadline: Duration(20 * time.Minute), Retries: 1}
	return goal
}

// inOneContainer turns a job into the long form.
func inOneContainer(goal *Goal) {
	uid := 1000
	goal.Workload.Containers = []WorkloadContainer{{Name: "work", Image: goal.Workload.Image,
		User: &ContainerUser{UID: &uid, GID: &uid}, Requests: goal.Workload.Resources}}
	goal.Workload.Image, goal.Workload.Resources = "", Resources{}
}

// jobHarness runs a job on a fleet whose copies end only when a test says so.
type jobHarness struct {
	*lossHarness
	// exits says how a copy ends, by its id. One that is not listed runs on.
	exits map[string]int
	// once says the same about the next copy only.
	once map[string]int
}

func newJobHarness(t *testing.T, goal Goal) *jobHarness {
	t.Helper()
	h := &jobHarness{lossHarness: newLossHarness(t, goal, lossWorld()), exits: map[string]int{}, once: map[string]int{}}
	// Accepted at noon and half a minute, which leaves the noon run behind.
	h.advance(90 * time.Second)
	h.goal.AcceptedAt = h.clock
	h.executor.JobExit = func(allocation Allocation) (bool, int) {
		if code, ended := h.once[allocation.ID]; ended {
			delete(h.once, allocation.ID)
			return true, code
		}
		code, ended := h.exits[allocation.ID]
		return ended, code
	}
	return h
}

// until drives the goal up to a time of day.
func (h *jobHarness) until(t *testing.T, clock string) error {
	t.Helper()
	at, err := time.Parse("15:04", clock)
	if err != nil {
		t.Fatal(err)
	}
	end := time.Date(h.clock.Year(), h.clock.Month(), h.clock.Day(), at.Hour(), at.Minute(), 0, 0, time.UTC)
	if !end.After(h.clock) {
		t.Fatalf("%s has passed; it is %s", clock, h.clock)
	}
	return h.pass(t, end.Sub(h.clock))
}

func (h *jobHarness) latest() *JobRun { return h.world().Jobs["export"] }

func (h *jobHarness) must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatalf("%v\n%s", err, h.describe())
	}
}

func TestJobRunsOnceForEachSlot(t *testing.T) {
	h := newJobHarness(t, jobGoal())
	// Accepted after noon: the noon run is not made up for.
	h.must(t, h.until(t, "12:59"))
	if h.fleet.starts != 0 || h.latest() != nil {
		t.Fatalf("%d copies started before anything was due", h.fleet.starts)
	}
	h.must(t, h.until(t, "13:05"))
	h.want(t, "during the run", "a/export-0")
	if run := h.latest(); !run.Slot.Equal(at("2026-07-01T13:00:00Z")) || !run.Active(h.clock) {
		t.Fatalf("recorded %+v", run)
	}
	// It ends, is removed, and is not started again for this hour.
	h.exits["export-0"] = 0
	h.must(t, h.until(t, "13:59"))
	h.want(t, "after the run")
	if run := h.latest(); h.fleet.starts != 1 || !run.Done() || len(h.world().Allocations) != 0 {
		t.Fatalf("%d starts, run %+v, copies %v", h.fleet.starts, run, h.world().Allocations)
	}
	if used := h.world().Nodes["a"].Used; used != h.base.Nodes["a"].Used {
		t.Fatalf("the finished run still holds %+v", used)
	}
	h.must(t, h.until(t, "15:30"))
	if h.fleet.starts != 3 {
		t.Fatalf("%d starts after three runs were due", h.fleet.starts)
	}
	// A copy that ended by itself costs the services nothing.
	if spent := h.world().Disruptions; len(spent) != 0 {
		t.Fatalf("the disruption budget paid for %+v", spent)
	}
}

// A control plane that was away runs what it missed once, not once per slot.
func TestMissedRunsAreCaughtUpOnce(t *testing.T) {
	h := newJobHarness(t, jobGoal())
	h.exits["export-0"] = 0
	h.advance(5 * time.Hour)
	h.must(t, h.pass(t, 10*time.Minute))
	if run := h.latest(); h.fleet.starts != 1 || !run.Slot.Equal(at("2026-07-01T17:00:00Z")) {
		t.Fatalf("%d starts, the last for %v", h.fleet.starts, run.Slot)
	}
}

// Under "forbid" a slot that arrives during a run is skipped, not queued.
func TestForbidSkipsSlotsDuringARun(t *testing.T) {
	goal := jobGoal()
	goal.Workload.Schedule.Cron = "*/5 * * * *"
	h := newJobHarness(t, goal)
	h.must(t, h.until(t, "12:17"))
	h.exits["export-0"] = 0
	h.must(t, h.until(t, "12:19"))
	if run := h.latest(); h.fleet.starts != 1 || !run.Slot.Equal(at("2026-07-01T12:05:00Z")) {
		t.Fatalf("%d starts, the last for %v", h.fleet.starts, run.Slot)
	}
	h.must(t, h.until(t, "12:21"))
	if run := h.latest(); h.fleet.starts != 2 || !run.Slot.Equal(at("2026-07-01T12:20:00Z")) {
		t.Fatalf("%d starts, the last for %v", h.fleet.starts, run.Slot)
	}
}

func TestReplaceStartsTheDueRunInstead(t *testing.T) {
	goal := jobGoal()
	goal.Workload.Schedule.Cron = "*/5 * * * *"
	goal.Workload.Schedule.Concurrency = ConcurrencyReplace
	h := newJobHarness(t, goal)
	h.must(t, h.until(t, "12:09"))
	h.want(t, "during the first run", "a/export-0")
	h.must(t, h.until(t, "12:11"))
	h.want(t, "during the second run", "a/export-0")
	run := h.latest()
	if h.fleet.starts != 2 || !run.Slot.Equal(at("2026-07-01T12:10:00Z")) || run.Failed != 0 {
		t.Fatalf("%d starts, run %+v", h.fleet.starts, run)
	}
}

// Nothing about a goal or a node is worth throwing away half a job for.
func TestRunningJobIsLeftAlone(t *testing.T) {
	h := newJobHarness(t, jobGoal())
	h.must(t, h.until(t, "13:01"))
	h.goal.Workload.Image = strings.Replace(h.goal.Workload.Image, "sha256:0", "sha256:1", 1)
	h.goal.Workload.Schedule.Retries, h.goal.Workload.Schedule.Deadline = 0, Duration(5*time.Minute)
	h.observe(t, Evidence{Kind: EvidenceNodeCordoned, Target: "a", Observed: map[string]string{"reason": "maintenance"}})
	h.must(t, h.until(t, "13:15"))
	h.want(t, "after the goal and its node changed", "a/export-0")
	if h.fleet.starts != 1 {
		t.Fatalf("%d starts", h.fleet.starts)
	}
	// What the drain is waiting for can be read.
	if got := h.describe(); !strings.Contains(got, `stays on cordoned node "a": allocation "export-0" is still working`) {
		t.Fatalf("nothing explains the drain:\n%s", got)
	}
	// The kernel holds to it whoever asks.
	world := h.world().At(h.clock)
	for _, agent := range []Agent{RolloutAgent{}, RemediationAgent{}} {
		err := (Kernel{Policy: DefaultPolicy()}).Authorize(agent.Descriptor(), h.goal, world, Proposal{
			ID: "p", AgentID: agent.Descriptor().ID, GoalID: h.goal.ID, BasedOnRevision: world.Revision,
			Actions: retire(world.Allocations["export-0"]),
		})
		if err == nil || !strings.Contains(err.Error(), "still working on the run") {
			t.Fatalf("%s may stop a running job: %v", agent.Descriptor().ID, err)
		}
	}
	// The next run is the changed one, elsewhere.
	h.exits["export-0"] = 0
	h.must(t, h.until(t, "13:59"))
	delete(h.exits, "export-0")
	h.must(t, h.until(t, "14:01"))
	h.want(t, "for the next run", "b/export-0")
	if run := h.latest(); run.Image != h.goal.Workload.Image || run.Retries != 0 {
		t.Fatalf("the next run kept the old terms: %+v", run)
	}
}

func TestFailedJobIsRepeatedAsOftenAsItMay(t *testing.T) {
	h := newJobHarness(t, jobGoal())
	h.exits["export-0"] = 3
	err := h.until(t, "13:10")
	var failed *JobFailed
	if !errors.As(err, &failed) || !strings.Contains(err.Error(), "exited with code 3; 2 of 2 attempts failed") {
		t.Fatalf("a failed job ended as %v", err)
	}
	if h.fleet.starts != 2 {
		t.Fatalf("%d attempts, want the first and one retry", h.fleet.starts)
	}
	h.want(t, "after the last attempt")
	if err := h.until(t, "13:59"); !errors.As(err, &failed) || h.fleet.starts != 2 {
		t.Fatalf("a run that failed was repeated: %d starts, %v", h.fleet.starts, err)
	}
	got := (LogDiagnoser{}).Diagnose(h.goal.ID, h.engine.Events, h.world()).String()
	for _, want := range []string{"due at 2026-07-01T13:00:00Z failed", "exited with code 3", "log"} {
		if !strings.Contains(got, want) {
			t.Fatalf("the diagnosis does not mention %q:\n%s", want, got)
		}
	}
	// The next run starts afresh, and its success settles the goal.
	h.exits["export-0"] = 0
	h.must(t, h.until(t, "14:02"))
	if run := h.latest(); !run.Done() || run.Failed != 0 {
		t.Fatalf("recorded %+v", run)
	}
}

// Attempts are spaced out, so a job that fails at once does not spend all of
// them on one bad moment.
func TestRetryWaits(t *testing.T) {
	h := newJobHarness(t, jobGoal())
	h.advance(at("2026-07-01T13:00:00Z").Sub(h.clock))
	h.exits["export-0"] = 1
	err := h.engine.Run(h.goal, 12)
	var pacing Pacing
	if !errors.As(err, &pacing) || h.fleet.starts != 1 {
		t.Fatalf("%d starts, and the goal reports %v", h.fleet.starts, err)
	}
	h.exits["export-0"] = 0
	h.advance(BaseBackoff)
	h.must(t, h.engine.Run(h.goal, 12))
	if run := h.latest(); !run.Done() || run.Failed != 1 || h.fleet.starts != 2 {
		t.Fatalf("recorded %+v after %d starts", run, h.fleet.starts)
	}
}

func TestJobIsStoppedAtItsDeadline(t *testing.T) {
	h := newJobHarness(t, jobGoal())
	h.must(t, h.until(t, "13:19"))
	h.want(t, "before the deadline", "a/export-0")
	err := h.until(t, "13:22")
	if err == nil || !strings.Contains(err.Error(), "did not finish within 20m0s") {
		t.Fatalf("a job past its deadline ended as %v", err)
	}
	h.want(t, "after the deadline")
	if h.fleet.starts != 1 || len(h.world().Allocations) != 0 {
		t.Fatalf("%d starts, copies %v", h.fleet.starts, h.world().Allocations)
	}
	h.must(t, h.until(t, "14:01"))
	h.want(t, "for the next run", "a/export-0")
}

// Every copy of a parallel job has to succeed, and only the one that failed is
// repeated.
func TestParallelJobRepeatsOnlyWhatFailed(t *testing.T) {
	goal := jobGoal()
	goal.Workload.Replicas, goal.Workload.Schedule.Completions = 3, 3
	h := newJobHarness(t, goal)
	h.exits["export-0"], h.once["export-1"], h.exits["export-1"] = 0, 1, 0
	h.must(t, h.until(t, "13:04"))
	if run := h.latest(); h.fleet.starts != 4 || run.Failed != 1 || !run.Active(h.clock) {
		t.Fatalf("%d starts, run %+v", h.fleet.starts, run)
	}
	h.exits["export-2"] = 0
	h.must(t, h.until(t, "13:06"))
	run := h.latest()
	slices.Sort(run.Succeeded)
	if !run.Done() || !slices.Equal(run.Succeeded, []int{0, 1, 2}) || h.fleet.starts != 4 {
		t.Fatalf("%d starts, run %+v", h.fleet.starts, run)
	}
}

// Whether a job on a lost node finished cannot be known. It counts as a failed
// attempt, and what is left of it is removed when the node returns.
func TestJobOnALostNodeIsAFailedAttempt(t *testing.T) {
	for _, retries := range []int{0, 1} {
		t.Run(fmt.Sprintf("%d retries", retries), func(t *testing.T) {
			goal := jobGoal()
			goal.Workload.Schedule.Retries = retries
			h := newJobHarness(t, goal)
			h.must(t, h.until(t, "13:02"))
			h.want(t, "before the outage", "a/export-0")
			h.lose(t, "a")
			err := h.until(t, "13:12")
			if retries == 0 {
				if err == nil || !strings.Contains(err.Error(), `node "a" stopped answering; 1 of 1 attempts failed`) {
					t.Fatalf("a job that was lost ended as %v", err)
				}
				h.want(t, "without a retry", "a/export-0")
			} else {
				h.must(t, err)
				h.want(t, "with a retry", "a/export-0", "b/export-0")
			}
			h.restore(t, "a")
			_ = h.until(t, "13:14")
			if world := h.world(); len(world.Abandoned) != 0 || world.Nodes["a"].Cordoned {
				t.Fatalf("the returned node was not cleaned up: %v", world.Abandoned)
			}
			if copies := h.fleet.copies(); slices.Contains(copies, "a/export-0") || h.fleet.starts != 1+retries {
				t.Fatalf("running %v after %d starts", copies, h.fleet.starts)
			}
		})
	}
}

// A copy that was created and never started moves off a node being drained.
func TestUnstartedJobLeavesACordonedNode(t *testing.T) {
	h := newJobHarness(t, jobGoal())
	h.fleet.after[ActionAttachNetwork] = func() {
		if !h.world().Nodes["a"].Cordoned {
			h.observe(t, Evidence{Kind: EvidenceNodeCordoned, Target: "a", Observed: map[string]string{"reason": "maintenance"}})
		}
	}
	h.must(t, h.until(t, "13:02"))
	h.want(t, "after the cordon", "b/export-0")
	if run := h.latest(); run.Failed != 0 {
		t.Fatalf("moving it was counted as a failure: %+v", run)
	}
}

func TestServiceAndJobTradePlaces(t *testing.T) {
	job := jobGoal()
	service := recoveryGoal(3, 0)
	service.Workload.Name = "export"
	h := newJobHarness(t, service)
	h.must(t, h.until(t, "12:10"))
	h.want(t, "as a service", "a/export-0", "b/export-1", "c/export-2")
	// Nothing of a service is left waiting for the first run.
	job.AcceptedAt = h.clock
	h.goal = job
	h.must(t, h.until(t, "12:50"))
	h.want(t, "as a job that is not due")
	h.must(t, h.until(t, "13:01"))
	h.want(t, "as a job", "a/export-0")
	h.goal = service
	h.must(t, h.until(t, "13:20"))
	h.want(t, "as a service again", "a/export-0", "b/export-1", "c/export-2")
	for id, allocation := range h.world().Allocations {
		if !allocation.Slot.IsZero() {
			t.Fatalf("%s is still a copy of the job", id)
		}
	}
}

// The kernel works out for itself which run is due. What an agent says about it
// only has to match.
func TestKernelStartsOnlyWhatIsDue(t *testing.T) {
	goal := jobGoal()
	goal.AcceptedAt = at("2026-07-01T12:30:00Z")
	world := lossWorld()
	world.normalize()
	propose := func(world World, change func(*Action)) error {
		create := Action{
			ID: "create", Kind: ActionCreateAllocation, Target: "export-0", Workload: "export", Node: "a",
			Image: goal.Workload.Image, Resources: goal.Workload.Resources,
			Job: &JobTerms{Slot: at("2026-07-01T13:00:00Z"), Completions: 1, Retries: 1, Deadline: Duration(20 * time.Minute)},
		}
		change(&create)
		return (Kernel{Policy: DefaultPolicy()}).Authorize((PlacementAgent{}).Descriptor(), goal, world, Proposal{
			ID: "p", AgentID: "placement-agent", GoalID: goal.ID, BasedOnRevision: world.Revision, Actions: []Action{create},
		})
	}
	due := world.At(at("2026-07-01T13:00:30Z"))
	if err := propose(due, func(*Action) {}); err != nil {
		t.Fatalf("the due run was refused: %v", err)
	}
	for _, test := range []struct {
		name, want string
		change     func(*Action)
	}{
		{"as a service", "does not say for which run", func(a *Action) { a.Job = nil }},
		{"for another slot", "the one to start is due at 2026-07-01T13:00:00Z", func(a *Action) { a.Job.Slot = at("2026-07-01T12:00:00Z") }},
		{"with more retries", "the action is for the run", func(a *Action) { a.Job.Retries = 9 }},
		{"with more time", "the action is for the run", func(a *Action) { a.Job.Deadline *= 2 }},
	} {
		if err := propose(due, test.change); err == nil || !strings.Contains(err.Error(), test.want) {
			t.Errorf("a copy %s: %v", test.name, err)
		}
	}
	early := world.At(at("2026-07-01T12:59:59Z"))
	if err := propose(early, func(*Action) {}); err == nil || !strings.Contains(err.Error(), "no copy of job") {
		t.Errorf("a run that is not due yet: %v", err)
	}
	// Once it has run, it is not due again.
	ran := cloneWorld(due)
	ran.Jobs = map[string]*JobRun{"export": {
		JobTerms: goal.Workload.Schedule.terms(at("2026-07-01T13:00:00Z")), StartedAt: at("2026-07-01T13:00:01Z"),
		Succeeded: []int{0}, LastExit: at("2026-07-01T13:00:20Z"),
	}}
	if err := propose(ran, func(*Action) {}); err == nil || !strings.Contains(err.Error(), "no copy of job") {
		t.Errorf("a run that is done: %v", err)
	}
	goal.Workload.Schedule, goal.Workload.Port = nil, 8080
	if err := propose(due, func(a *Action) { a.Port = 8080 }); err == nil || !strings.Contains(err.Error(), "has no schedule") {
		t.Errorf("a service started as a job: %v", err)
	}
}

// A run that began goes on under the terms it began with, and one that is over
// stays over whatever the goal says next.
func TestFinishedRunIsNotReopenedByANewGoal(t *testing.T) {
	h := newJobHarness(t, jobGoal())
	h.exits["export-0"] = 0
	h.must(t, h.until(t, "13:05"))
	h.goal.Workload.Replicas, h.goal.Workload.Schedule.Completions = 2, 2
	h.must(t, h.until(t, "13:55"))
	if h.fleet.starts != 1 {
		t.Fatalf("a finished run was given %d more copies", h.fleet.starts-1)
	}
}

// Evidence alone has to lead to the same record of the run, or a restarted
// server would repeat it.
func TestJobRunSurvivesARestart(t *testing.T) {
	h := newJobHarness(t, jobGoal())
	h.once["export-0"], h.exits["export-0"] = 7, 0
	h.must(t, h.until(t, "13:10"))
	world := cloneWorld(h.base)
	for _, event := range h.engine.Events {
		if event.Evidence != nil {
			var err error
			if world, err = Project(world, *event.Evidence); err != nil {
				t.Fatal(err)
			}
		}
	}
	got, want := world.Jobs["export"], h.latest()
	if got == nil || fmt.Sprintf("%+v", *got) != fmt.Sprintf("%+v", *want) {
		t.Fatalf("history says %+v, and the server knew %+v", got, want)
	}
	if want.Failed != 1 || !want.Done() || !strings.Contains(want.Problem, "code 7") {
		t.Fatalf("recorded %+v", want)
	}
	if !slices.Contains(h.world().ProtectedImages(), h.goal.Workload.Image) {
		t.Fatal("the image of a job may be reclaimed between its runs")
	}
}

// What stands is the last version that was not withdrawn, since its schedule was
// first accepted.
func TestStandingGoalIsReadFromHistory(t *testing.T) {
	noon := at("2026-07-01T12:00:00Z")
	goal := jobGoal()
	changed := jobGoal()
	changed.Workload.Replicas, changed.Workload.Schedule.Completions = 2, 2
	submitted := Event{Type: EventGoalSubmitted, GoalID: goal.ID, Goal: &goal, At: noon}
	updated := Event{Type: EventGoalSubmitted, GoalID: goal.ID, Goal: &changed, At: noon.Add(time.Hour)}
	withdrawn := Event{Type: EventGoalWithdrawn, GoalID: goal.ID, At: noon.Add(2 * time.Hour)}
	again := Event{Type: EventGoalSubmitted, GoalID: goal.ID, Goal: &goal, At: noon.Add(3 * time.Hour)}
	other := Event{Type: EventGoalWithdrawn, GoalID: "other", At: noon.Add(4 * time.Hour)}

	got := StandingGoal([]Event{submitted, updated, other}, goal.ID)
	if got == nil || got.Workload.Replicas != 2 || !got.AcceptedAt.Equal(noon) {
		t.Fatalf("after an update: %+v", got)
	}
	if got := StandingGoal([]Event{submitted, updated, withdrawn}, goal.ID); got != nil {
		t.Fatalf("after a withdrawal: %+v", got)
	}
	got = StandingGoal([]Event{submitted, withdrawn, again}, goal.ID)
	if got == nil || !got.AcceptedAt.Equal(noon.Add(3*time.Hour)) {
		t.Fatalf("submitted again: %+v", got)
	}
}

// A plan is read by somebody who wonders why nothing happens.
func TestPlanSaysWhatAJobWaitsFor(t *testing.T) {
	goal := jobGoal()
	goal.AcceptedAt = at("2026-07-01T12:30:00Z")
	world := lossWorld()
	world.normalize()
	agents := []Agent{RemediationAgent{}, RolloutAgent{}, PlacementAgent{}, NetworkAgent{}}
	plan := DryRun(Kernel{Policy: DefaultPolicy()}, world.At(at("2026-07-01T12:40:00Z")), goal, agents...)
	if !plan.Achieved || !strings.Contains(plan.String(), "next run is due at 2026-07-01T13:00:00Z") {
		t.Fatalf("before the run:\n%s", plan)
	}
	world.Jobs = map[string]*JobRun{"export": {
		JobTerms:  JobTerms{Slot: at("2026-07-01T13:00:00Z"), Completions: 1, Deadline: Duration(time.Hour)},
		StartedAt: at("2026-07-01T13:00:01Z"), Failed: 1, Problem: "it exited with code 2", LastExit: at("2026-07-01T13:01:00Z"),
	}}
	plan = DryRun(Kernel{Policy: DefaultPolicy()}, world.At(at("2026-07-01T13:10:00Z")), goal, agents...)
	if text := plan.String(); plan.Achieved || !strings.Contains(text, "exited with code 2") || !strings.Contains(text, "14:00:00Z") {
		t.Fatalf("after a failed run:\n%s", text)
	}
}

// A node that says nothing about the run would treat the copy as a service.
func TestCreatedJobMustNameItsRun(t *testing.T) {
	action := Action{
		Kind: ActionCreateAllocation, Target: "export-0",
		Job: &JobTerms{Slot: at("2026-07-01T13:00:00Z"), Completions: 1, Deadline: Duration(time.Hour)},
	}
	evidence := Evidence{Kind: EvidenceAllocationCreated, Target: "export-0", Observed: map[string]string{}}
	if err := AdmitActionEvidence(action, evidence); err == nil {
		t.Fatal("a copy created as a service was accepted as a job")
	}
	ObserveLaunch(evidence.Observed, action)
	if err := AdmitActionEvidence(action, evidence); err != nil {
		t.Fatal(err)
	}
	action.Job = nil
	if err := AdmitActionEvidence(action, evidence); err == nil {
		t.Fatal("a service created as a job was accepted")
	}
}

// A job in a container runs when it is due, is repeated, and is judged by its end.
func TestJobInAContainer(t *testing.T) {
	goal := jobGoal()
	inOneContainer(&goal)
	h := newJobHarness(t, goal)
	h.once["export-0"], h.exits["export-0"] = 1, 0
	h.must(t, h.until(t, "13:10"))
	run := h.latest()
	if run == nil || run.Failed != 1 || !slices.Equal(run.Succeeded, []int{0}) || h.fleet.starts != 2 {
		t.Fatalf("%d starts, and the run is %+v", h.fleet.starts, run)
	}
	h.must(t, h.until(t, "14:05"))
	if run := h.latest(); run.Slot.Hour() != 14 || run.Failed != 0 || h.fleet.starts != 3 {
		t.Fatalf("%d starts, and the next run is %+v", h.fleet.starts, run)
	}
	if len(h.world().Allocations) != 0 {
		t.Fatalf("a copy stayed behind: %s", h.describe())
	}
}

func TestJobValidation(t *testing.T) {
	for _, test := range []struct {
		name, want string
		change     func(*Goal)
	}{
		{"valid", "", func(*Goal) {}},
		{"with a route", "cannot have a route", func(g *Goal) { g.Route = &RouteSpec{Host: "a.example", Port: 80, Exposure: "tailnet"} }},
		{"with idle replicas", "must be equal", func(g *Goal) { g.Workload.Replicas = 3 }},
		{"with too few replicas", "must be equal", func(g *Goal) { g.Workload.Schedule.Completions = 3 }},
		{"in a container", "", func(g *Goal) { inOneContainer(g) }},
		{"in two containers", "one container", func(g *Goal) {
			inOneContainer(g)
			second := g.Workload.Containers[0]
			second.Name = "second"
			g.Workload.Containers = append(g.Workload.Containers, second)
		}},
		{"with a step before it", "one container", func(g *Goal) {
			inOneContainer(g)
			step := g.Workload.Containers[0]
			step.Name = "before"
			g.Workload.Init = []InitStep{{WorkloadContainer: step}}
		}},
		{"that is asked how it is", "how it ends", func(g *Goal) {
			inOneContainer(g)
			g.Workload.Containers[0].Ready = &ProbeSpec{Kind: ProbeProcess}
		}},
		{"with the run's name", "is set by a4s", func(g *Goal) {
			inOneContainer(g)
			g.Workload.Containers[0].Env = []ContainerEnv{{Name: GenerationVariable, Value: "x"}}
		}},
		{"that overlaps itself", "not supported", func(g *Goal) { g.Workload.Schedule.Concurrency = ConcurrencyAllow }},
	} {
		scenario := Scenario{Goal: jobGoal(), World: lossWorld()}
		test.change(&scenario.Goal)
		err := scenario.NormalizeAndValidate()
		if test.want == "" && err != nil || test.want != "" && (err == nil || !strings.Contains(err.Error(), test.want)) {
			t.Errorf("a job %s: %v", test.name, err)
		}
	}
}

// Random outages, cordons and changed goals around a job, with answers lost on
// the way and the server restarted from its history. A run never makes more
// attempts than it may, and once the trouble is over the next run succeeds.
func TestRandomOutagesAroundAJob(t *testing.T) {
	seeds, runs := int64(40), 0
	for seed := range seeds {
		random := rand.New(rand.NewSource(seed))
		goal := jobGoal()
		goal.Workload.Schedule.Cron = "*/10 * * * *"
		shape := func() {
			goal.Workload.Replicas = 1 + random.Intn(2)
			goal.Workload.Schedule.Completions = goal.Workload.Replicas
			goal.Workload.Schedule.Retries = random.Intn(3)
			goal.Workload.Schedule.Deadline = Duration(time.Duration(2+random.Intn(20)) * time.Minute)
			goal.Workload.Schedule.Concurrency = []ConcurrencyPolicy{ConcurrencyForbid, ConcurrencyReplace}[random.Intn(2)]
		}
		shape()
		h := newJobHarness(t, goal)
		h.goal = goal.AcceptedAfter(nil, h.clock)
		unreliable := &losingAnswers{fleet: h.fleet, random: random, lose: seed%2 == 0}
		h.engine.Executor = unreliable
		calm := false
		exits := func(Allocation) (bool, int) {
			if calm {
				return true, 0
			}
			return random.Intn(6) == 0, random.Intn(2)
		}
		h.executor.JobExit = exits

		tick := func(d time.Duration) {
			for end := h.clock.Add(d); h.clock.Before(end); {
				h.advance(20 * time.Second)
				_ = h.engine.Run(h.goal, 12)
				checkCopies(t, seed, h.lossHarness)
			}
		}
		cordoned := map[string]bool{}
		for range 25 {
			node := string(rune('a' + random.Intn(3)))
			switch random.Intn(5) {
			case 0:
				if !h.fleet.down[node] {
					h.lose(t, node)
				}
			case 1:
				if h.fleet.down[node] {
					h.restore(t, node)
				}
			case 2:
				shape()
				h.goal = goal.AcceptedAfter(&h.goal, h.clock)
			case 3:
				kind := EvidenceNodeCordoned
				if cordoned[node] {
					kind = EvidenceNodeUncordoned
				}
				cordoned[node] = !cordoned[node]
				h.observe(t, Evidence{Kind: kind, Target: node, Observed: map[string]string{"node": node}})
			case 4:
				projector, err := NewDurableProjector(h.base, evidenceSource(h.engine.Events))
				if err != nil {
					t.Fatalf("seed %d: %v", seed, err)
				}
				replayed, live := projector.World(), h.world()
				if !reflect.DeepEqual(replayed.Jobs, live.Jobs) || !reflect.DeepEqual(replayed.Allocations, live.Allocations) {
					t.Fatalf("seed %d: replay does not rebuild the run:\n%+v\n%+v", seed, replayed.Jobs["export"], live.Jobs["export"])
				}
				h.executor.world = replayed
			}
			tick(time.Duration(random.Intn(8)) * time.Minute)
		}
		runs += checkAttempts(t, seed, h)

		calm, unreliable.lose = true, false
		for node := range h.base.Nodes {
			if h.fleet.down[node] {
				h.restore(t, node)
			}
			if cordoned[node] {
				h.observe(t, Evidence{Kind: EvidenceNodeUncordoned, Target: node})
			}
		}
		tick(40 * time.Minute)
		if err := h.engine.Run(h.goal, 12); err != nil {
			t.Fatalf("seed %d: the job did not recover: %v\n%s", seed, err, h.describe())
		}
		run, world := h.latest(), h.world()
		if !run.Done() || h.clock.Sub(run.Slot) > 11*time.Minute || run.Slot.Before(h.goal.AcceptedAt.Truncate(time.Minute)) {
			t.Fatalf("seed %d: at %s the latest run is %+v", seed, h.clock, run)
		}
		if len(world.Abandoned) != 0 || len(world.Allocations) != 0 || len(h.fleet.running) != 0 {
			t.Fatalf("seed %d: left behind %v, %d abandoned\n%s", seed, h.fleet.copies(), len(world.Abandoned), h.describe())
		}
	}
	if runs < 3*int(seeds) {
		t.Fatalf("only %d runs, so little was tried", runs)
	}
}

// checkAttempts reads from history how many copies each run started, and holds
// that against the terms it was started under. It returns the number of runs.
func checkAttempts(t *testing.T, seed int64, h *jobHarness) int {
	t.Helper()
	allowed, started := map[string]int{}, map[string]int{}
	slot := map[string]string{}
	latest := ""
	for _, event := range h.engine.Events {
		evidence := event.Evidence
		if evidence == nil {
			continue
		}
		switch evidence.Kind {
		case EvidenceAllocationCreated:
			at := evidence.Observed["slot"]
			if at < latest {
				t.Fatalf("seed %d: the run of %s began after that of %s", seed, at, latest)
			}
			latest, slot[evidence.Target] = at, at
			if allowed[at] == 0 {
				allowed[at] = observedInt(*evidence, "completions") + observedInt(*evidence, "retries")
			}
		case EvidenceAllocationRunning:
			at := slot[evidence.Target]
			if started[at]++; started[at] > allowed[at] {
				t.Fatalf("seed %d: the run of %s started %d copies and may start %d", seed, at, started[at], allowed[at])
			}
		}
	}
	return len(started)
}

// A job that failed and then finds no node has a new problem, and the old one
// must not hide it.
func TestFailedRunDoesNotHideWhyTheNextCannotStart(t *testing.T) {
	h := newJobHarness(t, jobGoal())
	h.exits["export-0"] = 3
	if err := h.until(t, "13:30"); err == nil || !strings.Contains(err.Error(), "exited with code 3") {
		t.Fatalf("got %v", err)
	}
	for node := range h.base.Nodes {
		h.observe(t, Evidence{Kind: EvidenceNodeCordoned, Target: node, Observed: map[string]string{"reason": "maintenance"}})
	}
	err := h.until(t, "14:05")
	got := (LogDiagnoser{}).Diagnose(h.goal.ID, h.engine.Events, h.world()).String()
	if err == nil || strings.Contains(err.Error(), "exited") || !strings.Contains(got, "no healthy node") {
		t.Fatalf("reports %v\n%s", err, got)
	}
}
