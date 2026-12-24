package control

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"
)

// pullingWorld is lossWorld with no image on any node, so that a plan has a
// long step in it.
func pullingWorld() World {
	world := lossWorld()
	for _, node := range world.Nodes {
		node.Images = nil
	}
	return world
}

// A plan is checked again before each of its steps. Whichever step the cordon
// falls behind, nothing new starts on the node, what was prepared there is
// cleared away, and the replica starts somewhere else.
func TestCordonStopsAPlacementAtAnyStep(t *testing.T) {
	for _, kind := range []ActionKind{ActionPullImage, ActionCreateAllocation, ActionMountSecret, ActionAttachNetwork} {
		t.Run(string(kind), func(t *testing.T) {
			goal := recoveryGoal(1, 0)
			goal.Workload.Secrets = []SecretRef{{Name: "token", Version: "1", MountPath: "/run/token"}}
			h := newLossHarness(t, goal, pullingWorld())
			h.fleet.after[kind] = func() {
				if !h.world().Nodes["a"].Cordoned {
					h.observe(t, Evidence{Kind: EvidenceNodeCordoned, Target: "a",
						Observed: map[string]string{"reason": "maintenance"}})
				}
			}
			if err := h.pass(t, 5*time.Minute); err != nil {
				t.Fatalf("%v\n%s", err, h.describe())
			}
			h.want(t, "after the cordon", "b/web-0")
			if h.fleet.starts != 1 {
				t.Fatalf("%d starts, want the one on the other node", h.fleet.starts)
			}
			if h.world().Nodes["a"].Used != (Resources{}) {
				t.Fatalf("the cordoned node still reserves %+v", h.world().Nodes["a"].Used)
			}
			if !slices.ContainsFunc(h.engine.Events, func(event Event) bool {
				return event.Type == EventProposalDenied && strings.Contains(event.Message, "cordoned: maintenance")
			}) {
				t.Fatal("nothing in history says why the plan was not finished")
			}
		})
	}
}

// With nowhere else to go the copy waits where it is, and is finished there once
// the node is back in service.
func TestUnstartedCopyWaitsForItsNode(t *testing.T) {
	goal := recoveryGoal(1, 0)
	goal.Constraints.AllowedNodes = []string{"a"}
	h := newLossHarness(t, goal, lossWorld())
	h.fleet.after[ActionCreateAllocation] = func() {
		h.observe(t, Evidence{Kind: EvidenceNodeCordoned, Target: "a"})
	}
	if err := h.pass(t, 5*time.Minute); err == nil {
		t.Fatal("a goal whose only node is out of service was reported met")
	}
	h.want(t, "while cordoned")
	h.observe(t, Evidence{Kind: EvidenceNodeUncordoned, Target: "a"})
	if err := h.pass(t, 5*time.Minute); err != nil {
		t.Fatalf("%v\n%s", err, h.describe())
	}
	h.want(t, "back in service", "a/web-0")
}

// An approval that is gone by the time the action it was for comes up does not
// authorize it any more.
func TestRevokedApprovalStopsAnAuthorizedPlan(t *testing.T) {
	goal := recoveryGoal(1, 0)
	goal.Route = &RouteSpec{Host: "app.example.com", Port: 443, Exposure: "public"}
	world := lossWorld()
	world.Approvals = map[string]*Approval{"a": {ID: "a", GoalID: goal.ID, Scope: "public-route", IssuedBy: "ops", Granted: true}}
	h := newLossHarness(t, goal, world)
	revoked := false
	h.fleet.after[ActionPublishZone] = func() {
		if !revoked {
			h.observe(t, Evidence{Kind: EvidenceApprovalRevoked, Target: "a"})
			revoked = true
		}
	}
	err := h.pass(t, 2*time.Minute)
	if !revoked || err == nil || len(h.world().Routes) != 0 {
		t.Fatalf("revoked %t, err %v, routes %v", revoked, err, h.world().Routes)
	}
}

// Pulling an image can outlast the lease. The plan goes on if nobody else has
// claimed its targets since, and stops if somebody has.
func TestLeaseIsRenewedUnlessSomebodyElseHasIt(t *testing.T) {
	for name, taken := range map[string]bool{"nobody": false, "somebody": true} {
		t.Run(name, func(t *testing.T) {
			h := newLossHarness(t, recoveryGoal(1, 0), pullingWorld())
			h.engine.Leases.now = func() time.Time { return h.clock }
			pulls := 0
			h.fleet.after[ActionPullImage] = func() {
				if pulls++; pulls > 1 {
					return
				}
				h.advance(2 * h.engine.Leases.ttl)
				if taken {
					if _, err := h.engine.Leases.Acquire("other", "plan", []string{"web-0"}); err != nil {
						t.Error(err)
					}
				}
			}
			err := h.run(t)
			if taken {
				if err == nil || h.fleet.starts != 0 {
					t.Fatalf("a plan that lost its target went on: %v, %d starts", err, h.fleet.starts)
				}
				if err := h.pass(t, 3*h.engine.Leases.ttl); err != nil {
					t.Fatalf("not taken up again: %v\n%s", err, h.describe())
				}
			} else if err != nil {
				t.Fatalf("%v\n%s", err, h.describe())
			}
			h.want(t, "in the end", "a/web-0")
		})
	}
}

// A goal that no longer stands ends the run where it is, whichever round it is
// in, and says so.
func TestChangedGoalEndsTheRun(t *testing.T) {
	h := newLossHarness(t, recoveryGoal(1, 0), pullingWorld())
	withdrawn := false
	h.engine.Standing = func() error {
		if withdrawn {
			return &GoalChanged{GoalID: "web", How: "withdrawn"}
		}
		return nil
	}
	h.fleet.after[ActionPullImage] = func() { withdrawn = true }
	var changed *GoalChanged
	if err := h.run(t); !errors.As(err, &changed) {
		t.Fatalf("got %v", err)
	}
	if len(h.allocations()) != 0 {
		t.Fatalf("a withdrawn goal went on creating %v", h.allocations())
	}
}
