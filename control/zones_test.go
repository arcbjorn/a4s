package control

import (
	"fmt"
	"math/rand/v2"
	"testing"
	"time"
)

// slowZone works the zone of a node out the long way: every goal is asked in full about every
// copy, and every name is looked up by itself. It is what zones has to agree with.
func slowZone(world World, goals []Goal, node string) ServiceZone {
	gateways := gatewaysTo(world, goals, node)
	leaving := make(map[string]bool)
	for _, goal := range goals {
		for id := range superseded(goal, world) {
			leaving[id] = true
		}
	}
	policed := make(map[string]bool)
	for _, goal := range goals {
		policed[goal.Workload.Name] = goal.Workload.Policy != nil
	}
	named := make(map[string]*Allocation)
	for id, allocation := range world.Allocations {
		host := world.Nodes[allocation.Node]
		if leaving[id] || policed[allocation.Workload] && (host == nil || host.FirewallMissing != "" || host.PolicyFingerprint == "") {
			continue
		}
		named[id] = allocation
	}
	world.Allocations = named
	ports := WorkloadPorts(goals)
	zone := ServiceZone{Node: node, Records: map[string][]ResolvedEndpoint{}, Peers: servicePeers(world), Gateways: gateways, Aliases: serviceAliases(goals)}
	for workload := range BuildDirectory(world, ports) {
		if endpoints := Resolve(world, ports, workload, node); len(endpoints) > 0 {
			zone.Records[ServiceName(workload)] = endpoints
		}
	}
	return zone
}

// randomShared makes a world in which everything that decides about a name happens: updates that
// are half done, copies beyond the count, nodes that are emptied, away, or without a firewall,
// measurements that ran out, routes, and goals that are paused, or whose workload is a job.
func randomShared(random *rand.Rand) (World, []Goal) {
	now := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	pick := func(of int) bool { return random.IntN(of) == 0 }
	world := World{ObservedAt: now, Nodes: map[string]*Node{}, Allocations: map[string]*Allocation{}, Routes: map[string]*Route{}}
	nodes := 1 + random.IntN(4)
	for i := range nodes {
		id := fmt.Sprintf("n%d", i)
		node := &Node{ID: id, Healthy: !pick(6), Cordoned: pick(6), Capacity: Resources{CPUMillis: 4000, MemoryMB: 4096}, Identity: "key-" + id}
		if !pick(4) {
			node.Address, node.GatewayPort = fmt.Sprintf("100.64.0.%d", i+1), 7444
		}
		if !pick(4) {
			node.PolicyFingerprint = "some"
		}
		if pick(8) {
			node.FirewallMissing = FirewallAbsent
		}
		node.ResolverMissing, node.CordonAutomatic = pick(10), pick(3)
		world.Nodes[id] = node
	}
	images := []string{testImageA, testImageB}
	var goals []Goal
	for i := range 1 + random.IntN(6) {
		name := fmt.Sprintf("w%d", i)
		goal := Goal{APIVersion: APIVersion, ID: name, Workload: WorkloadSpec{
			Name: name, Image: images[random.IntN(2)], Replicas: 1 + random.IntN(3), Port: 8080, Resources: Resources{CPUMillis: 100, MemoryMB: 128},
		}}
		if pick(3) {
			goal.Workload.Policy = &NetworkPolicy{}
		}
		if pick(8) {
			goal.Workload.Schedule = &Schedule{Once: true}
		}
		if pick(5) {
			goal.Constraints.AllowedNodes = []string{"n0"}
		}
		if pick(4) {
			goal.Route = &RouteSpec{Host: name + ".example.com", Port: 443, Exposure: "tailnet", Node: fmt.Sprintf("n%d", random.IntN(nodes))}
			world.Routes[goal.Route.Key()] = &Route{Host: goal.Route.Host, Workload: name, Port: 443, Node: goal.Route.Node}
		}
		goals = append(goals, goal)
		for replica := range random.IntN(goal.Workload.Replicas + 2) {
			copied := &Allocation{
				ID: AllocationID(name, replica), Workload: name, Replica: replica, Node: fmt.Sprintf("n%d", random.IntN(nodes)),
				Image: images[random.IntN(2)], Resources: goal.Workload.Resources, Port: 8080, Phase: AllocationRunning,
				Ready: !pick(4), Address: fmt.Sprintf("10.42.%d.%d", i, replica+2), ReadySince: now.Add(-time.Hour),
				ReadyExpiresAt: now.Add(time.Duration(random.IntN(60)-15) * time.Second), Draining: pick(12), CreatedAt: now.Add(-time.Hour),
			}
			if pick(10) {
				copied.Phase = AllocationStopped
			}
			world.Allocations[copied.ID] = copied
		}
	}
	return world, goals
}

var (
	testImageA = "registry.example/app@sha256:" + fmt.Sprintf("%064d", 1)
	testImageB = "registry.example/app@sha256:" + fmt.Sprintf("%064d", 2)
)

func TestZonesAreWhatTheyWere(t *testing.T) {
	leaving, named, seeds := 0, 0, uint64(20_000)
	if testing.Short() {
		seeds = 4000
	}
	for seed := range seeds {
		world, goals := randomShared(rand.New(rand.NewPCG(seed, 1)))
		world = world.WithGoals(goals)
		zones := newZones(world, goals)
		for _, id := range sortedNames(world.Nodes) {
			want, got := slowZone(world, goals, id), zones.of(id)
			if got.Fingerprint() != want.Fingerprint() {
				t.Fatalf("seed %d, node %s:\n got %+v\nwant %+v", seed, id, got, want)
			}
			named += len(want.Records)
		}
		for _, goal := range goals {
			gone := superseded(goal, world)
			leaving += len(gone)
			var copies []*Allocation
			for _, allocation := range world.Allocations {
				if allocation.Workload == goal.Workload.Name {
					copies = append(copies, allocation)
				}
			}
			if allStay(goal, world, copies) && len(gone) > 0 {
				t.Fatalf("seed %d: %s loses %v, and allStay says that nothing leaves", seed, goal.ID, gone)
			}
		}
	}
	// Otherwise it would have compared nothing with nothing.
	if leaving < 1000 || named < 10_000 {
		t.Fatalf("only %d copies left and %d names were given", leaving, named)
	}
}
