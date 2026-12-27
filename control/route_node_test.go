package control

import (
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"
)

// servedBy is a site whose goal names the node that serves its route.
func servedBy(node string, replicas int) Goal {
	goal := spreadRoute(replicas)
	goal.Route.Node = node
	return goal
}

// said reports whether an agent explained itself like this lately.
func (g *gatewayFleet) said(message string) bool {
	return slices.ContainsFunc(g.engine.Events, func(event Event) bool {
		return event.Type == EventProposalDenied && strings.Contains(event.Message, message)
	})
}

// The node is taken from the goal, also where it has no copy itself, which its
// neighbours have to know before there is a route.
func TestRouteIsServedByTheNamedNode(t *testing.T) {
	for name, constraint := range map[string][]string{"with a copy": nil, "without": {"a", "b"}} {
		t.Run(name, func(t *testing.T) {
			goal := servedBy("c", 2)
			goal.Constraints.AllowedNodes = constraint
			v := newVisited(t, goal, linked(lossWorld()))
			v.settle(t, "at first")
			if route := v.route(); route.Node != "c" || len(route.Leftover) != 0 {
				t.Fatalf("served by %+v", route)
			}
			if got := len(v.given["c/"+routeHost].Endpoints); got != 2 || len(v.given) != 1 {
				t.Fatalf("%d copies behind %d gateways", got, len(v.given))
			}
			v.unbroken(t, "from the first request on")
		})
	}
}

// A gateway elsewhere would answer a4s and nobody else. So nobody takes over from the
// named node, and what it serves is brought up to date once it is back.
func TestNamedNodeIsLostAndReturns(t *testing.T) {
	v := newVisited(t, servedBy("a", 2), linked(lossWorld()))
	v.watched(t)
	v.lose(t, "a")
	if err := v.pass(t, 2*NodeFailureGrace); err == nil {
		t.Fatal("met without the node that serves the route")
	}
	if route := v.route(); route.Node != "a" || len(v.given) != 1 {
		t.Fatalf("moved to %+v, served by %d nodes", route, len(v.given))
	}
	if !v.said(`to be served by node "a", which is out of contact`) {
		t.Fatal("nothing says what the goal waits for")
	}
	// The copies are looked after all the same.
	for id, allocation := range v.world().Allocations {
		if allocation.Node == "a" || !allocation.ReadyAt(v.clock) {
			t.Errorf("%s: %+v", id, allocation)
		}
	}
	v.restore(t, "a")
	v.settle(t, "after the return")
	v.wantBehind(t, "after the return", "a: c/web-0 b/web-1")
}

// Without a node in the goal a route stays where it went, and with one it goes home.
func TestNamingANodeBringsTheRouteBack(t *testing.T) {
	v := newVisited(t, spreadRoute(2), linked(lossWorld()))
	v.watched(t)
	v.lose(t, "a")
	_ = v.pass(t, 2*time.Minute)
	v.restore(t, "a")
	v.settle(t, "after the return")
	if got := v.route().Node; got != "b" {
		t.Fatalf("served by %s", got)
	}
	v.missed = nil
	v.goal = v.goal.Clone()
	v.goal.Route.Node = "a"
	v.settle(t, "once the goal names the node")
	if route := v.route(); route.Node != "a" || len(v.given) != 2 {
		t.Fatalf("%+v, served by %d nodes", route, len(v.given))
	}
	_ = v.pass(t, handoverTime)
	if route := v.route(); len(route.Leftover) != 0 || len(v.given) != 1 {
		t.Fatalf("later: %+v, served by %d nodes", route, len(v.given))
	}
	v.unbroken(t, "the way back")
}

// The new gateway of a public host has no certificate until the name leads to it.
// The old one goes on until then, and nothing it needs is stopped.
func TestOldGatewayServesUntilTheNewOneAnswers(t *testing.T) {
	v := newVisited(t, servedBy("a", 2), linked(lossWorld()))
	v.watched(t)
	waiting := true
	v.answers = func(RouteSnapshot) (bool, string) {
		return !waiting || v.route().Node == "a", "the gateway has no certificate for this name"
	}
	v.goal = v.goal.Clone()
	v.goal.Route.Node = "c"
	if err := v.pass(t, 5*time.Minute); err == nil {
		t.Fatal("met although nobody gets an answer at the new node")
	}
	route := v.route()
	if route.Node != "c" || !slices.Equal(route.Leftover, []string{"a"}) || len(v.given) != 2 {
		t.Fatalf("%+v, served by %d nodes", route, len(v.given))
	}
	if !v.said("no certificate for this name; until it does, a still serves it") {
		t.Fatal("nothing says which gateway serves the route")
	}
	remove := Action{ID: "x", Kind: ActionRemoveRoute, Target: routeHost, Workload: "web", Node: "a"}
	if err := validateRemoveRoute(v.goal, v.engine.observedWorld(), remove); err == nil {
		t.Fatal("the kernel would have ended it")
	}
	// An update in the meantime cannot stop what the old one still sends requests to.
	v.goal.Workload.Image = version(2)
	_ = v.pass(t, 5*time.Minute)
	v.unbroken(t, "while the name leads to the old node")
	if len(v.given) != 2 {
		t.Fatalf("served by %d nodes", len(v.given))
	}

	waiting = false
	_ = v.pass(t, handoverTime+5*time.Minute)
	v.settle(t, "once the new one answers")
	if route := v.route(); route.Node != "c" || len(route.Leftover) != 0 || route.Handover || len(v.given) != 1 {
		t.Fatalf("%+v, served by %d nodes", route, len(v.given))
	}
	v.unbroken(t, "the whole move")
}

// Whoever looked the name up before it was moved comes to the old gateway for a while.
// Nothing is wrong meanwhile, so the goal is met. Only what would take a copy away
// from the old one waits.
func TestOldGatewayServesThoseWhoKnowTheOldAddress(t *testing.T) {
	v := newVisited(t, servedBy("a", 2), linked(lossWorld()))
	v.watched(t)
	v.goal = v.goal.Clone()
	v.goal.Route.Node = "c"
	started := v.clock
	v.settle(t, "with both")
	route := v.route()
	if route.Node != "c" || !slices.Equal(route.Leftover, []string{"a"}) || len(v.given) != 2 || !route.AnsweredAt.After(started) {
		t.Fatalf("%+v, served by %d nodes", route, len(v.given))
	}
	ends := route.AnsweredAt.Add(handoverTime)
	v.goal.Workload.Image = version(2)
	var waits error
	for v.clock.Add(30 * time.Second).Before(ends) {
		waits = v.pass(t, 20*time.Second)
		if len(v.given) != 2 {
			t.Fatalf("ended %s early", ends.Sub(v.clock))
		}
		// What waits for the update keeps its requests, at the new gateway as well.
		if copies := v.given["c/"+routeHost].Endpoints; len(copies) != 2 {
			t.Fatalf("the new gateway has %d copies while the update waits", len(copies))
		}
	}
	var hold Pacing
	if !errors.As(waits, &hold) || !hold.Until.Equal(ends) || !strings.Contains(hold.Reason, "visitors still come to node a") {
		t.Fatalf("the update waits for %v", waits)
	}
	_ = v.pass(t, 2*time.Minute)
	if len(v.given) != 1 {
		t.Fatalf("goes on: %+v", v.route())
	}
	v.settle(t, "after the update")
	v.unbroken(t, "all the time")
	for id, held := range v.world().Allocations {
		if held.Image != version(2) {
			t.Errorf("%s was not updated", id)
		}
	}

	// A goal that names no node any more has nobody to wait for.
	v.goal.Route.Node = "a"
	v.settle(t, "on the way back")
	v.goal.Route.Node = ""
	v.settle(t, "without a name")
	if len(v.given) != 1 {
		t.Fatalf("served by %d nodes", len(v.given))
	}
}

// A copy that died is replaced at once, also while the old gateway still knows it.
func TestDeadCopyIsReplacedWhileTheRouteMoves(t *testing.T) {
	v := newVisited(t, servedBy("a", 2), linked(lossWorld()))
	v.watched(t)
	v.goal = v.goal.Clone()
	v.goal.Route.Node = "c"
	v.settle(t, "with both")
	delete(v.fleet.running, CopyKey("b", "web-1"))
	v.observe(t, Evidence{Kind: EvidenceAllocationStopped, Target: "web-1", ExpiresAt: v.clock.Add(time.Minute),
		Observed: map[string]string{"node": v.world().Allocations["web-1"].Node, "exit_code": "1"}})
	err := v.pass(t, 40*time.Second)
	if held := v.world().Allocations["web-1"]; err != nil || held == nil || !held.ReadyAt(v.clock) || len(v.given) != 2 {
		t.Fatalf("not replaced: %v\n%s", err, v.describe())
	}
}

// What the old gateway serves has to be what the goal asks for. A host that is taken
// off the internet goes at once, wherever its route moves.
func TestOldGatewayDoesNotServeWhatNobodyWants(t *testing.T) {
	later := func(change func(*visited)) func(*visited) {
		return func(v *visited) {
			v.goal.Route.Node = "c"
			_ = v.pass(t, 2*time.Minute)
			if len(v.given) != 2 {
				t.Errorf("served by %d nodes", len(v.given))
			}
			v.goal = v.goal.Clone()
			change(v)
		}
	}
	for name, change := range map[string]func(*visited){
		"another exposure":                  func(v *visited) { v.goal.Route.Node, v.goal.Route.Exposure = "c", "tailnet" },
		"another port":                      func(v *visited) { v.goal.Route.Node, v.goal.Route.Port = "c", 80 },
		"no route":                          func(v *visited) { v.goal.Route = nil },
		"a gateway without answer":          func(v *visited) { v.goal.Route.Node = "c" },
		"another exposure later":            later(func(v *visited) { v.goal.Route.Exposure = "tailnet" }),
		"another exposure, new node lost":   later(func(v *visited) { v.lose(t, "c"); v.goal.Route.Exposure = "tailnet" }),
		"another port, and a new node lost": later(func(v *visited) { v.lose(t, "c"); v.goal.Route.Port = 80 }),
	} {
		t.Run(name, func(t *testing.T) {
			goal := servedBy("a", 2)
			goal.Route.Exposure = "public"
			v := newVisited(t, goal, linked(lossWorld()))
			v.observe(t, Evidence{Kind: EvidenceApprovalGranted, Target: "route", ExpiresAt: v.clock.Add(24 * time.Hour),
				Observed: map[string]string{"goal": goal.ID, "scope": "public-route", "issued_by": "ops"}})
			v.watched(t)
			silent := map[string]bool{"c": true, "a": name == "a gateway without answer"}
			v.answers = func(snapshot RouteSnapshot) (bool, string) { return !silent[v.route().Node], "no answer" }
			_ = v.pass(t, 2*time.Minute)
			v.goal = v.goal.Clone()
			change(v)
			_ = v.pass(t, 3*time.Minute)
			if _, still := v.given["a/"+routeHost]; still {
				t.Fatalf("the old gateway goes on: %+v", v.route())
			}
		})
	}
}

// A gateway that comes back after its route has moved on knows copies that may be gone.
// It hands nothing over, also if the next one does not answer yet.
func TestLostGatewayDoesNotServeOnAfterItsReturn(t *testing.T) {
	v := newVisited(t, spreadRoute(2), linked(lossWorld()))
	v.watched(t)
	v.answers = func(RouteSnapshot) (bool, string) { return v.route().Node == "a", "no answer" }
	v.lose(t, "a")
	_ = v.pass(t, 2*NodeFailureGrace)
	v.restore(t, "a")
	_ = v.pass(t, 3*time.Minute)
	if _, still := v.given["a/"+routeHost]; still || v.route().Node == "a" {
		t.Fatalf("it goes on: %+v", v.route())
	}
}

// Nobody comes to a node that is gone, so an update has nothing to wait for.
func TestUpdateDoesNotWaitForAnOldGatewayThatIsLost(t *testing.T) {
	v := newVisited(t, servedBy("c", 2), linked(lossWorld()))
	v.watched(t)
	v.goal = v.goal.Clone()
	v.goal.Route.Node = "a"
	v.settle(t, "with both")
	v.lose(t, "c")
	v.goal.Workload.Image = version(2)
	_ = v.pass(t, 6*time.Minute)
	for id, held := range v.world().Allocations {
		if held.Image != version(2) || !held.ReadyAt(v.clock) {
			t.Errorf("%s was not updated: %s", id, v.describe())
		}
	}
}

// Nodes that carry nothing for each other: a copy goes where the gateway reaches it,
// and an update that has no room there does without a stand-in elsewhere.
func TestCopiesGoWhereTheNamedNodeReachesThem(t *testing.T) {
	v := newVisited(t, servedBy("c", 1), lossWorld())
	v.settle(t, "at first")
	v.wantBehind(t, "one copy", "c: c/web-0")
	// Room for one copy and no more.
	node := v.fleet.MemoryExecutor.world.Nodes["c"]
	node.Capacity = node.Used
	v.goal = v.goal.Clone()
	v.goal.Workload.Image = version(2)
	v.settle(t, "after an update without room")
	v.wantBehind(t, "after the update", "c: c/web-0")

	v.goal.Workload.Replicas = 2
	_ = v.pass(t, 3*time.Minute)
	if len(v.world().Allocations) != 1 || !v.said(`the gateway on node "c", which serves route`) {
		t.Fatalf("a second copy: %s", v.describe())
	}
	action := Action{ID: "x", Kind: ActionCreateAllocation, Target: "web-1", Workload: "web", Node: "a"}
	if err := validateCreateAllocation(v.goal, v.world(), action); err == nil || !strings.Contains(err.Error(), "does not reach") {
		t.Fatalf("the kernel says %v", err)
	}
}

func TestRouteNodeThatCannotServe(t *testing.T) {
	for node, want := range map[string]string{
		"b":       "reaches no node with a copy that serves",
		"retired": "which is not in the inventory",
	} {
		t.Run(node, func(t *testing.T) {
			v := newVisited(t, spreadRoute(1), lossWorld())
			v.watched(t)
			v.goal = v.goal.Clone()
			v.goal.Route.Node = node
			if err := v.pass(t, 2*time.Minute); err == nil || !v.said(want) {
				t.Errorf("%v, and nothing says %q", err, want)
			}
			// Whoever served it goes on, because nobody took over.
			v.wantBehind(t, "in the meantime", "a: a/web-0")
			// It is told of new copies until then, and an update goes through.
			v.goal.Workload.Image = version(2)
			_ = v.pass(t, handoverTime+5*time.Minute)
			if held := v.world().Allocations["web-0"]; held == nil || held.Image != version(2) || !held.ReadyAt(v.clock) ||
				len(v.world().Allocations) != 1 {
				t.Errorf("not updated: %s", v.describe())
			}
			v.unbroken(t, "all the time")
		})
	}
}

// A copy that may run on one node only has to fit beside its own stand-in there, however
// it is meant to be spread.
func TestLoneCopyMovesToTheOnlyNodeAllowed(t *testing.T) {
	v := newVisited(t, spreadRoute(1), linked(lossWorld()))
	v.watched(t)
	v.goal = v.goal.Clone()
	v.goal.Constraints.AllowedNodes = []string{"b"}
	v.settle(t, "after the change")
	v.want(t, "after the change", "b/web-0")
	v.unbroken(t, "the move")
	// Several copies are spread as before.
	v.goal.Constraints.AllowedNodes = nil
	v.goal.Workload.Replicas = 3
	v.settle(t, "with three copies")
	if domains := DomainOccupancy(v.world(), "web"); len(domains) != 3 {
		t.Fatalf("spread over %v", domains)
	}
}

func TestOnlyTheNamedNodeGetsTheRoute(t *testing.T) {
	v := newVisited(t, servedBy("a", 2), linked(lossWorld()))
	v.watched(t)
	world := v.engine.observedWorld()
	snapshot := routeSnapshot(v.goal, world, "b")
	err := validatePublishRoute(v.goal, world, Action{ID: "x", Kind: ActionPublishRoute, Target: routeHost,
		Workload: "web", Node: "b", Port: 443, Exposure: "tailnet", Route: &snapshot})
	if err == nil || !strings.Contains(err.Error(), `on node "a" and not on "b"`) {
		t.Fatalf("the kernel says %v", err)
	}
}

// Everything at once: updates, new sizes, other nodes for the route, gateways that take
// their time to answer, and measurements that fail. Every gateway that was given
// something has to have an answer for it.
func TestMovesAtAnyMomentMissNoRequest(t *testing.T) {
	eachSeed(t, 60, func(t *testing.T, seed uint64) {
		random := rand.New(rand.NewPCG(seed, 11))
		goal := servedBy("a", 1+random.IntN(3))
		if random.IntN(2) == 0 {
			goal.Workload.Placement = nil
		}
		v := newVisited(t, goal, linked(lossWorld()))
		v.slow = random.IntN(2) == 0
		v.watched(t)
		slow := map[string]time.Time{}
		v.answers = func(RouteSnapshot) (bool, string) {
			return !v.clock.Before(slow[v.route().Node]), "the gateway has no certificate for this name"
		}
		v.takes = time.Duration(random.IntN(20)) * time.Second
		for n := 2; n < 10; n++ {
			v.goal = v.goal.Clone()
			switch random.IntN(4) {
			case 0:
				v.goal.Workload.Replicas = 1 + random.IntN(3)
			case 1:
				v.goal.Workload.Image = version(random.IntN(n))
			default:
				node := []string{"a", "b", "c", ""}[random.IntN(4)]
				v.goal.Route.Node = node
				slow[node] = v.clock.Add(time.Duration(random.IntN(300)) * time.Second)
			}
			v.advance(time.Duration(5+random.IntN(40)) * time.Second)
			if random.IntN(3) == 0 {
				v.mute[fmt.Sprintf("web-%d", random.IntN(3))] = 1 + random.IntN(3)
			}
			_ = v.run(t)
		}
		v.goal.Workload.Image, v.goal.Route.Node = version(20), "c"
		if err := v.pass(t, 40*time.Minute); err != nil {
			t.Fatalf("seed %d: %v\n%s", seed, err, v.describe())
		}
		v.unbroken(t, fmt.Sprintf("seed %d", seed))
		if route := v.route(); route.Node != "c" || len(route.Leftover) != 0 || len(v.given) != 1 {
			t.Fatalf("seed %d: %+v, served by %d nodes", seed, route, len(v.given))
		}
	})
}
