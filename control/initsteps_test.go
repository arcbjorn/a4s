package control

import (
	"errors"
	"strings"
	"testing"
	"time"
)

// stepHarness drives the example with containers and lets a test decide how each attempt at
// a step ends. It counts the attempts that reach the node.
type stepHarness struct {
	t      *testing.T
	goal   Goal
	engine *Engine
	memory *MemoryExecutor
	// started counts what the node was told to run, by step.
	started map[string]int
	// fail makes sending the next start of this step fail, as if the answer were lost.
	fail string
}

func (h *stepHarness) Execute(action Action) (Evidence, error) {
	if action.Kind == ActionStartInit {
		if h.fail == action.Init.Step {
			h.fail = ""
			return Evidence{}, errors.New("the connection broke")
		}
		h.started[action.Init.Step]++
	}
	return h.memory.Execute(action)
}

func newStepHarness(t *testing.T) *stepHarness {
	t.Helper()
	scenario := groupScenario(t)
	if err := scenario.NormalizeAndValidate(); err != nil {
		t.Fatal(err)
	}
	h := &stepHarness{t: t, goal: scenario.Goal, memory: NewMemoryExecutor(scenario.World), started: map[string]int{}}
	h.engine = NewEngine(h.memory, RemediationAgent{}, RolloutAgent{}, PlacementAgent{}, NetworkAgent{})
	h.engine.Executor = h
	return h
}

func (h *stepHarness) run() error {
	h.t.Helper()
	return h.engine.Run(h.goal, 12)
}

func (h *stepHarness) copy() *Allocation {
	h.t.Helper()
	copied := h.engine.World.World().Allocations["app-0"]
	if copied == nil {
		h.t.Fatal("there is no copy")
	}
	return copied
}

// decide records what an operator found out about the last attempt at a step.
func (h *stepHarness) decide(step, decision string) error {
	copied := h.copy()
	return h.engine.World.Project(Evidence{
		Kind: EvidenceApprovalGranted, Target: "decision", ObservedAt: time.Now(), ExpiresAt: time.Now().Add(time.Hour),
		Observed: map[string]string{
			"goal": h.goal.ID, "scope": ScopeInitStep, "issued_by": "arc", "decision": decision,
			"subject": InitSubject(copied.UID, step, copied.Init[step].Attempt),
		},
	})
}

func (h *stepHarness) ends(step string, state InitPhase, code int) {
	h.memory.InitExit = func(_ Allocation, attempt InitAttempt) (InitPhase, int) {
		if attempt.Step == step {
			return state, code
		}
		return InitSucceeded, 0
	}
}

func TestStepsRunInOrderBeforeTheStart(t *testing.T) {
	h := newStepHarness(t)
	if err := h.run(); err != nil {
		t.Fatal(err)
	}
	var order []string
	for _, event := range h.engine.Events {
		if event.Type == EventActionDispatched && (event.Kind == string(ActionStartInit) || event.Kind == string(ActionStartAllocation)) {
			order = append(order, event.ActionID)
		}
	}
	if got := strings.Join(order, " "); got != "run-backup-1-app-0 run-migrate-1-app-0 start-app-0" {
		t.Fatalf("ran %s", got)
	}
	// The intent is in history before the node hears of it.
	intended := false
	for _, event := range h.engine.Events {
		if event.Evidence != nil && event.Evidence.Kind == EvidenceInitIntended && event.Evidence.Observed["step"] == "migrate" {
			intended = true
		}
		if event.Type == EventActionDispatched && event.ActionID == "run-migrate-1-app-0" && !intended {
			t.Fatal("the node was told to migrate before that was written down")
		}
	}
}

// While a step runs the goal waits. It is not blocked, and nothing takes the copy away.
func TestRunningStepIsWaitedFor(t *testing.T) {
	h := newStepHarness(t)
	h.ends("migrate", InitRunning, 0)
	var running *InitStepRunning
	for range 3 {
		if err := h.run(); !errors.As(err, &running) || running.Step != "migrate" {
			t.Fatalf("got %v", err)
		}
	}
	if h.started["migrate"] != 1 {
		t.Fatalf("the migration was started %d times", h.started["migrate"])
	}
	copied, world := h.copy(), h.engine.World.World()
	err := validateAction(h.goal.Effective(), world, Action{
		ID: "x", Kind: ActionStopAllocation, Target: copied.ID, Workload: "app", Node: copied.Node,
	})
	if err == nil || !strings.Contains(err.Error(), "is running") {
		t.Errorf("a copy whose step runs may be stopped: %v", err)
	}
	if err := checkInitSettled(copied); err == nil {
		t.Error("a copy whose step runs may be deleted")
	}
	h.ends("", InitSucceeded, 0)
	if err := h.run(); err != nil {
		t.Fatal(err)
	}
}

// A step that must not simply run again waits for a person when it failed, and when nobody
// knows how it ended.
func TestStepThatAsksIsNotRepeated(t *testing.T) {
	for name, state := range map[string]InitPhase{"failed": InitFailed, "cut short": InitUnknown} {
		t.Run(name, func(t *testing.T) {
			h := newStepHarness(t)
			h.ends("migrate", state, 1)
			var unresolved *InitStepUnresolved
			for range 4 {
				if err := h.run(); !errors.As(err, &unresolved) {
					t.Fatalf("got %v", err)
				}
			}
			if h.started["migrate"] != 1 {
				t.Fatalf("the migration ran %d times", h.started["migrate"])
			}
			if err := h.decide("migrate", DecisionRetry); err != nil {
				t.Fatal(err)
			}
			h.ends("", InitSucceeded, 0)
			if err := h.run(); err != nil {
				t.Fatal(err)
			}
			if h.started["migrate"] != 2 || h.copy().Init["migrate"].Attempt != 2 {
				t.Fatalf("after the decision it ran %d times", h.started["migrate"])
			}
		})
	}
}

func TestOperatorSaysThatAStepSucceeded(t *testing.T) {
	h := newStepHarness(t)
	h.ends("migrate", InitUnknown, 0)
	if err := h.run(); err == nil {
		t.Fatal("a step whose end is not known was passed over")
	}
	if err := h.decide("migrate", DecisionSucceeded); err != nil {
		t.Fatal(err)
	}
	if err := h.run(); err != nil {
		t.Fatal(err)
	}
	if h.started["migrate"] != 1 {
		t.Fatalf("the migration ran %d times", h.started["migrate"])
	}
	// There is nothing left to decide about it.
	if err := h.decide("migrate", DecisionRetry); err == nil {
		t.Fatal("a step that succeeded was allowed to run again")
	}
}

func TestStepThatMayRunAgainStopsAtItsLimit(t *testing.T) {
	h := newStepHarness(t)
	h.ends("backup", InitFailed, 7)
	var unresolved *InitStepUnresolved
	if err := h.run(); !errors.As(err, &unresolved) || !strings.Contains(err.Error(), "exit code 7") {
		t.Fatalf("got %v", err)
	}
	if h.started["backup"] != 3 || h.started["migrate"] != 0 {
		t.Fatalf("attempts: %v", h.started)
	}
}

// The server wrote down that a step is about to run, and the node never heard of it. That
// is the same attempt, and it still has to be made exactly once.
func TestAttemptTheNodeNeverHeardOfIsMade(t *testing.T) {
	h := newStepHarness(t)
	h.fail = "migrate"
	h.ends("migrate", InitWaiting, 0)
	if err := h.run(); err == nil {
		t.Fatal("a start that was not sent counts as done")
	}
	h.engine.Retries = nil
	h.memory.InitExit = func(_ Allocation, attempt InitAttempt) (InitPhase, int) {
		if h.started[attempt.Step] == 0 {
			return InitWaiting, 0
		}
		return InitSucceeded, 0
	}
	if err := h.run(); err != nil {
		t.Fatal(err)
	}
	if h.started["migrate"] != 1 || h.copy().Init["migrate"].Attempt != 1 {
		t.Fatalf("started %d times, at attempt %d", h.started["migrate"], h.copy().Init["migrate"].Attempt)
	}
}

// A step that is done for a version of the steps is not repeated by the next copy, and one
// that belongs to each copy is.
func TestStepsThatAreDoneOnce(t *testing.T) {
	h := newStepHarness(t)
	h.goal.Workload.Init[0].Run = RunPerAllocation
	if err := h.run(); err != nil {
		t.Fatal(err)
	}
	goal, world := h.goal.Effective(), h.engine.World.World()
	next := &Allocation{ID: "app-0", UID: "al-next"}
	step, pending := pendingStep(goal, world, next)
	if !pending || step.Name != "backup" {
		t.Fatalf("the next copy starts with %q", step.Name)
	}
	next.Init = map[string]*InitRun{"backup": {Attempt: 1, Phase: InitSucceeded}}
	if step, pending := pendingStep(goal, world, next); pending {
		t.Fatalf("the next copy repeats %q", step.Name)
	}
	goal.Workload.Init[1].Command = []string{"/app/migrate", "--to", "5"}
	if step, pending := pendingStep(goal, world, next); !pending || step.Name != "migrate" {
		t.Fatal("another migration is taken for one that is done")
	}
}

// A copy on a lost node may still be migrating. Its replacement must not do the same.
func TestStepOfAnAbandonedCopyBlocksTheNext(t *testing.T) {
	h := newStepHarness(t)
	goal, world := h.goal.Effective(), h.engine.World.World()
	left := &Allocation{ID: "app-0", UID: "al-left", Workload: "app", Node: "gone", Phase: AllocationCreated,
		Init: map[string]*InitRun{"backup": {Attempt: 1, Phase: InitIntended, Again: true, Steps: goal.Workload.initDigest()}}}
	world.Abandoned = map[string]*Allocation{CopyKey("gone", "app-0"): left}
	var unresolved *InitStepUnresolved
	if _, err := nextInit(goal, world, "app-0", "main", &Allocation{}, nil); !errors.As(err, &unresolved) || unresolved.UID != "al-left" {
		t.Fatalf("got %v", err)
	}
	if err := decideInit(&world, "app", InitSubject("al-left", "backup", 1), DecisionSucceeded); err != nil {
		t.Fatal(err)
	}
	steps, err := nextInit(goal, world, "app-0", "main", &Allocation{}, nil)
	if err != nil || len(steps) != 2 || steps[0].Init.Step != "migrate" {
		t.Fatalf("after the decision: %+v, %v", steps, err)
	}
}

func TestDecisionsAreAboutOneAttempt(t *testing.T) {
	now := time.Now()
	grant := ApprovalGrant{ID: "d", GoalID: "app", Scope: ScopeInitStep, IssuedBy: "arc", KeyID: "k",
		IssuedAt: now, ExpiresAt: now.Add(time.Hour), Subject: "al-1/migrate/1", Decision: DecisionRetry}
	if err := validateGrant(grant); err != nil {
		t.Fatal(err)
	}
	for name, change := range map[string]func(*ApprovalGrant){
		"no decision":          func(g *ApprovalGrant) { g.Decision = "" },
		"another decision":     func(g *ApprovalGrant) { g.Decision = "ignore" },
		"no attempt":           func(g *ApprovalGrant) { g.Subject = "al-1/migrate" },
		"a decision elsewhere": func(g *ApprovalGrant) { g.Scope, g.Subject = "public-route", "" },
	} {
		changed := grant
		if change(&changed); validateGrant(changed) == nil {
			t.Errorf("%s is accepted", name)
		}
	}
	world := World{Allocations: map[string]*Allocation{"app-0": {ID: "app-0", UID: "al-1", Workload: "app",
		Init: map[string]*InitRun{"migrate": {Attempt: 1, Phase: InitIntended}}}}}
	if err := decideInit(&world, "app", "al-1/migrate/1", DecisionRetry); err == nil {
		t.Error("a step that runs was decided about")
	}
	if err := decideInit(&world, "app", "al-2/migrate/1", DecisionRetry); err == nil {
		t.Error("a step of a copy that does not exist was decided about")
	}
	world.Allocations["app-0"].Init["migrate"].Phase = InitFailed
	if err := decideInit(&world, "other", "al-1/migrate/1", DecisionRetry); err == nil {
		t.Error("whoever looked at one goal decided about the step of another")
	}
	if err := decideInit(&world, "app", "al-1/migrate/1", DecisionRetry); err != nil {
		t.Error(err)
	}
}

// A change of the goal replaces the copy. That must not be a way for a failed migration to
// run again without anybody having looked at it.
func TestQuestionOutlivesTheCopy(t *testing.T) {
	h := newStepHarness(t)
	h.engine.Kernel.Policy.Workloads = &WorkloadPolicy{Grants: []WorkloadGrant{{Goal: "app", Workload: "app", ReplaceStateful: true}}}
	h.ends("migrate", InitFailed, 1)
	var unresolved *InitStepUnresolved
	if err := h.run(); !errors.As(err, &unresolved) {
		t.Fatalf("got %v", err)
	}
	first := h.copy().UID
	h.goal = h.goal.Clone()
	h.goal.Workload.Containers[1].Args = []string{"worker", "--slow"}
	if err := h.run(); !errors.As(err, &unresolved) || unresolved.UID != first {
		t.Fatalf("after another change of the goal: %v", err)
	}
	if h.started["migrate"] != 1 {
		t.Fatalf("the migration ran %d times", h.started["migrate"])
	}
	decide := func(decision string) error {
		return h.engine.World.Project(Evidence{
			Kind: EvidenceApprovalGranted, Target: "decision", ObservedAt: time.Now(), ExpiresAt: time.Now().Add(time.Hour),
			Observed: map[string]string{"goal": "app", "scope": ScopeInitStep, "issued_by": "arc", "init_workload": "app",
				"decision": decision, "subject": InitSubject(first, "migrate", 1)},
		})
	}
	if err := decide(DecisionRetry); err != nil {
		t.Fatal(err)
	}
	h.ends("", InitSucceeded, 0)
	if err := h.run(); err != nil {
		t.Fatal(err)
	}
	if h.started["migrate"] != 2 || h.copy().UID == first {
		t.Fatalf("the migration ran %d times, for copy %s", h.started["migrate"], h.copy().UID)
	}
	if err := decide(DecisionRetry); err == nil {
		t.Fatal("a question that was answered can be answered again")
	}
}

// Going back to steps that were done before does not do them a second time.
func TestEarlierVersionOfTheStepsIsRemembered(t *testing.T) {
	h := newStepHarness(t)
	h.engine.Kernel.Policy.Workloads = &WorkloadPolicy{Grants: []WorkloadGrant{{Goal: "app", Workload: "app", ReplaceStateful: true}}}
	h.engine.Kernel.Policy.MaxDisruptionsPerWindow = 0
	before := h.goal
	after := h.goal.Clone()
	after.Workload.Init[1].Command = []string{"/app/migrate", "--to", "5"}
	for index, goal := range []Goal{before, after, before} {
		h.goal = goal
		if err := h.run(); err != nil {
			t.Fatalf("version %d: %v", index, err)
		}
	}
	if h.started["migrate"] != 2 || h.started["backup"] != 2 {
		t.Fatalf("two versions of the steps ran %v", h.started)
	}
}

// Several copies each prepare themselves, and none waits for another one to have done so.
func TestCopiesPrepareThemselvesSideBySide(t *testing.T) {
	h := newStepHarness(t)
	w := &h.goal.Workload
	w.Volumes, w.Stateful, w.Replicas, w.Scratch, w.Configs = nil, false, 2, nil, nil
	w.Init = w.Init[:1]
	w.Init[0].Run, w.Init[0].Mounts = RunPerAllocation, nil
	for i := range w.Containers {
		w.Containers[i].Mounts = nil
	}
	if err := (&Scenario{Goal: h.goal, World: h.memory.World()}).NormalizeAndValidate(); err != nil {
		t.Fatal(err)
	}
	h.ends("backup", InitRunning, 0)
	var running *InitStepRunning
	for range 2 {
		if err := h.run(); !errors.As(err, &running) {
			t.Fatalf("got %v", err)
		}
	}
	if h.started["backup"] != 2 {
		t.Fatalf("%d of 2 copies have begun", h.started["backup"])
	}
	h.ends("", InitSucceeded, 0)
	if err := h.run(); err != nil {
		t.Fatal(err)
	}
}

// Only what the goal describes may be begun, and only when it is due.
func TestKernelRefusesStepsThatAreNotDue(t *testing.T) {
	h := newStepHarness(t)
	h.ends("backup", InitRunning, 0)
	_ = h.run()
	goal, world, copied := h.goal.Effective(), h.engine.World.World(), h.copy()
	action := func(kind ActionKind, step string, attempt int) Action {
		declared, _ := goal.Workload.Step(step)
		return Action{ID: "x", Kind: kind, Target: "app-0", Workload: "app", Node: copied.Node, Init: goal.Workload.attemptAt(declared, attempt)}
	}
	for name, refused := range map[string]Action{
		"the second step first":  action(ActionBeginInit, "migrate", 1),
		"a second attempt":       action(ActionBeginInit, "backup", 2),
		"one never written down": action(ActionStartInit, "migrate", 1),
		"the start of the copy":  {ID: "x", Kind: ActionStartAllocation, Target: "app-0", Workload: "app", Node: copied.Node},
		"a step without a name":  {ID: "x", Kind: ActionStartInit, Target: "app-0", Workload: "app", Node: copied.Node},
	} {
		if err := validateAction(goal, world, refused); err == nil {
			t.Errorf("%s is authorized", name)
		}
	}
	harmless := action(ActionStartInit, "backup", 1)
	harmless.Init.Again = false
	if err := validateAction(goal, world, harmless); err == nil {
		t.Error("a step was described otherwise than by the goal")
	}
}
