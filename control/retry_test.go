package control

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

// An action that keeps failing is tried less and less often, and at once when
// the operator changes the goal.
func TestFailingActionsAreTriedLessOften(t *testing.T) {
	h := newLossHarness(t, recoveryGoal(1, 0), emptyNodes())
	broken := true
	node := failWith(h, func(action Action) (bool, bool) { return broken && action.Kind == ActionPullImage, false })
	_ = h.pass(t, time.Hour)
	tried := 0
	for id, count := range node.tried {
		if strings.HasPrefix(id, "pull-") {
			tried += count
		}
	}
	if tried < 6 || tried > 14 {
		t.Fatalf("tried %d times in an hour", tried)
	}
	if got := (LogDiagnoser{}).Diagnose(h.goal.ID, h.engine.Events, h.world()).String(); !strings.Contains(got, "the node refused") {
		t.Errorf("the diagnosis does not say what failed:\n%s", got)
	}
	broken = false
	h.advance(time.Second)
	if err := h.run(t); err == nil {
		t.Fatal("tried again before it was due")
	}
	h.engine.Retries.Forget(h.goal.ID)
	if err := h.run(t); err != nil {
		t.Fatalf("not tried at once after the goal changed: %v", err)
	}
}

func TestRetriesForgetWhatIsOver(t *testing.T) {
	now := time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC)
	start := Action{Kind: ActionStartAllocation, Node: "a", Target: "web-0"}
	other := Action{Kind: ActionStartAllocation, Node: "a", Target: "web-1"}
	fresh := func() *Retries {
		r := &Retries{}
		for range 3 {
			r.failed("g", start, now, errors.New("no"))
		}
		r.failed("g", other, now, errors.New("no"))
		return r
	}
	for name, test := range map[string]struct {
		do                func(*Retries)
		startHeld, others bool
	}{
		"nothing happened":    {func(*Retries) {}, true, true},
		"it worked":           {func(r *Retries) { r.succeeded("g", start) }, false, true},
		"the target is gone":  {func(r *Retries) { r.succeeded("g", Action{Kind: ActionDeleteAllocation, Target: "web-0"}) }, false, true},
		"another goal's went": {func(r *Retries) { r.succeeded("h", Action{Kind: ActionDeleteAllocation, Target: "web-0"}) }, true, true},
		"the goal changed":    {func(r *Retries) { r.Forget("g") }, false, false},
	} {
		r := fresh()
		test.do(r)
		if held := r.held("g", now, start) != nil; held != test.startHeld {
			t.Errorf("%s: held %v", name, held)
		}
		if held := r.held("g", now, other) != nil; held != test.others {
			t.Errorf("%s: the other one held %v", name, held)
		}
	}
	r := fresh()
	if err := r.held("g", now.Add(BaseBackoff), other); err != nil {
		t.Errorf("held after it was due: %v", err)
	}
	if err := r.held("h", now, start); err != nil {
		t.Errorf("one goal's failures hold up another's: %v", err)
	}
	r.failed("g", other, now.Add(24*time.Hour), errors.New("no"))
	if len(r.failing) != 1 {
		t.Errorf("%d entries kept a day later", len(r.failing))
	}
	var none *Retries
	none.failed("g", start, now, errors.New("no"))
	none.succeeded("g", start)
	if err := none.held("g", now, start); err != nil {
		t.Error(err)
	}
	if fmt.Sprint(backoffFor(1)) != "15s" {
		t.Error("the first delay changed; the documentation says 15 seconds")
	}
}
