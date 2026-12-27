package control

import (
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"
)

// linked gives every node of a world what it takes to carry connections for others.
func linked(world World) World {
	for i, id := range sortedNames(world.Nodes) {
		node := world.Nodes[id]
		node.Address, node.GatewayPort, node.Identity = fmt.Sprintf("100.64.0.%d", i+1), 7443, id+"-key"
	}
	return world
}

// behind lists the copies that the gateway of the route's node was given.
func (g *gatewayFleet) behind() string {
	route := g.route()
	if route == nil {
		return "no route"
	}
	copies := []string{}
	for _, endpoint := range g.given[route.Node+"/"+route.Host].Endpoints {
		copies = append(copies, endpoint.Node+"/"+endpoint.Allocation)
	}
	return route.Node + ": " + strings.Join(copies, " ")
}

func (g *gatewayFleet) wantBehind(t *testing.T, when, want string) {
	t.Helper()
	if got := g.behind(); got != want {
		t.Fatalf("%s: the gateway is on %q, want %q", when, got, want)
	}
}

// spreadRoute is a site with one copy per node.
func spreadRoute(replicas int) Goal {
	goal := routeGoal(replicas)
	goal.Workload.Placement = &Placement{MaxPerDomain: 1}
	return goal
}

// The gateway passes requests on to every copy, and the node of a copy is told whose
// gateway may do so.
func TestGatewayIsGivenCopiesOnOtherNodes(t *testing.T) {
	v := newVisited(t, spreadRoute(2), linked(lossWorld()))
	v.watched(t)
	v.wantBehind(t, "two copies on two nodes", "a: a/web-0 b/web-1")
	for node, want := range map[string][]string{"a": nil, "b": {"a"}, "c": nil} {
		if got := v.zones[node].Gateways["web"]; !slices.Equal(got, want) {
			t.Errorf("node %s lets in the gateways of %v, want %v", node, got, want)
		}
	}
}

// A name in public DNS leads to one node. The route stays there while that node is
// there, wherever the copies go.
func TestRouteStaysWhenItsCopiesMove(t *testing.T) {
	v := newVisited(t, spreadRoute(1), linked(lossWorld()))
	v.watched(t)
	v.wantBehind(t, "at first", "a: a/web-0")
	v.fleet.MemoryExecutor.world.Nodes["a"].Cordoned = true
	v.goal.Workload.Image = version(2)
	v.settle(t, "after an update that finds no room on its node")
	v.wantBehind(t, "a copy elsewhere", "a: b/web-0")
	v.missed = nil
	v.goal.Workload.Image = version(3)
	v.settle(t, "after another update")
	v.wantBehind(t, "still elsewhere", "a: b/web-0")
	v.unbroken(t, "an update away from the gateway")
}

func TestRouteWhenANodeIsLost(t *testing.T) {
	for _, lost := range []string{"a", "b"} {
		t.Run(lost, func(t *testing.T) {
			v := newVisited(t, spreadRoute(2), linked(lossWorld()))
			v.watched(t)
			v.lose(t, lost)
			_ = v.pass(t, 2*time.Minute)
			// Long before the copy is replaced, nobody is sent to the node any more.
			v.wantBehind(t, "within the grace", map[string]string{"a": "b: b/web-1", "b": "a: a/web-0"}[lost])
			_ = v.pass(t, 2*NodeFailureGrace)
			v.wantBehind(t, "after the grace", map[string]string{"a": "b: c/web-0 b/web-1", "b": "a: a/web-0 c/web-1"}[lost])
			v.restore(t, lost)
			v.settle(t, "after the return")
			if got := v.behind(); strings.Contains(got, lost+"/") {
				t.Fatalf("the copy given up on is asked again: %q", got)
			}
		})
	}
}

// Without a way there, a copy elsewhere is as good as none, as before.
func TestCopyThatCannotBeReachedIsNotRouted(t *testing.T) {
	for name, spoil := range map[string]func(caller, owner *Node){
		"no port":              func(_, owner *Node) { owner.GatewayPort = 0 },
		"no address":           func(_, owner *Node) { owner.Address = "" },
		"no key":               func(_, owner *Node) { owner.Identity = "" },
		"no zone":              func(_, owner *Node) { owner.ResolverMissing = true },
		"a gateway without":    func(caller, _ *Node) { caller.Identity = "" },
		"a gateway that lacks": func(caller, _ *Node) { caller.ResolverMissing = true },
	} {
		v := newVisited(t, spreadRoute(2), linked(lossWorld()))
		v.watched(t)
		world := cloneWorld(v.world())
		if got := routeSnapshot(v.goal, world, "a").Endpoints; len(got) != 2 {
			t.Fatalf("at first: %+v", got)
		}
		spoil(world.Nodes["a"], world.Nodes["b"])
		if got := routeSnapshot(v.goal, world, "a").Endpoints; len(got) != 1 || got[0].Node != "a" {
			t.Errorf("%s: %+v", name, got)
		}
	}
}

// Who may forward to a node is a fact about routes, and a change of it has to get
// there like any other.
func TestZoneChangesWithTheGateways(t *testing.T) {
	v := newVisited(t, spreadRoute(2), linked(lossWorld()))
	v.watched(t)
	world := cloneWorld(v.world())
	before := nodeZone(v.goal, world, "b")
	world.Routes[routeHost].Leftover = []string{"c"}
	after := nodeZone(v.goal, world, "b")
	if !slices.Equal(after.Gateways["web"], []string{"a", "c"}) || before.Fingerprint() == after.Fingerprint() {
		t.Fatalf("%v, then %v", before.Gateways, after.Gateways)
	}
	// Missing a measurement does not end the requests that are under way.
	world.Allocations["web-1"].Ready = false
	if zone := nodeZone(v.goal, world, "b"); len(zone.Records) != 1 || zone.Gateways == nil {
		t.Fatalf("a copy that is running: %+v", zone)
	}
	world.Routes[routeHost].Workload = "another"
	if zone := nodeZone(v.goal, world, "b"); zone.Gateways != nil {
		t.Fatalf("a route to another workload opens this one: %v", zone.Gateways)
	}
}

// The node of the only copy has to know the gateway before the gateway knows the copy.
// The kernel sees to that, whatever is proposed.
func TestGatewayWaitsUntilItIsLetIn(t *testing.T) {
	v := newVisited(t, spreadRoute(2), linked(lossWorld()))
	v.watched(t)
	world := cloneWorld(v.world())
	world.Nodes["b"].ZoneFingerprint = "old"
	publish := func() error {
		snapshot := routeSnapshot(v.goal, world, "a")
		return validatePublishRoute(v.goal, world, Action{Kind: ActionPublishRoute, Target: routeHost, Workload: "web",
			Node: "a", Port: 443, Exposure: "tailnet", Route: &snapshot})
	}
	if err := publish(); err != nil {
		t.Fatalf("with another copy beside the gateway: %v", err)
	}
	delete(world.Allocations, "web-0")
	if err := publish(); err == nil {
		t.Fatal("published a route that nobody would let in")
	}
	world.Nodes["b"].ZoneFingerprint = nodeZone(v.goal, world, "b").Fingerprint()
	if err := publish(); err != nil {
		t.Fatalf("once the node knows: %v", err)
	}
}

// The share of a canary counts the copies of all nodes.
func TestCanaryAcrossNodes(t *testing.T) {
	v := canaryFleet(t, 3, linked(lossWorld()), 10, 50, 100)
	v.goal.Workload.Placement = &Placement{MaxPerDomain: 1}
	v.settle(t, "one per node")
	v.missed = nil
	v.goal.Workload.Image = version(2)
	var shares []int
	for range 200 {
		_ = v.pass(t, 20*time.Second)
		share, copies := v.share(version(2))
		if copies > 0 && (len(shares) == 0 || shares[len(shares)-1] != share) {
			shares = append(shares, share)
		}
	}
	if !slices.Contains(shares, 10) || !slices.Contains(shares, 50) || shares[len(shares)-1] != 100 || !slices.IsSorted(shares) {
		t.Fatalf("shares were %v", shares)
	}
	v.wantBehind(t, "in the end", "a: a/web-0 b/web-1 c/web-2")
	v.unbroken(t, "the canary")
}

// Updates, new sizes and nodes that come and go, at any moment. Whatever the gateway
// was given has to answer, except on a node that was just lost.
func TestChangesAcrossNodesMissNoRequest(t *testing.T) {
	eachSeed(t, 60, func(t *testing.T, seed uint64) {
		random := rand.New(rand.NewPCG(seed, 7))
		goal := routeGoal(1 + random.IntN(3))
		if random.IntN(2) == 0 {
			goal.Workload.Placement = &Placement{MaxPerDomain: 1}
		}
		v := newVisited(t, goal, linked(lossWorld()))
		v.slow = random.IntN(2) == 0
		v.watched(t)
		home := v.route().Node
		v.takes = time.Duration(random.IntN(20)) * time.Second
		for n := 2; n < 10; n++ {
			switch random.IntN(3) {
			case 0:
				v.goal.Workload.Replicas = 1 + random.IntN(3)
			default:
				v.goal.Workload.Image = version(random.IntN(n))
				v.bad[version(n)] = random.IntN(3) == 0
			}
			v.advance(time.Duration(5+random.IntN(40)) * time.Second)
			if random.IntN(3) == 0 {
				v.mute[fmt.Sprintf("web-%d", random.IntN(3))] = 1 + random.IntN(3)
			}
			_ = v.run(t)
		}
		v.goal.Workload.Image = version(20)
		if err := v.pass(t, 40*time.Minute); err != nil {
			t.Fatalf("seed %d: %v\n%s", seed, err, v.describe())
		}
		v.unbroken(t, fmt.Sprintf("seed %d", seed))
		if got := v.route().Node; got != home {
			t.Fatalf("seed %d: the route went from %s to %s", seed, home, got)
		}
		if got := len(v.given[home+"/"+routeHost].Endpoints); got != v.goal.Workload.Replicas {
			t.Fatalf("seed %d: %d copies behind the gateway, want %d", seed, got, v.goal.Workload.Replicas)
		}
	})
}
