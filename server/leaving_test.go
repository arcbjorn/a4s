package server

import (
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/arcbjorn/a4s/control"
)

// gitRig is a server with every agent, a node that does what it is told, and goals that
// come from a repository.
type gitRig struct {
	*Server
	t        *testing.T
	path     string
	executor *control.MemoryExecutor
	broken   map[string]bool // images that never serve
	grants   *control.WorkloadPolicy
	ahead    time.Duration // how far the server's clock is
}

func newGitRig(t *testing.T) *gitRig {
	t.Helper()
	rig := &gitRig{t: t, path: filepath.Join(t.TempDir(), "events.jsonl"),
		executor: control.NewMemoryExecutor(baseWorld()), broken: map[string]bool{}}
	rig.open()
	t.Cleanup(func() { rig.Close() })
	return rig
}

func (r *gitRig) open() {
	r.t.Helper()
	server, err := Open(Config{EventLog: r.path, Base: baseWorld(), Workloads: r.grants}, control.RemediationAgent{},
		control.RolloutAgent{}, control.PlacementAgent{}, control.NetworkAgent{}, control.CleanupAgent{})
	if err != nil {
		r.t.Fatal(err)
	}
	r.Server = server
}

func (r *gitRig) restart() {
	r.t.Helper()
	if err := r.Close(); err != nil {
		r.t.Fatal(err)
	}
	r.open()
}

func (r *gitRig) ObserveReadiness(target control.ProbeTarget) (bool, map[string]string, error) {
	if held := r.World().Allocations[target.Allocation]; held != nil && r.broken[held.Image] {
		return false, map[string]string{}, nil
	}
	return r.executor.ObserveReadiness(target)
}

func (r *gitRig) prober() control.Prober {
	prober := control.NewMeasuredProber(r, map[string]control.ProbeTarget{})
	prober.Now = r.clock
	return prober
}

// pass drives every goal once, as the server does on a tick.
func (r *gitRig) pass() map[string]error {
	r.t.Helper()
	outcomes := make(map[string]error)
	for _, goal := range r.Goals() {
		outcomes[goal.ID] = r.Reconcile(goal.ID, executorOver{r.executor}, r.prober())
	}
	return outcomes
}

func (r *gitRig) commit(goals ...control.Goal) []string {
	r.t.Helper()
	present := []string{}
	for _, goal := range goals {
		if err := r.SubmitAs(SourceGit, goal); err != nil {
			r.t.Fatal(err)
		}
		present = append(present, goal.ID)
	}
	left, err := r.KeepFromGit(present)
	if err != nil {
		r.t.Fatal(err)
	}
	return left
}

func (r *gitRig) driven() string {
	var ids []string
	for _, goal := range r.Goals() {
		id := goal.ID
		if r.Leaving(id) {
			id += " (leaving)"
		}
		ids = append(ids, id)
	}
	return strings.Join(ids, ", ")
}

func (r *gitRig) copies() string {
	var ids []string
	for id := range r.World().Allocations {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return strings.Join(ids, ", ")
}

func (r *gitRig) want(when, driven, copies string) {
	r.t.Helper()
	if r.driven() != driven || r.copies() != copies {
		r.t.Fatalf("%s: driving %q with copies %q, want %q with %q", when, r.driven(), r.copies(), driven, copies)
	}
}

func api() control.Goal {
	goal := testGoal()
	goal.ID, goal.Workload.Name = "api", "api"
	return goal
}

func TestDeletedFileEndsItsGoal(t *testing.T) {
	r := newGitRig(t)
	r.commit(testGoal(), api())
	r.pass()
	r.want("at first", "api, web-public", "api-0, web-0")
	if left := r.commit(api()); !slices.Equal(left, []string{"web-public"}) {
		t.Fatalf("left %v", left)
	}
	// It is not over before it is done, and a restart in between changes nothing.
	r.want("after the commit", "api, web-public (leaving)", "api-0, web-0")
	r.restart()
	r.want("after a restart", "api, web-public (leaving)", "api-0, web-0")
	r.pass()
	r.want("afterwards", "api", "api-0")
	if left := r.commit(api()); len(left) != 0 {
		t.Fatalf("left %v", left)
	}
	last := r.lastOf(control.EventGoalWithdrawn)
	if last.Actor != SourceGit || last.Kind != control.GoalRemoved || last.GoalID != "web-public" {
		t.Fatalf("recorded %+v", last)
	}
	r.restart()
	r.want("after another restart", "api", "api-0")
	if len(r.retired) != 0 || len(r.leaving) != 0 {
		t.Fatalf("still remembers %v and %v", r.retired, r.leaving)
	}
	diagnosis := r.Diagnose("web-public", control.LogDiagnoser{})
	if len(diagnosis.Findings) == 0 || diagnosis.Findings[0].Cause != "removed" || strings.Contains(diagnosis.Suggestion, "running") {
		t.Fatalf("diagnosed as %+v", diagnosis)
	}
	// Bringing the file back brings the app back.
	r.commit(testGoal(), api())
	r.pass()
	r.want("with the file again", "api, web-public", "api-0, web-0")
}

func (r *gitRig) lastOf(kind control.EventType) control.Event {
	var last control.Event
	for _, event := range r.Events() {
		if event.Type == kind {
			last = event
		}
	}
	return last
}

// The server may have been off when the file went.
func TestFileDeletedWhileTheServerWasOff(t *testing.T) {
	r := newGitRig(t)
	r.commit(testGoal(), api())
	r.pass()
	r.restart()
	r.commit(api())
	r.pass()
	r.want("afterwards", "api", "api-0")
}

func TestOnlyWhatGitAskedForEnds(t *testing.T) {
	r := newGitRig(t)
	operator := testGoal()
	operator.ID, operator.Workload.Name = "by-hand", "by-hand"
	if err := r.SubmitAs("operator:arc", operator); err != nil {
		t.Fatal(err)
	}
	// Asked for by hand first, and by git as well since.
	if err := r.SubmitAs("operator:arc", testGoal()); err != nil {
		t.Fatal(err)
	}
	r.commit(testGoal(), api())
	r.pass()
	// Changed by hand afterwards. The file still is what it came from.
	changed := testGoal()
	changed.Workload.Resources.MemoryMB = 256
	if err := r.SubmitAs("operator:arc", changed); err != nil {
		t.Fatal(err)
	}
	r.restart()
	r.commit(api())
	r.pass()
	r.want("afterwards", "api, by-hand", "api-0, by-hand-0")

	// Whatever is withdrawn is no longer git's.
	if err := r.Withdraw("api", "", "arc"); err != nil {
		t.Fatal(err)
	}
	if err := r.SubmitAs("operator:arc", api()); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if left, err := r.KeepFromGit([]string{"web-public"}); err != nil || len(left) != 0 {
			t.Fatalf("left %v, %v", left, err)
		}
		r.restart()
	}
}

// An empty directory is a wrong path, a wrong branch, or a mistake.
func TestEmptyRepositoryEndsNothing(t *testing.T) {
	r := newGitRig(t)
	r.commit(testGoal(), api())
	r.pass()
	if _, err := r.KeepFromGit(nil); err == nil || !strings.Contains(err.Error(), "api, web-public") {
		t.Fatalf("got %v", err)
	}
	r.pass()
	r.want("afterwards", "api, web-public", "api-0, web-0")
	for _, id := range []string{"api", "web-public"} {
		if err := r.Withdraw(id, "", "arc"); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := r.KeepFromGit(nil); err != nil {
		t.Fatalf("nothing is left to end: %v", err)
	}
}

func TestGoalThatLeavesCanBeStopped(t *testing.T) {
	t.Run("by its file", func(t *testing.T) {
		r := newGitRig(t)
		r.commit(testGoal(), api())
		r.pass()
		r.commit(api())
		r.commit(testGoal(), api())
		r.want("with the file again", "api, web-public", "api-0, web-0")
		r.restart()
		r.pass()
		r.want("afterwards", "api, web-public", "api-0, web-0")
	})
	t.Run("by an operator", func(t *testing.T) {
		r := newGitRig(t)
		r.commit(testGoal(), api())
		r.pass()
		r.commit(api())
		if err := r.Withdraw("web-public", "keep it", "arc"); err != nil {
			t.Fatal(err)
		}
		r.restart()
		r.commit(api())
		r.pass()
		r.want("afterwards", "api", "api-0, web-0")
	})
	// The decision reaches a removal that is on its way.
	t.Run("in the middle of it", func(t *testing.T) {
		r := newGitRig(t)
		goal := testGoal()
		goal.Workload.Replicas = 3
		r.commit(goal, api())
		r.pass()
		r.commit(api())
		stopped := 0
		err := r.Reconcile("web-public", interrupting{executorOver{r.executor}, control.ActionStopAllocation, func() {
			if stopped++; stopped == 1 {
				r.commit(goal, api())
			}
		}}, r.prober())
		var changed *control.GoalChanged
		if !errors.As(err, &changed) || stopped != 1 {
			t.Fatalf("%d copies stopped, then %v", stopped, err)
		}
		for range 3 {
			r.pass()
		}
		r.want("afterwards", "api, web-public", "api-0, web-0, web-1, web-2")
	})
	// And the other way round: a goal that is being driven is not driven on.
	t.Run("while it is being driven", func(t *testing.T) {
		r := newGitRig(t)
		r.commit(testGoal(), api())
		err := r.Reconcile("web-public", interrupting{executorOver{r.executor}, control.ActionPullImage, func() { r.commit(api()) }}, r.prober())
		var changed *control.GoalChanged
		if !errors.As(err, &changed) {
			t.Fatalf("ended with %v", err)
		}
		r.pass()
		r.want("afterwards", "api", "api-0")
	})
}

// The file comes back after the last copy went and before that is recorded.
func TestGoalComesBackAtTheLastMoment(t *testing.T) {
	r := newGitRig(t)
	r.commit(testGoal(), api())
	r.pass()
	r.commit(api())
	r.commit(testGoal(), api())
	var changed *control.GoalChanged
	if err := r.gone(testGoal()); !errors.As(err, &changed) {
		t.Fatalf("got %v", err)
	}
	r.want("afterwards", "api, web-public", "api-0, web-0")
}

// A goal that cannot be driven any more ends as well, but takes nothing from the one
// that owns what it names.
func TestSuspendedGoalThatIsDeleted(t *testing.T) {
	r := newGitRig(t)
	r.commit(testGoal(), api())
	r.pass()
	suspend := func(goal control.Goal) {
		delete(r.goals, "web-public")
		r.suspended["web-public"] = suspendedGoal{goal: goal, reason: "test"}
	}
	conflicting := testGoal()
	conflicting.Workload.Name = "api"
	suspend(conflicting)
	if left := r.commit(api()); len(left) != 0 {
		t.Fatalf("left %v", left)
	}
	r.pass()
	r.want("with another owner", "api", "api-0, web-0")

	r = newGitRig(t)
	r.commit(testGoal(), api())
	r.pass()
	suspend = func(goal control.Goal) {
		delete(r.goals, "web-public")
		r.suspended["web-public"] = suspendedGoal{goal: goal, reason: "test"}
	}
	suspend(testGoal())
	r.commit(api())
	r.pass()
	r.want("by itself", "api", "api-0")
}

func TestPlanOfAGoalThatLeaves(t *testing.T) {
	r := newGitRig(t)
	r.commit(testGoal(), api())
	r.pass()
	r.commit(api())
	plan, err := r.Plan("web-public")
	if err != nil {
		t.Fatal(err)
	}
	if text := fmt.Sprintf("%+v", plan); !strings.Contains(text, string(control.ActionStopAllocation)) {
		t.Fatalf("planned %s", text)
	}
	r.want("after planning", "api, web-public (leaving)", "api-0, web-0")
}

func TestOperatorRemovesAGoal(t *testing.T) {
	r := newGitRig(t)
	web := testGoal()
	web.Route = &control.RouteSpec{Host: "web.example.com", Port: 443, Exposure: "tailnet"}
	for _, goal := range []control.Goal{web, api()} {
		if err := r.SubmitAs("operator:arc", goal); err != nil {
			t.Fatal(err)
		}
	}
	r.pass()
	for name, test := range map[string]struct{ goal, reason, operator, want string }{
		"nobody":         {"web-public", "", "", "an operator is required"},
		"nothing":        {"", "", "arc", "a goal is required"},
		"a long story":   {"web-public", strings.Repeat("x", maxReason+1), "arc", "keep it under"},
		"an unknown one": {"nope", "", "arc", "is not being driven"},
	} {
		if _, err := r.Remove(test.goal, test.reason, test.operator); err == nil || !strings.Contains(err.Error(), test.want) {
			t.Errorf("%s: got %v, want %q", name, err, test.want)
		}
	}
	r.want("before", "api, web-public", "api-0, web-0")
	if len(r.World().Routes) != 1 {
		t.Fatalf("routes %+v", r.World().Routes)
	}
	if returns, err := r.Remove("web-public", "the trial is over", "arc"); err != nil || returns {
		t.Fatalf("%t, %v", returns, err)
	}
	if _, err := r.Remove("web-public", "", "arc"); err == nil || !strings.Contains(err.Error(), "already") {
		t.Errorf("a second time: %v", err)
	}
	// It goes on after a restart, and the repository has no part in it.
	r.restart()
	r.want("decided", "api, web-public (leaving)", "api-0, web-0")
	r.pass()
	r.want("removed", "api", "api-0")
	if len(r.World().Routes) != 0 {
		t.Errorf("routes %+v", r.World().Routes)
	}
	var said []string
	for _, event := range r.Events() {
		if event.GoalID == "web-public" && (event.Type == control.EventGoalLeaving || event.Type == control.EventGoalWithdrawn) {
			said = append(said, event.Actor+" "+event.Kind+": "+event.Message)
		}
	}
	if want := []string{
		"operator:arc : an operator removed it (the trial is over), so its route and its copies are taken away",
		"operator " + control.GoalRemoved + ": its route and its copies are gone; volumes are kept",
	}; !slices.Equal(said, want) {
		t.Errorf("history says %q", said)
	}
	r.restart()
	r.want("after another restart", "api", "api-0")
	if err := r.SubmitAs("operator:arc", testGoal()); err != nil {
		t.Fatal(err)
	}
	r.pass()
	r.want("submitted again", "api, web-public", "api-0, web-0")
	// What was only let go of is taken up again first.
	if err := r.Withdraw("web-public", "", "arc"); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Remove("web-public", "", "arc"); err == nil || !strings.Contains(err.Error(), "submit it again") {
		t.Errorf("one that was withdrawn: %v", err)
	}
}

func TestOperatorRemovesAGoalOfTheRepository(t *testing.T) {
	r := newGitRig(t)
	r.commit(testGoal(), api())
	r.pass()
	if returns, err := r.Remove("web-public", "", "arc"); err != nil || !returns {
		t.Fatalf("nobody hears that it comes back: %t, %v", returns, err)
	}
	r.pass()
	r.want("removed", "api", "api-0")
	r.commit(testGoal(), api())
	r.pass()
	r.want("with the next commit", "api, web-public", "api-0, web-0")
}
