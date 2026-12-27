package control

import (
	"cmp"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"
)

func version(n int) string {
	return strings.Replace(spreadImage, "33", fmt.Sprintf("%02d", 40+n), 1)
}

// visited is a fleet with somebody calling the service all the time, through its
// gateway and by its name. After every single action it notes whether they were
// still being sent to something that runs.
type visited struct {
	*gatewayFleet
	live   map[string]string // address and port by running copy
	next   map[string]string // address by copy that is prepared
	zones  map[string]ServiceZone
	bad    map[string]bool // images that start and never serve
	slow   bool            // the first look after a start comes too early
	fresh  map[string]bool
	mute   map[string]int // looks at a copy that get no answer from the node
	down   string         // a copy that runs and does not serve
	takes  time.Duration  // how long every action takes
	most   int
	missed []string
}

func newVisited(t *testing.T, goal Goal, world World) *visited {
	t.Helper()
	v := &visited{gatewayFleet: newGatewayFleet(t, goal, world), live: map[string]string{},
		next: map[string]string{}, zones: map[string]ServiceZone{}, bad: map[string]bool{},
		fresh: map[string]bool{}, mute: map[string]int{}}
	v.engine.Executor = v
	prober := NewMeasuredProber(v, map[string]ProbeTarget{})
	prober.Now = func() time.Time { return v.clock }
	v.engine.WithProbers(prober)
	return v
}

func (v *visited) Execute(action Action) (Evidence, error) {
	evidence, err := v.gatewayFleet.Execute(action)
	if err != nil {
		return evidence, err
	}
	key := CopyKey(action.Node, action.Target)
	switch action.Kind {
	case ActionAttachNetwork:
		v.next[key] = evidence.Observed["address"]
	case ActionStartAllocation:
		v.live[key] = Endpoint{Address: v.next[key], Port: v.world().Allocations[action.Target].Port}.HostPort()
		v.fresh[action.Target] = v.slow
	case ActionStopAllocation, ActionDeleteAllocation, ActionRemoveAbandoned:
		delete(v.live, key)
	case ActionPublishZone:
		v.zones[action.Node] = *action.Zone
	}
	v.most = max(v.most, len(v.live))
	v.visit(string(action.Kind) + " " + action.Target)
	v.advance(v.takes)
	return evidence, nil
}

// visit calls every address a caller could be given at this moment. One that
// nothing answers at is a failed request, even while others would work.
func (v *visited) visit(when string) {
	running := make(map[string]bool)
	for _, address := range v.live {
		running[address] = true
	}
	call := func(who, address string) {
		if !running[address] {
			v.missed = append(v.missed, fmt.Sprintf("after %s, %s reaches nothing at %s", when, who, address))
		}
	}
	for at, snapshot := range v.given {
		gateway, _, _ := strings.Cut(at, "/")
		for _, endpoint := range snapshot.Endpoints {
			call("a visitor through "+at, endpoint.HostPort())
		}
		// A node that turns a request away costs nothing, as long as another takes it.
		if !slices.ContainsFunc(snapshot.Endpoints, func(endpoint Endpoint) bool {
			return endpoint.Node == gateway || slices.Contains(v.zones[endpoint.Node].Gateways[snapshot.Workload], gateway)
		}) {
			v.missed = append(v.missed, fmt.Sprintf("after %s, nobody lets a visitor through %s in", when, at))
		}
	}
	for node, zone := range v.zones {
		for name, records := range zone.Records {
			for _, record := range records {
				if record.Local {
					call("a caller of "+name+" on "+node, Endpoint{Address: record.Address, Port: record.Port}.HostPort())
				}
			}
		}
	}
}

func (v *visited) ObserveReadiness(target ProbeTarget) (bool, map[string]string, error) {
	if v.mute[target.Allocation] > 0 {
		v.mute[target.Allocation]--
		return false, nil, fmt.Errorf("the node is busy")
	}
	if target.Kind != ProbeRoute {
		held := v.world().Allocations[target.Allocation]
		if held == nil || held.Port != target.Port || v.bad[held.Image] || v.down == target.Allocation || v.fresh[target.Allocation] {
			v.fresh[target.Allocation] = false
			return false, map[string]string{"node": target.Node}, nil
		}
	}
	return v.gatewayFleet.ObserveReadiness(target)
}

// pass starts every run with nothing remembered about what to measure, as the
// server does.
func (v *visited) pass(t *testing.T, d time.Duration) error {
	t.Helper()
	var err error
	for ; d > 0; d -= 20 * time.Second {
		clear(v.engine.probeTargets)
		err = v.gatewayFleet.pass(t, 20*time.Second)
	}
	return err
}

func (v *visited) settle(t *testing.T, when string) {
	t.Helper()
	if err := v.pass(t, 5*time.Minute); err != nil {
		t.Fatalf("%s: %v\n%s", when, err, v.describe())
	}
}

// watched forgets what happened while the service was first brought up.
func (v *visited) watched(t *testing.T) {
	t.Helper()
	v.settle(t, "at first")
	v.missed, v.most = nil, 0
}

func (v *visited) unbroken(t *testing.T, when string) {
	t.Helper()
	if len(v.missed) > 0 {
		t.Fatalf("%s: %d failed calls, first: %s", when, len(v.missed), v.missed[0])
	}
}

// oneNode has room for as many copies as asked.
func oneNode(copies int) World {
	world := spreadWorld(map[string]string{"a": ""})
	size := recoveryGoal(1, 0).Workload.Resources
	world.Nodes["a"].Capacity = Resources{CPUMillis: size.CPUMillis * copies, MemoryMB: size.MemoryMB * copies}
	return world
}

// Whatever changed about a service with one copy, somebody who calls it all the
// time notices nothing.
func TestUpdateOfOneCopyMissesNoRequest(t *testing.T) {
	changes := map[string]func(*Goal){
		"image":    func(g *Goal) { g.Workload.Image = version(1) },
		"settings": func(g *Goal) { g.Workload.Env = []EnvVar{{Name: "CHANGED", Value: "yes"}} },
		"port":     func(g *Goal) { g.Workload.Port++ },
		"size":     func(g *Goal) { g.Workload.Resources.MemoryMB /= 2 },
	}
	for name, change := range changes {
		for _, slow := range []bool{false, true} {
			for where, world := range map[string]World{"one node": oneNode(2), "three nodes": lossWorld()} {
				t.Run(fmt.Sprintf("%s, slow %v, %s", name, slow, where), func(t *testing.T) {
					v := newVisited(t, routeGoal(1), world)
					v.slow = slow
					v.watched(t)
					change(&v.goal)
					v.settle(t, "after the change")
					v.unbroken(t, "during the change")
					// It ends where it was, as the same allocation, and alone.
					v.want(t, "after the change", "a/web-0")
					world := v.world()
					if held := world.Allocations["web-0"]; len(world.Allocations) != 1 || !held.runs(v.goal.Workload) {
						t.Fatalf("not the version asked for: %s", v.describe())
					}
					if world.Nodes["a"].Used != v.goal.Workload.Resources {
						t.Fatalf("the update leaked capacity: %+v", world.Nodes["a"].Used)
					}
					if v.most != 2 || slices.ContainsFunc(v.sent, func(node string) bool { return node != "a" }) {
						t.Fatalf("up to %d copies at once, routes sent to %v", v.most, v.sent)
					}
				})
			}
		}
	}
}

// Where the update has to go to another node, the route goes with it, and the
// gateway it has left lets go of the old copy before that one is stopped.
func TestUpdateOfOneCopyMovesWithItsRoute(t *testing.T) {
	for name, change := range map[string]func(*visited){
		"no room":     func(v *visited) { v.goal.Workload.Image = version(1) },
		"not allowed": func(v *visited) { v.goal.Constraints.AllowedNodes = []string{"b"} },
	} {
		t.Run(name, func(t *testing.T) {
			world := lossWorld()
			delete(world.Nodes, "c")
			world.Nodes["a"].Capacity = recoveryGoal(1, 0).Workload.Resources
			goal := routeGoal(1)
			goal.Constraints.AllowedNodes = []string{"a"}
			v := newVisited(t, goal, world)
			v.watched(t)
			v.goal.Constraints.AllowedNodes = nil
			change(v)
			v.settle(t, "after the change")
			v.unbroken(t, "during the change")
			v.want(t, "after the change", "b/web-0")
			if route := v.route(); route.Node != "b" || len(route.Leftover) != 0 || len(v.given) != 1 {
				t.Fatalf("route %+v, held by %d gateways", route, len(v.given))
			}
		})
	}
}

// A version that never serves, or cannot even be fetched, takes nothing away. The
// next one goes through, and going back needs no restart at all.
func TestBrokenUpdateOfOneCopyLeavesItServing(t *testing.T) {
	setups := map[string]func(*visited){
		"never ready":       func(v *visited) { v.bad[version(1)] = true },
		"cannot be fetched": func(v *visited) { v.fleet.rejects[ActionPullImage] = true },
		"cannot be started": func(v *visited) { v.fleet.rejects[ActionStartAllocation] = true },
	}
	for name, breaks := range setups {
		for _, back := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, back %v", name, back), func(t *testing.T) {
				v := newVisited(t, routeGoal(1), oneNode(2))
				v.watched(t)
				first := v.goal.Workload
				breaks(v)
				// Another port as well: the old copy must not be asked there.
				v.goal.Workload.Image = version(1)
				v.goal.Workload.Port++
				if err := v.pass(t, 30*time.Minute); err == nil {
					t.Fatal("a version nobody can reach counts as delivered")
				}
				if held := v.world().Allocations["web-0"]; held == nil || !held.ReadyAt(v.clock) || held.Image != first.Image {
					t.Fatalf("the version that worked is gone:\n%s", v.describe())
				}
				starts := v.fleet.starts
				clear(v.fleet.rejects)
				v.goal.Workload.Image = version(2)
				if back {
					v.goal.Workload = first
				}
				v.settle(t, "with a version that works")
				v.unbroken(t, "all along")
				v.want(t, "in the end", "a/web-0")
				if back && v.fleet.starts != starts {
					t.Fatal("going back to what was running started it again")
				}
			})
		}
	}
}

// Starting a second copy can take the machine long enough for the first to miss a
// measurement. That is no reason to stop it.
func TestOneMissedMeasurementDuringAnUpdate(t *testing.T) {
	v := newVisited(t, routeGoal(1), oneNode(2))
	v.watched(t)
	v.bad[version(1)] = true
	v.goal.Workload.Image = version(1)
	_ = v.pass(t, 40*time.Second)
	v.want(t, "while the new version starts", "a/web-0", "a/web-1")
	v.fresh["web-0"] = true
	_ = v.pass(t, 20*time.Second)
	v.want(t, "after one missed measurement", "a/web-0", "a/web-1")
	clear(v.bad)
	v.settle(t, "once the new version serves")
	v.unbroken(t, "all along")
}

// The reason an update waits has to reach the operator.
func TestWaitingUpdateSaysWhy(t *testing.T) {
	v := newVisited(t, routeGoal(1), oneNode(2))
	v.watched(t)
	v.bad[version(1)] = true
	v.goal.Workload.Image = version(1)
	_ = v.pass(t, 2*time.Minute)
	if !slices.ContainsFunc(v.engine.Events, func(e Event) bool {
		return strings.Contains(e.Message, `"web-0" keeps serving until "web-1" is ready`)
	}) {
		t.Fatalf("no word of it:\n%s", v.describe())
	}
}

// Where nothing fits beside the copy, or nothing may run beside it, stopping it
// first is the only way to update. Where nothing fits at all it keeps running.
func TestUpdateOfOneCopyWithoutAStandIn(t *testing.T) {
	setups := map[string]struct {
		copies int
		change func(*visited)
	}{
		"no room":              {1, func(*visited) {}},
		"cluster ceiling":      {2, func(v *visited) { v.engine.Kernel.Policy.MaxAllocations = 1 }},
		"must never run twice": {2, func(v *visited) { v.goal.Workload.NodeLoss = NodeLossWait }},
	}
	for name, setup := range setups {
		t.Run(name, func(t *testing.T) {
			v := newVisited(t, routeGoal(1), oneNode(setup.copies))
			setup.change(v)
			v.watched(t)
			v.goal.Workload.Image = version(1)
			v.settle(t, "after the change")
			v.want(t, "after the change", "a/web-0")
			if v.most != 1 {
				t.Fatalf("%d copies ran at once", v.most)
			}
		})
	}
	t.Run("nowhere at all", func(t *testing.T) {
		v := newVisited(t, routeGoal(1), oneNode(1))
		v.watched(t)
		v.goal.Workload.Resources.MemoryMB *= 2
		if err := v.pass(t, 10*time.Minute); err == nil {
			t.Fatal("a goal that fits nowhere was reported met")
		}
		v.unbroken(t, "with a change that fits nowhere")
		v.want(t, "with a change that fits nowhere", "a/web-0")
	})
}

// The kernel holds to all of this by itself, whatever an agent proposes.
func TestKernelProtectsTheOnlyCopy(t *testing.T) {
	v := newVisited(t, routeGoal(1), oneNode(3))
	v.watched(t)
	kernel := v.engine.Kernel
	stop := func(id string) error {
		world := v.engine.observedWorld()
		return kernel.Authorize(RolloutAgent{}.Descriptor(), v.goal, world, Proposal{
			ID: "p", AgentID: "rollout-agent", GoalID: v.goal.ID, BasedOnRevision: world.Revision,
			Actions: []Action{{ID: "stop", Kind: ActionStopAllocation, Target: id, Workload: "web", Node: "a"}},
		})
	}
	create := func(replica int) error {
		world := v.engine.observedWorld()
		w := v.goal.Workload
		world.Nodes["a"].Images = map[string]bool{w.Image: true}
		return kernel.Authorize(PlacementAgent{}.Descriptor(), v.goal, world, Proposal{
			ID: "p", AgentID: "placement-agent", GoalID: v.goal.ID, BasedOnRevision: world.Revision,
			Actions: []Action{{ID: "create", Kind: ActionCreateAllocation, Target: AllocationID("web", replica),
				Workload: "web", Node: "a", Image: w.Image, Replica: replica, Resources: w.Resources, Port: w.Port}},
		})
	}
	want := func(what string, err error, text string) {
		t.Helper()
		if text == "" && err != nil || text != "" && (err == nil || !strings.Contains(err.Error(), text)) {
			t.Fatalf("%s: got %v, want %q", what, err, text)
		}
	}
	want("a stand-in nobody needs", create(1), "outside goal")
	v.goal.Workload.Image = version(1)
	want("the only copy", stop("web-0"), "until a new copy runs beside it")
	want("a stand-in", create(1), "")
	want("a second stand-in", create(2), "outside goal")

	// Stop the update at the moment the new one serves and nobody was told.
	v.engine.Agents = []Agent{PlacementAgent{}}
	_ = v.pass(t, time.Minute)
	want("the stand-in itself", stop("web-1"), "one of the copies that requests go to")
	want("a copy the gateway still has", stop("web-0"), "may still send requests")
	v.engine.Agents = []Agent{NetworkAgent{}}
	_ = v.pass(t, time.Minute)
	want("a copy that is relieved", stop("web-0"), "")
	v.fleet.MemoryExecutor.world.Nodes["a"].ZoneFingerprint = "older"
	want("a copy a name still leads to", stop("web-0"), "may still answer with the address")
	v.unbroken(t, "all along")
}

// A node lost in the middle of an update costs what it always costs, and nothing
// is left behind when it returns.
func TestNodeLostDuringAnUpdate(t *testing.T) {
	for _, at := range []ActionKind{ActionCreateAllocation, ActionStartAllocation, ActionStopAllocation, ActionDeleteAllocation} {
		t.Run(string(at), func(t *testing.T) {
			v := newVisited(t, routeGoal(1), lossWorld())
			v.watched(t)
			v.goal.Workload.Image = version(1)
			v.fleet.after[at] = func() { v.fleet.down["a"] = true }
			_ = v.run(t)
			delete(v.fleet.after, at)
			v.lose(t, "a")
			if err := v.pass(t, NodeFailureGrace+5*time.Minute); err != nil {
				t.Fatalf("not replaced elsewhere: %v\n%s", err, v.describe())
			}
			v.restore(t, "a")
			v.settle(t, "once the node is back")
			v.want(t, "once the node is back", "b/web-0")
			if world := v.world(); len(world.Abandoned) != 0 || world.Nodes["a"].Used != (Resources{}) {
				t.Fatalf("left behind: %+v, used %+v", world.Abandoned, world.Nodes["a"].Used)
			}
		})
	}
}

// Fewer replicas and a new version at once: the copies beyond the count go too,
// instead of serving the old version for ever.
func TestScalingDownWithANewVersion(t *testing.T) {
	for from := 2; from <= 4; from++ {
		for to := 1; to < from; to++ {
			t.Run(fmt.Sprintf("%d to %d", from, to), func(t *testing.T) {
				v := newVisited(t, routeGoal(from), oneNode(5))
				v.watched(t)
				v.goal.Workload.Image, v.goal.Workload.Replicas = version(1), to
				if err := v.pass(t, 30*time.Minute); err != nil {
					t.Fatalf("%v\n%s", err, v.describe())
				}
				for id, held := range v.world().Allocations {
					if held.Image != version(1) || held.Replica >= to {
						t.Errorf("%s is still there with %s", id, held.Image[27:32])
					}
				}
			})
		}
	}
}

// Every goal renders the names of all of them, so what counts as superseded may
// not depend on whether a goal is seen as accepted or as rolled back.
func TestSupersededIsTheSameForEveryGoal(t *testing.T) {
	v := newVisited(t, routeGoal(1), oneNode(2))
	v.watched(t)
	first := v.goal.Workload.Image
	v.engine.Agents = []Agent{PlacementAgent{}}
	v.goal.Workload.Image = version(1)
	_ = v.pass(t, time.Minute)
	world := v.engine.observedWorld()
	world.Approvals["back"] = &Approval{ID: "back", GoalID: v.goal.ID, Scope: "rollback", Granted: true,
		Subject: version(1), Rollback: first, rollbackWorkload: "web"}
	rolledBack, _, compensating := CompensatedGoal(v.goal, world)
	if !compensating {
		t.Fatal("the rollback does not apply, so this shows nothing")
	}
	accepted, driven := superseded(v.goal, world), superseded(rolledBack, world)
	if !accepted["web-1"] || !driven["web-1"] || accepted["web-0"] || driven["web-0"] {
		t.Fatalf("as accepted %v, as driven %v", accepted, driven)
	}
}

// An update is undone, or the next version comes, just when the stand-in with the one
// that failed serves. If the goal's settings change as well, then neither copy is up to
// date. It is still the copy from before that keeps the requests.
func TestStandInOfAFailedImageGoesFirst(t *testing.T) {
	for _, then := range []string{"undone", "undone with other settings", "undone and the next version"} {
		t.Run(then, func(t *testing.T) {
			v := newVisited(t, followed(1, ImageUpdate{Tag: "latest", Trial: Duration(time.Minute)}), oneNode(3))
			v.watched(t)
			update := func(n int) {
				if !v.offer(t, "latest", version(n)) {
					t.Fatalf("version %d is not tried", n)
				}
			}
			agents := v.engine.Agents
			v.engine.Agents = []Agent{PlacementAgent{}}
			update(1)
			_ = v.pass(t, time.Minute)
			v.engine.Agents = agents

			v.goal = v.goal.Undone(v.clock)
			if then != "undone" {
				v.goal.Workload.Resources.MemoryMB++
			}
			if then == "undone and the next version" {
				update(2)
			}
			world := v.engine.observedWorld()
			if serving := servingAllocations(v.goal, world); serving != 2 {
				t.Fatalf("%d copies serve, so this shows nothing", serving)
			}
			if leaving := superseded(v.goal, world); !leaving["web-1"] || leaving["web-0"] {
				t.Fatalf("no more requests for %v", leaving)
			}
			if then != "undone" {
				if first := driftedAllocations(v.goal, world)[0].ID; first != "web-1" {
					t.Fatalf("%s is replaced first", first)
				}
			}
			v.settle(t, then)
			v.unbroken(t, then)
			for id, held := range v.world().Allocations {
				if held.Image != v.goal.Workload.Image || id != "web-0" {
					t.Errorf("%s runs %s", id, held.Image[27:32])
				}
			}
		})
	}
}

// The server ends while a copy is started, and the goal has moved on when it is back. The
// copy runs and nobody was told, and a node deletes nothing that runs.
func TestCopyThatRunsUnnoticedIsReplaced(t *testing.T) {
	for _, change := range []string{"image", "cordon"} {
		t.Run(change, func(t *testing.T) {
			h := newLossHarness(t, routeGoal(1), lossWorld())
			unheard := errors.New("the answer was lost")
			h.engine.Executor = executing(func(action Action) (Evidence, error) {
				evidence, err := h.fleet.Execute(action)
				if action.Kind == ActionStartAllocation {
					return Evidence{}, cmp.Or(err, unheard)
				}
				return evidence, err
			})
			_ = h.run(t)
			held := h.world().Allocations["web-0"]
			if held == nil || held.Phase != AllocationCreated || len(h.fleet.running) != 1 {
				t.Fatalf("%+v, running %v, so this shows nothing", held, h.fleet.copies())
			}
			h.engine.Executor = h.fleet
			if change == "image" {
				h.goal.Workload.Image = version(1)
			} else {
				h.observe(t, Evidence{Kind: EvidenceNodeCordoned, Target: held.Node, Observed: map[string]string{"node": held.Node}})
			}
			if err := h.pass(t, 10*time.Minute); err != nil {
				t.Fatalf("%v\n%s", err, h.describe())
			}
		})
	}
}

// The kernel asks for that stop whatever an agent proposes. A copy without a network was
// never started, so it has nothing to stop.
func TestKernelWantsWhatMayRunStopped(t *testing.T) {
	goal, world := routeGoal(1), lossWorld()
	held := &Allocation{ID: "web-0", Workload: "web", Node: "a", Image: spreadImage, Phase: AllocationCreated}
	world.Allocations = map[string]*Allocation{held.ID: held}
	action := Action{Target: held.ID, Workload: "web", Node: "a"}
	for _, address := range []string{"", "10.42.0.1"} {
		held.Address = address
		stop, remove := validateStopAllocation(goal, world, action), validateDeleteAllocation(goal, world, action)
		if started := address != ""; (stop == nil) != started || (remove == nil) == started {
			t.Errorf("address %q: stop %v, delete %v", address, stop, remove)
		}
	}
}

// executing is a fleet that carries out actions in its own way.
type executing func(Action) (Evidence, error)

func (e executing) Execute(action Action) (Evidence, error) { return e(action) }

// Changes that come at any moment, some of them broken, one on top of the other.
func TestUpdatesAtAnyMomentMissNoRequest(t *testing.T) {
	eachSeed(t, 150, func(t *testing.T, seed uint64) {
		random := rand.New(rand.NewPCG(seed, 1))
		v := newVisited(t, routeGoal(1), oneNode(2+random.IntN(2)))
		v.slow = random.IntN(2) == 0
		v.watched(t)
		v.takes = time.Duration(random.IntN(25)) * time.Second
		for n := 2; n < 10; n++ {
			v.goal.Workload.Image = version(random.IntN(n))
			v.bad[version(n)] = random.IntN(3) == 0
			v.advance(time.Duration(5+random.IntN(40)) * time.Second)
			if random.IntN(3) == 0 {
				v.mute[fmt.Sprintf("web-%d", random.IntN(2))] = 1 + random.IntN(3)
			}
			_ = v.run(t)
			if v.most > 2 {
				t.Fatalf("seed %d: %d copies at once", seed, v.most)
			}
		}
		v.goal.Workload.Image = version(20)
		// Many updates in a row have to wait for the disruption budget.
		if err := v.pass(t, 30*time.Minute); err != nil {
			t.Fatalf("seed %d: %v\n%s", seed, err, v.describe())
		}
		v.unbroken(t, fmt.Sprintf("seed %d", seed))
		v.want(t, fmt.Sprintf("seed %d", seed), "a/web-0")
	})
}
