package control

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func TestUIDNamesOneCopy(t *testing.T) {
	uid := AllocationUID("e1", "web", "web-0", 7)
	if !strings.HasPrefix(uid, "al-") || len(uid) != 29 || uid != strings.ToLower(uid) {
		t.Fatalf("uid %q", uid)
	}
	if uid != AllocationUID("e1", "web", "web-0", 7) {
		t.Fatal("asking for the same copy again gives another uid")
	}
	for name, other := range map[string]string{
		"history":  AllocationUID("e2", "web", "web-0", 7),
		"goal":     AllocationUID("e1", "api", "web-0", 7),
		"slot":     AllocationUID("e1", "web", "web-1", 7),
		"revision": AllocationUID("e1", "web", "web-0", 8),
	} {
		if other == uid {
			t.Errorf("another %s gives the same uid", name)
		}
	}
}

func TestIdentifyNamesTheCopyThatIsThere(t *testing.T) {
	world := World{Revision: 4, Allocations: map[string]*Allocation{"web-0": {ID: "web-0", UID: "al-old"}, "web-2": {ID: "web-2"}}}
	plan := Proposal{BasedOnRevision: 4, Actions: []Action{
		{Kind: ActionStopAllocation, Target: "web-0"}, {Kind: ActionCreateAllocation, Target: "web-1"},
		{Kind: ActionStartAllocation, Target: "web-1"}, {Kind: ActionStopAllocation, Target: "web-2"},
		{Kind: ActionPullImage, Target: "image"},
	}}
	named := (Kernel{}).Identify(Goal{ID: "web"}, world, plan)
	made := AllocationUID("", "web", "web-1", 4)
	for i, want := range []string{"al-old", made, made, "", ""} {
		if got := named.Actions[i].UID; got != want {
			t.Errorf("action %d is about %q, want %q", i, got, want)
		}
	}
	if plan.Actions[0].UID != "" {
		t.Error("the authorized plan itself was changed")
	}
}

// The slot has passed to another copy since the plan was made.
func TestActionForAReplacedCopyIsRefused(t *testing.T) {
	scenario := validScenario()
	world := scenario.World
	world.normalize()
	name := AllocationID(scenario.Goal.Workload.Name, 0)
	world.Allocations = map[string]*Allocation{name: {
		ID: name, UID: "al-new", Workload: scenario.Goal.Workload.Name, Node: "base", Phase: AllocationRunning,
	}}
	action := Action{ID: "stop", Kind: ActionStopAllocation, Target: name, Workload: scenario.Goal.Workload.Name, Node: "base", UID: "al-old"}
	if err := checkActionScope(scenario.Goal, world, action); err == nil || !strings.Contains(err.Error(), "al-new has replaced") {
		t.Fatalf("got %v", err)
	}
	action.UID = "al-new"
	if err := checkActionScope(scenario.Goal, world, action); err != nil {
		t.Fatal(err)
	}
}

func TestEvidenceAboutAnotherCopyIsRefused(t *testing.T) {
	stopped := Evidence{Kind: EvidenceAllocationStopped, Target: "web-0", Observed: map[string]string{"uid": "al-old"}}
	action := Action{Kind: ActionStopAllocation, Target: "web-0", UID: "al-new"}
	if err := AdmitActionEvidence(action, stopped); err == nil {
		t.Error("the stop of another copy was taken for this one's")
	}
	stopped.Observed["uid"] = "al-new"
	if err := AdmitActionEvidence(action, stopped); err != nil {
		t.Error(err)
	}
	world := World{Allocations: map[string]*Allocation{"web-0": {ID: "web-0", UID: "al-new", Node: "base"}}}
	ready := Evidence{Kind: EvidenceAllocationReady, Target: "web-0", Observed: map[string]string{"uid": "al-old", "node": "base"}}
	if err := admitProbe(world, Check{Kind: CheckAllocationReady, Target: "web-0", Want: "true"}, ready); err == nil {
		t.Error("the readiness of another copy was taken for this one's")
	}
	if err := AdmitActionEvidence(Action{Kind: ActionCreateAllocation, Target: "web-0", Digest: "v1:a"},
		Evidence{Kind: EvidenceAllocationCreated, Target: "web-0", Observed: map[string]string{}}); err == nil {
		t.Error("a node that did not understand the containers was believed to have made them")
	}
}

func TestGenerationsFollowTheDocument(t *testing.T) {
	first := validScenario().Goal.Succeeds(nil)
	if first.Generation != 1 {
		t.Fatalf("the first version is generation %d", first.Generation)
	}
	if again := validScenario().Goal.Succeeds(&first); again.Generation != 1 {
		t.Fatalf("the same document became generation %d", again.Generation)
	}
	reworded := validScenario().Goal
	reworded.Objective += " Please."
	second := reworded.Succeeds(&first)
	if second.Generation != 2 {
		t.Fatalf("another text is generation %d", second.Generation)
	}
	if back := validScenario().Goal.Succeeds(&second); back.Generation != 3 {
		t.Fatalf("going back is generation %d", back.Generation)
	}
	if clone := second.Clone(); clone.Generation != 2 {
		t.Fatal("a copy of the goal lost its generation")
	}
}

// Logs from before have no generations. They are counted from the documents, the same way
// every time, and a withdrawal does not start over.
func TestGenerationsOfOldHistory(t *testing.T) {
	goal, changed := validScenario().Goal, validScenario().Goal
	changed.Objective = "something else"
	submit := func(goal Goal) Event {
		return Event{Type: EventGoalSubmitted, GoalID: goal.ID, Goal: &goal, At: time.Unix(1, 0)}
	}
	events := []Event{submit(goal), submit(goal), submit(changed), {Type: EventGoalWithdrawn, GoalID: goal.ID}, submit(changed), submit(goal)}
	if got := StandingGoal(events, goal.ID).Generation; got != 3 {
		t.Fatalf("generation %d, want 3", got)
	}
	if got := StandingGoal(events[:5], goal.ID).Generation; got != 2 {
		t.Fatalf("submitted again as it was: generation %d, want 2", got)
	}
}

func TestApprovalIsForOneGeneration(t *testing.T) {
	now := time.Now()
	goal := validScenario().Goal.Succeeds(nil)
	grant := ApprovalGrant{ID: "a", GoalID: goal.ID, Scope: "public-route", IssuedBy: "arc",
		IssuedAt: now, ExpiresAt: now.Add(time.Hour), Generation: 1}
	world, err := Project(World{ObservedAt: now}, grant.Evidence())
	if err != nil {
		t.Fatal(err)
	}
	if !hasApproval(world, goal, "public-route") {
		t.Fatal("the version that was approved is not")
	}
	goal.Generation = 2
	if hasApproval(world, goal, "public-route") {
		t.Fatal("an approval carried over to what the goal says now")
	}
	// From before generations were counted: nobody knows what it was given for.
	grant.Generation = 0
	if world, err = Project(World{ObservedAt: now}, grant.Evidence()); err != nil {
		t.Fatal(err)
	}
	goal.Generation = 1
	if hasApproval(world, goal, "public-route") {
		t.Fatal("an old grant without a generation authorizes")
	}
}

func TestStatusIsRecordedWhenItChanges(t *testing.T) {
	scenario := validScenario()
	if err := scenario.NormalizeAndValidate(); err != nil {
		t.Fatal(err)
	}
	engine := NewEngine(NewMemoryExecutor(scenario.World), PlacementAgent{}, NetworkAgent{})
	engine.RecordStatus = true
	goal := scenario.Goal.Succeeds(nil)
	reports := func() (count int) {
		for _, event := range engine.Events {
			if event.Kind == EvidenceGoalStatus {
				count++
			}
		}
		return count
	}
	if err := engine.Run(goal, 12); err != nil {
		t.Fatal(err)
	}
	before := engine.World.World()
	status := before.Goals[goal.ID]
	if status == nil || status.Generation != 1 || !status.Is(ConditionCurrent) || !status.Is(ConditionAvailable) || status.Is(ConditionBlocked) {
		t.Fatalf("status %+v", status)
	}
	if err := engine.Run(goal, 12); err != nil {
		t.Fatal(err)
	}
	if reports() != 1 {
		t.Fatalf("the same status was recorded %d times", reports())
	}
	// It is about a version of the goal, also when nothing else changes.
	reworded := goal
	reworded.Objective += "."
	if err := engine.Run(reworded.Succeeds(&goal), 12); err != nil {
		t.Fatal(err)
	}
	after := engine.World.World().Goals[goal.ID]
	if reports() != 2 || after.Generation != 2 {
		t.Fatalf("%d reports, the last about generation %d", reports(), after.Generation)
	}
	if !after.Conditions[ConditionCurrent].LastTransition.Equal(status.Conditions[ConditionCurrent].LastTransition) {
		t.Fatal("a condition that did not change has a new time")
	}
}

func TestStatusMovesNothing(t *testing.T) {
	world := World{Revision: 9}
	status := goalStatus(validScenario().Goal, world, errors.New("x"))
	next, err := Project(world, status.evidence("web", time.Unix(5, 0)))
	if err != nil {
		t.Fatal(err)
	}
	if next.Revision != 9 || !next.Goals["web"].Is(ConditionBlocked) {
		t.Fatalf("revision %d, status %+v", next.Revision, next.Goals["web"])
	}
	// A later build may have more reasons. Its log still has to be read.
	later := status.evidence("web", time.Unix(6, 0))
	later.Observed[ConditionBlocked+".reason"] = "SomethingNew"
	if next, err = Project(world, later); err != nil || next.Goals["web"].Conditions[ConditionBlocked].Reason != "SomethingNew" {
		t.Fatalf("%+v, %v", next.Goals["web"], err)
	}
}

// restoredNode is a node whose copies are newer than what the server remembers.
type restoredNode struct {
	*MemoryExecutor
	uid string
}

func (n *restoredNode) ObserveReadiness(target ProbeTarget) (bool, map[string]string, error) {
	ready, observed, err := n.MemoryExecutor.ObserveReadiness(target)
	if err == nil && n.uid != "" {
		observed["uid"], observed["node"] = n.uid, "base"
	}
	return ready, observed, err
}

func (n *restoredNode) Execute(action Action) (Evidence, error) {
	if action.Kind == ActionCreateAllocation {
		n.uid = action.UID
	}
	return n.MemoryExecutor.Execute(action)
}

// A server that was restored from an older backup remembers a copy that was replaced since.
// The node says so, and the goal goes on from there instead of being stuck.
func TestReplacedCopyIsForgotten(t *testing.T) {
	scenario := validScenario()
	if err := scenario.NormalizeAndValidate(); err != nil {
		t.Fatal(err)
	}
	node := &restoredNode{MemoryExecutor: NewMemoryExecutor(scenario.World)}
	engine := NewEngineWith(node, memoryProjector{node.MemoryExecutor}, RemediationAgent{}, RolloutAgent{}, PlacementAgent{}, NetworkAgent{}).
		WithProbers(NewMeasuredProber(node, nil))
	if err := engine.Run(scenario.Goal, 12); err != nil {
		t.Fatal(err)
	}
	remembered := engine.World.World().Allocations["app-0"].UID
	node.uid = "al-since-then"
	if err := engine.Run(scenario.Goal, 12); err != nil {
		t.Fatal(err)
	}
	now := engine.World.World()
	if copied := now.Allocations["app-0"]; copied == nil || copied.UID == remembered || copied.UID != node.uid {
		t.Fatalf("the world has %+v, and the node %s", copied, node.uid)
	}
	if used := now.Nodes["base"].Used; used != scenario.Goal.Workload.Resources {
		t.Fatalf("the node accounts for %+v", used)
	}
	if len(now.Disruptions) != 0 {
		t.Fatalf("something that was not taken away is charged: %+v", now.Disruptions)
	}
}

func TestBlockedTellsWaitingFromStuck(t *testing.T) {
	for name, test := range map[string]struct {
		outcome error
		blocked bool
		reason  string
	}{
		"met":            {nil, false, "Met"},
		"paced":          {Pacing{Reason: "later"}, false, "Paced"},
		"a step runs":    {&InitStepRunning{}, false, "Working"},
		"a step is lost": {&InitStepUnresolved{}, true, "InitStepUnresolved"},
		"a bad image":    {&RollbackRequired{}, true, "RollbackNeeded"},
		"something else": {errors.New(strings.Repeat("é", 400)), true, "NotMet"},
	} {
		got := blockedCondition(test.outcome)
		if got.Status != test.blocked || got.Reason != test.reason || len(got.Message) > maxConditionMessage {
			t.Errorf("%s: %+v", name, got)
		}
	}
}
