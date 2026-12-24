package control

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

const routeHost = "app.example.com"

func routeGoal(replicas int) Goal {
	goal := recoveryGoal(replicas, 0)
	goal.Route = &RouteSpec{Host: routeHost, Port: 443, Exposure: "tailnet"}
	return goal
}

// gatewayFleet adds to a fleet what each node's gateway was given, and answers
// a route probe from that.
type gatewayFleet struct {
	*lossHarness
	given map[string]RouteSnapshot // by node and host
	sent  []string
	// addresses counts the ones given out.
	addresses int
	// answers, when set, overrules what a request through a gateway finds.
	answers func(RouteSnapshot) (bool, string)
}

func newGatewayFleet(t *testing.T, goal Goal, world World) *gatewayFleet {
	t.Helper()
	g := &gatewayFleet{lossHarness: newLossHarness(t, goal, world), given: map[string]RouteSnapshot{}}
	g.engine.Executor = g
	prober := NewMeasuredProber(g, map[string]ProbeTarget{})
	prober.Now = func() time.Time { return g.clock }
	g.engine.WithProbers(prober)
	return g
}

func (g *gatewayFleet) Reachable(action Action) error { return g.fleet.Reachable(action) }

func (g *gatewayFleet) Execute(action Action) (Evidence, error) {
	evidence, err := g.fleet.Execute(action)
	if err != nil {
		return evidence, err
	}
	switch action.Kind {
	case ActionAttachNetwork:
		// No address is given out twice, as after a real replacement.
		g.addresses++
		evidence.Observed["address"] = fmt.Sprintf("10.42.0.%d", g.addresses)
	case ActionPublishRoute:
		g.given[action.Node+"/"+action.Target] = *action.Route
		g.sent = append(g.sent, action.Node)
	case ActionRemoveRoute:
		delete(g.given, action.Node+"/"+action.Target)
	}
	return evidence, nil
}

func (g *gatewayFleet) ObserveReadiness(target ProbeTarget) (bool, map[string]string, error) {
	if target.Kind != ProbeRoute || g.fleet.down[target.Node] {
		return g.fleet.ObserveReadiness(target)
	}
	snapshot, held := g.given[target.Node+"/"+target.Host]
	if !held {
		return false, map[string]string{"node": target.Node, "problem": "not published here"}, nil
	}
	answered, problem := false, "502"
	for _, endpoint := range snapshot.Endpoints {
		copied := g.world().Allocations[endpoint.Allocation]
		if copied != nil && copied.Phase == AllocationRunning && copied.Address == endpoint.Address {
			answered, problem = true, ""
		}
	}
	if g.answers != nil {
		answered, problem = g.answers(snapshot)
	}
	return answered, map[string]string{"node": target.Node, "problem": problem,
		"fingerprint": snapshot.Fingerprint()}, nil
}

func (g *gatewayFleet) route() *Route { return g.world().Routes[routeHost] }

func (g *gatewayFleet) settle(t *testing.T, when string) {
	t.Helper()
	if err := g.pass(t, 5*time.Minute); err != nil {
		t.Fatalf("%s: %v\n%s", when, err, g.describe())
	}
}

// A replaced copy has a new address. The gateway has to learn it, although the
// goal, the host, and the node are what they were.
func TestGatewayLearnsAReplacedCopy(t *testing.T) {
	g := newGatewayFleet(t, routeGoal(1), lossWorld())
	g.settle(t, "at first")
	before := g.given["a/"+routeHost].Endpoints
	if len(before) != 1 || len(g.sent) != 1 {
		t.Fatalf("sent %d times, with %+v", len(g.sent), before)
	}

	g.goal.Workload.Image = strings.Replace(spreadImage, "33", "44", 1)
	g.settle(t, "after an update")
	after := g.given["a/"+routeHost].Endpoints
	if len(after) != 1 || after[0].Address != g.world().Allocations["web-0"].Address {
		t.Fatalf("the gateway has %+v, the copy is at %s", after, g.world().Allocations["web-0"].Address)
	}
	if before[0].Address == after[0].Address {
		t.Fatal("the new copy has the address of the old one, so this shows nothing")
	}
}

// A published route satisfies nothing until a request through it is answered,
// and the reason it is not reaches the operator.
func TestUnansweredRouteDoesNotMeetTheGoal(t *testing.T) {
	g := newGatewayFleet(t, routeGoal(1), lossWorld())
	g.answers = func(RouteSnapshot) (bool, string) { return false, "no certificate for this host" }
	if err := g.pass(t, 2*time.Minute); err == nil {
		t.Fatal("a route nobody gets an answer from satisfied the goal")
	}
	if len(g.sent) != 1 {
		t.Fatalf("a route the gateway has was sent %d times", len(g.sent))
	}
	if !slices.ContainsFunc(g.engine.Events, func(event Event) bool {
		return event.Type == EventProposalDenied && strings.Contains(event.Message, "no certificate for this host")
	}) {
		t.Fatal("nothing says why the route does not answer")
	}
	g.answers = nil
	g.settle(t, "once it answers")

	// What was measured expires. A gateway nobody can ask any more is not
	// remembered as answering.
	g.fleet.down["a"] = true
	g.advance(2 * DefaultReadinessTTL)
	if routeServed(g.goal, g.engine.observedWorld()) {
		t.Fatal("an expired measurement still counts")
	}
}

// A gateway that lost what it was given gets it again, without anything about
// the goal or its copies having changed.
func TestGatewayThatForgotIsGivenTheRouteAgain(t *testing.T) {
	g := newGatewayFleet(t, routeGoal(2), lossWorld())
	g.settle(t, "at first")
	node := g.route().Node
	delete(g.given, node+"/"+routeHost)
	g.settle(t, "after the gateway forgot")
	if _, held := g.given[node+"/"+routeHost]; !held || len(g.sent) != 2 {
		t.Fatalf("held %t, sent %d times", held, len(g.sent))
	}
}

// Losing one of two copies takes it out of the gateway, and losing both leaves
// the gateway what it had: there is nothing better to give it.
func TestGatewayFollowsReadiness(t *testing.T) {
	goal := routeGoal(2)
	goal.Constraints.AllowedNodes = []string{"a"}
	goal.Workload.NodeLoss = NodeLossWait
	g := newGatewayFleet(t, goal, lossWorld())
	g.settle(t, "at first")
	if got := len(g.given["a/"+routeHost].Endpoints); got != 2 {
		t.Fatalf("%d copies in the gateway", got)
	}
	unready := func(id string) {
		g.observe(t, Evidence{Kind: EvidenceAllocationReady, Target: id, ExpiresAt: g.clock.Add(time.Minute),
			Observed: map[string]string{"ready": "false", "node": "a"}})
	}
	unready("web-1")
	world := g.world()
	actions := staleRoute(goal, world)
	if len(actions) != 1 || len(actions[0].Route.Endpoints) != 1 {
		t.Fatalf("one of two copies is ready, proposed %+v", actions)
	}
	if err := validatePublishRoute(goal, world, actions[0]); err != nil {
		t.Fatalf("a served route cannot be narrowed to what is ready: %v", err)
	}
	unready("web-0")
	if actions := staleRoute(goal, g.world()); len(actions) != 0 {
		t.Fatalf("nothing is ready, proposed %+v", actions)
	}
}

// What the goal no longer asks for is not served any longer either.
func TestDroppedRouteIsRemoved(t *testing.T) {
	for name, change := range map[string]func(*Goal){
		"no route":     func(goal *Goal) { goal.Route = nil },
		"another host": func(goal *Goal) { goal.Route.Host = "new.example.com" },
	} {
		t.Run(name, func(t *testing.T) {
			g := newGatewayFleet(t, routeGoal(1), lossWorld())
			g.settle(t, "at first")
			g.goal = g.goal.Clone()
			change(&g.goal)
			if goalAchieved(g.goal, g.engine.observedWorld()) {
				t.Fatal("met while the old host is still served")
			}
			g.settle(t, "after the change")
			want := map[string]bool{"no route": false, "another host": true}[name]
			if _, old := g.given["a/"+routeHost]; old || g.route() != nil {
				t.Fatalf("the old host is still served: %+v", g.route())
			}
			if _, served := g.given["a/new.example.com"]; served != want {
				t.Fatalf("new host served: %t", served)
			}
		})
	}
}

// A route that moved off a lost node is taken from that node's gateway once it
// is back, and until then it is not forgotten.
func TestRouteIsRemovedWhereItMovedFrom(t *testing.T) {
	g := newGatewayFleet(t, routeGoal(1), lossWorld())
	g.settle(t, "at first")
	g.lose(t, "a")
	if err := g.pass(t, 2*NodeFailureGrace); err != nil {
		t.Fatalf("%v\n%s", err, g.describe())
	}
	if route := g.route(); route.Node == "a" || !slices.Equal(route.Leftover, []string{"a"}) {
		t.Fatalf("after the loss: %+v", route)
	}
	// Dropping the route while the node is away must not lose track of it.
	g.goal = g.goal.Clone()
	g.goal.Route = nil
	g.settle(t, "without a route")
	if route := g.route(); route == nil || route.Node != "a" {
		t.Fatalf("the gateway of the lost node is forgotten: %+v", route)
	}
	g.restore(t, "a")
	g.settle(t, "after the return")
	if len(g.given) != 0 || g.route() != nil {
		t.Fatalf("still served: %v, %+v", g.given, g.route())
	}
}

// History from before publication and reachability were told apart claims more
// than was measured. The route is kept, and sent and measured once.
func TestRouteFromOldHistoryIsSentAgain(t *testing.T) {
	g := newGatewayFleet(t, routeGoal(1), lossWorld())
	g.settle(t, "at first")
	g.observe(t, Evidence{Kind: EvidenceRouteReachable, Target: routeHost, Observed: map[string]string{
		"workload": "web", "port": "443", "exposure": "tailnet", "node": "a"}})
	if route := g.route(); route.Workload != "web" || route.ReachableAt(g.clock) {
		t.Fatalf("%+v", route)
	}
	g.settle(t, "after the upgrade")
	if len(g.sent) != 2 {
		t.Fatalf("sent %d times", len(g.sent))
	}
}

// Only the kernel says which addresses a gateway forwards to.
func TestKernelRendersTheRouteItself(t *testing.T) {
	g := newGatewayFleet(t, routeGoal(2), lossWorld())
	g.fleet.rejects[ActionPublishRoute] = true
	_ = g.pass(t, time.Minute)
	world := g.world()
	proposed := staleRoute(g.goal, world)
	if len(proposed) != 1 {
		t.Fatalf("proposed %+v", proposed)
	}
	if err := validatePublishRoute(g.goal, world, proposed[0]); err != nil {
		t.Fatal(err)
	}
	for name, change := range map[string]func(*Action){
		"no snapshot":      func(a *Action) { a.Route = nil },
		"another address":  func(a *Action) { a.Route.Endpoints[0].Address = "169.254.169.254" },
		"one more":         func(a *Action) { a.Route.Endpoints = append(a.Route.Endpoints, Endpoint{Address: "10.0.0.1"}) },
		"weights":          func(a *Action) { a.Route.Weighted = []WeightedEndpoint{{Weight: 1}} },
		"a node without":   func(a *Action) { a.Node = "c" },
		"an unknown node":  func(a *Action) { a.Node = "z" },
		"another workload": func(a *Action) { a.Workload = "db" },
	} {
		action := staleRoute(g.goal, world)[0]
		change(&action)
		if err := validatePublishRoute(g.goal, world, action); err == nil {
			t.Errorf("%s: authorized", name)
		}
	}
	remove := Action{ID: "x", Kind: ActionRemoveRoute, Target: routeHost, Workload: "web", Node: "a"}
	if err := validateRemoveRoute(g.goal, world, remove); err == nil {
		t.Error("removed a route that is not there")
	}
	publishRoute(&world, Route{Host: routeHost, Workload: "web", Node: "a"})
	if err := validateRemoveRoute(g.goal, world, remove); err == nil {
		t.Error("removed the route the goal asks for")
	}
	world.Routes[routeHost].Workload = "db"
	unrouted := g.goal
	unrouted.Route = nil
	if err := validateRemoveRoute(unrouted, world, remove); err == nil {
		t.Error("removed the route of another workload")
	}
}

// Following a copy to its new address on the same node opens nothing new, so
// an approval that has lapsed since does not leave a public host pointing at
// an address that is gone. Opening it anywhere else needs a new one.
func TestLapsedApprovalStillFollowsTheCopy(t *testing.T) {
	goal := routeGoal(1)
	goal.Route.Exposure = "public"
	g := newGatewayFleet(t, goal, lossWorld())
	g.observe(t, Evidence{Kind: EvidenceApprovalGranted, Target: "route", ExpiresAt: g.clock.Add(time.Hour),
		Observed: map[string]string{"goal": goal.ID, "scope": "public-route", "issued_by": "ops"}})
	g.settle(t, "at first")
	g.advance(2 * time.Hour)
	delete(g.given, "a/"+routeHost)
	g.settle(t, "after the approval lapsed")

	action := Action{ID: "p", Kind: ActionPublishRoute, Target: routeHost, Workload: "web",
		Node: "b", Port: 443, Exposure: "public"}
	if err := validatePublishRoute(goal, g.engine.observedWorld(), action); err == nil ||
		!strings.Contains(err.Error(), "approval") {
		t.Fatalf("opened on another node: %v", err)
	}
}

// A measurement that repeats the last one is taken over without a record, and
// one that contradicts it is not.
func TestOnlyChangesOfARouteAreRecorded(t *testing.T) {
	world := lossWorld()
	world.normalize()
	at := time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC)
	publishRoute(&world, Route{Host: routeHost, Workload: "web", Node: "a", Fingerprint: "f"})
	projector, err := NewDurableProjector(world, nil)
	if err != nil {
		t.Fatal(err)
	}
	measured := func(reachable, fingerprint, problem string, after time.Duration) Evidence {
		return Evidence{Kind: EvidenceRouteReachable, Target: routeHost, ObservedAt: at.Add(after),
			ExpiresAt: at.Add(after + time.Minute), Observed: map[string]string{
				"reachable": reachable, "fingerprint": fingerprint, "problem": problem, "node": "a"}}
	}
	if projector.ExtendReadiness(measured("true", "f", "", 0)) {
		t.Fatal("the first measurement was not recorded")
	}
	if err := projector.Project(measured("true", "f", "", 0)); err != nil {
		t.Fatal(err)
	}
	revision := projector.World().Revision
	if !projector.ExtendReadiness(measured("true", "f", "", 30*time.Second)) {
		t.Fatal("a repeated measurement has to be recorded")
	}
	if route := projector.World().Routes[routeHost]; !route.ReachableAt(at.Add(80 * time.Second)) {
		t.Fatalf("not prolonged: %+v", route)
	}
	for name, evidence := range map[string]Evidence{
		"no answer":        measured("false", "f", "502", time.Minute),
		"another snapshot": measured("true", "g", "", time.Minute),
	} {
		if projector.ExtendReadiness(evidence) {
			t.Errorf("%s: taken over without a record", name)
		}
	}
	if err := projector.Project(measured("false", "f", "502", time.Minute)); err != nil {
		t.Fatal(err)
	}
	if !projector.ExtendReadiness(measured("false", "f", "no certificate", time.Minute)) ||
		projector.World().Routes[routeHost].Problem != "no certificate" {
		t.Fatal("the operator is told an outdated reason")
	}
	if got := projector.World().Revision; got != revision+1 {
		t.Fatalf("revision moved from %d to %d", revision, got)
	}
	if err := projector.Project(Evidence{Kind: EvidenceRouteReachable, Target: "other",
		Observed: map[string]string{"reachable": "true"}}); err == nil {
		t.Fatal("measured a route that was never published")
	}
}

// Only the node that serves a route can vouch for it.
func TestRouteIsMeasuredWhereItIsServed(t *testing.T) {
	world := lossWorld()
	world.normalize()
	publishRoute(&world, Route{Host: routeHost, Workload: "web", Node: "a", Fingerprint: "f"})
	check := Check{Kind: CheckRouteReachable, Target: routeHost, Want: "true"}
	evidence := Evidence{Kind: EvidenceRouteReachable, Target: routeHost, Observed: map[string]string{"node": "b"}}
	if err := admitProbe(world, check, evidence); err == nil {
		t.Fatal("another node vouched for the route")
	}
	evidence.Observed["node"] = "a"
	if err := admitProbe(world, check, evidence); err != nil {
		t.Fatal(err)
	}
	publish := Action{Kind: ActionPublishRoute, Target: routeHost}
	if err := AdmitActionEvidence(publish, evidence); err == nil {
		t.Fatal("whoever published the route also declared it reachable")
	}
}
