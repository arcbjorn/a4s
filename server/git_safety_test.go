package server

import (
	"strings"
	"testing"

	"github.com/arcbjorn/a4s/control"
)

// In production a file that is gone ends nothing until somebody has said so.
func TestProductionHoldsAGoalWhoseFileIsGone(t *testing.T) {
	rig := newGitRig(t)
	rig.commit(testGoal(), api())
	rig.policy.Environment = control.Production
	if left := rig.commitHeld(testGoal()); len(left) != 0 {
		t.Fatalf("%v is being taken away", left)
	}
	if held := rig.Held(); len(held) != 1 || held[0] != "api" {
		t.Fatalf("held: %v", held)
	}
	if rig.Leaving("api") {
		t.Fatal("a goal that is held is leaving")
	}
	// The file is back, so there is nothing to decide any more.
	if _, err := rig.KeepFromGit([]string{testGoal().ID, "api"}); err != nil || len(rig.Held()) != 0 {
		t.Fatalf("held: %v, %v", rig.Held(), err)
	}
}

// commitHeld says which goals the repository has, without submitting them again.
func (r *gitRig) commitHeld(goals ...control.Goal) []string {
	r.t.Helper()
	var present []string
	for _, goal := range goals {
		present = append(present, goal.ID)
	}
	left, err := r.KeepFromGit(present)
	if err != nil {
		r.t.Fatal(err)
	}
	return left
}

func TestAppliedCommitOutlastsARestart(t *testing.T) {
	rig := newGitRig(t)
	first, other := strings.Repeat("a", 40), strings.Repeat("b", 40)
	if err := rig.RecordCommit(first); err != nil {
		t.Fatal(err)
	}
	if err := rig.AcceptCommit("abc", "", "op"); err == nil {
		t.Fatal("a commit was agreed to by a short name")
	}
	if err := rig.AcceptCommit(other, "rewritten", "op"); err != nil {
		t.Fatal(err)
	}
	rig.restart()
	if rig.AppliedCommit() != first || !rig.AcceptsCommit(other) {
		t.Fatalf("after a restart: applied %q, accepts the other: %v", rig.AppliedCommit(), rig.AcceptsCommit(other))
	}
	if err := rig.RecordCommit(other); err != nil {
		t.Fatal(err)
	}
	if rig.AcceptsCommit(other) {
		t.Fatal("an agreement stands after it was used")
	}
}

// A controller that was replaced records nothing and does nothing.
func TestSupersededServerStandsDown(t *testing.T) {
	rig := newGitRig(t)
	rig.commit(testGoal())
	rig.StandDown(errTest("a node serves a later one"))
	if err := rig.SubmitAs(SourceGit, api()); err == nil {
		t.Fatal("a replaced controller took a goal")
	}
	for id, err := range rig.pass() {
		if err == nil {
			t.Fatalf("a replaced controller drove %q", id)
		}
	}
	if rig.copies() != "" {
		t.Fatalf("it created %s", rig.copies())
	}
}

type errTest string

func (e errTest) Error() string { return string(e) }
