package control

import (
	"fmt"
	"maps"
	"slices"
	"time"
)

// Unverified stands in for the fingerprint of something a node held before it
// connected again. It equals no digest, so the node is sent the current state
// and has to report it.
const Unverified = "unverified"

// Why a node that was sent a policy does not enforce it.
const (
	FirewallAbsent    = "absent"
	FirewallRehearses = "rehearses"
)

// forgetInstalled drops what this node was believed to have installed.
//
// Names and firewall rules are held by the node's own processes and by its
// kernel, and neither has to survive a restart. The control plane cannot tell
// a dropped connection from a reboot, so after either one it asks again.
// Sending a node what it already has changes nothing there.
func (n *Node) forgetInstalled() {
	if n.ZoneFingerprint != "" {
		n.ZoneFingerprint = Unverified
	}
	if n.PolicyFingerprint != "" {
		n.PolicyFingerprint = Unverified
	}
	n.ResolverMissing = false
	n.FirewallMissing = ""
}

// PolicyUnenforced reports that a node cannot enforce the policy a goal
// declares. The workload runs there without it, so the goal is not met.
type PolicyUnenforced struct {
	Workload string
	Node     string
	Why      string
}

func (e *PolicyUnenforced) Error() string {
	why := "has no firewall"
	if e.Why == FirewallRehearses {
		why = "only rehearses its firewall"
	}
	return fmt.Sprintf("node %q %s, so the network policy of workload %q is not enforced there",
		e.Node, why, e.Workload)
}

// nodePolicy renders the one policy a node should enforce, from every goal that
// declares one. The network agent proposes it and the kernel renders it again to
// authorize the proposal, so both sides must derive it identically; that is why
// it lives in one place.
//
// It holds the workloads that do not run on this node as well. A copy placed
// here is then filtered before its process starts, and where copies run changes
// nothing about what the nodes hold.
func nodePolicy(goal Goal, world World, node string) (CompiledPolicy, error) {
	goals := world.sharing(goal)
	ports := WorkloadPorts(goals)
	var policies []NetworkPolicy
	for _, each := range goals {
		if each.Workload.Policy == nil {
			continue
		}
		policy := *each.Workload.Policy
		policy.Workload = each.Workload.Name
		if _, err := CompilePolicies(world, ports, []NetworkPolicy{policy}, node); err != nil {
			if each.Workload.Name == goal.Workload.Name {
				return CompiledPolicy{}, err
			}
			// Another goal's mistake must not keep this one from being
			// filtered, nor open that workload: it is denied everything.
			policy = NetworkPolicy{Workload: each.Workload.Name}
		}
		policies = append(policies, policy)
	}
	return CompilePolicies(world, ports, policies, node)
}

// checkFiltered refuses to put a copy of a workload with a policy on a node that
// does not hold the current one. The node installs the rules before the process
// starts, so a copy that gets past this is never open, not even for a moment.
func checkFiltered(goal Goal, world World, id string) error {
	if goal.Workload.Policy == nil {
		return nil
	}
	node := world.Nodes[id]
	if node == nil {
		return fmt.Errorf("node %q does not exist", id)
	}
	if node.FirewallMissing != "" {
		return &PolicyUnenforced{Workload: goal.Workload.Name, Node: id, Why: node.FirewallMissing}
	}
	compiled, err := nodePolicy(goal, world, id)
	if err != nil {
		return fmt.Errorf("network policy of workload %q: %w", goal.Workload.Name, err)
	}
	if node.PolicyFingerprint != compiled.Fingerprint() {
		return fmt.Errorf("node %q does not hold the current network policy yet", id)
	}
	return nil
}

// policedNodes lists the reachable nodes that run a copy of this goal's
// workload, which is where its policy has to hold.
func policedNodes(goal Goal, world World) []string {
	var nodes []string
	for id, node := range world.Nodes {
		if !node.Healthy {
			continue
		}
		for _, allocation := range world.Allocations {
			if allocation.Workload == goal.Workload.Name && allocation.Node == id &&
				allocation.Phase != AllocationStopped {
				nodes = append(nodes, id)
				break
			}
		}
	}
	slices.Sort(nodes)
	return nodes
}

// policyEnforced reports whether every reachable node running this goal's
// workload has reported enforcing the policy the goals imply now. A goal that
// declares no policy asks for nothing.
func policyEnforced(goal Goal, world World) bool {
	if goal.Workload.Policy == nil {
		return true
	}
	for _, id := range policedNodes(goal, world) {
		compiled, err := nodePolicy(goal, world, id)
		if err != nil || world.Nodes[id].PolicyFingerprint != compiled.Fingerprint() {
			return false
		}
	}
	return true
}

// nodeZone renders every service name one node's resolver should answer, from
// all the goals that run something, shared by the agent that proposes the zone
// and the kernel that authorizes it.
func nodeZone(goal Goal, world World, node string) ServiceZone {
	return newZones(world, world.sharing(goal)).of(node)
}

// ServiceZone renders the names one node should answer, from the goals this
// world was given. See WithGoals.
func (w World) ServiceZone(node string) ServiceZone { return newZones(w, w.goals).of(node) }

// zones renders the zones of all nodes from one view of the world. What serves is the same
// for each of them and is worked out once: with many workloads on many nodes, that is most
// of the work.
type zones struct {
	// all is the world as it is, and named without the copies that get no name.
	all, named World
	goals      []Goal
	directory  map[string]Service
	peers      map[string]ServicePeer
	aliases    map[string]string
	// shared are the names that several workloads have together.
	shared map[string]Service
}

// newZones leaves out the copies that run without the policy their goal
// declares. The zone is published on behalf of whichever goal notices that it
// is out of date, so the goal concerned holding back would not be enough.
//
// A node that had rules and has connected again since is not one of them: it is
// sent the rules at once, and a name must not vanish with every reconnect.
func newZones(world World, goals []Goal) *zones {
	made := &zones{all: world, named: withoutSuperseded(world, goals...), goals: goals}
	policed := make(map[string]bool)
	for _, goal := range goals {
		policed[goal.Workload.Name] = goal.Workload.Policy != nil
	}
	named := make(map[string]*Allocation, len(world.Allocations))
	for id, allocation := range made.named.Allocations {
		if policed[allocation.Workload] {
			host := world.Nodes[allocation.Node]
			if host == nil || host.FirewallMissing != "" || host.PolicyFingerprint == "" {
				continue
			}
		}
		named[id] = allocation
	}
	made.named.Allocations = named
	made.directory = BuildDirectory(made.named, WorkloadPorts(goals))
	made.shared = sharedServices(made.directory, goals)
	maps.Copy(made.directory, replicaServices(made.named, goals, WorkloadPorts(goals)))
	made.peers, made.aliases = servicePeers(made.named), serviceAliases(goals)
	return made
}

func (z *zones) of(node string) ServiceZone {
	zone := serviceZone(z.named, z.directory, z.peers, node)
	zone.Gateways, zone.Aliases = gatewaysTo(z.all, z.goals, node), z.aliases
	for name, service := range z.shared {
		// Only here: another node could not be told which workload is meant.
		if here := slices.DeleteFunc(resolveFrom(z.named, service, node), func(e ResolvedEndpoint) bool { return !e.Local }); len(here) > 0 {
			zone.Records[name] = here
		}
	}
	return zone
}

// lapsing returns the workloads with a running copy that was last measured
// serving, where that measurement has run out, or is about to.
//
// It is the difference between a service that is known to be down and one that
// nobody has asked lately. Shared state is computed from both, and one goal's
// long pull must not take the names of every other service off the nodes.
func lapsing(world World) map[string]bool {
	soon, found := world.Now().Add(DefaultReadinessTTL/2), make(map[string]bool)
	for _, allocation := range world.Allocations {
		if allocation.Phase == AllocationRunning && allocation.Ready && !allocation.ReadyAt(soon) {
			found[allocation.Workload] = true
		}
	}
	return found
}

// At returns the world as it is judged at a later moment. Whatever expires in
// between has expired. Reading an older moment than the last observation would
// bring back what has already run out, so the clock never goes backwards.
func (w World) At(now time.Time) World {
	if now.After(w.ObservedAt) {
		w.ObservedAt = now.UTC()
	}
	return w
}
