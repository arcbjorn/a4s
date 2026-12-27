package control

import (
	"fmt"
	"sort"
	"strings"
	"time"
)

// Node lifecycle: taking a machine out of service without a human.
//
// A node that has gone bad has to stop attracting work and then give up the work
// it holds. In a cluster with an operator watching, that is a person running two
// commands. Here it has to be a decision an agent can propose and the kernel can
// authorize, which means it has to be expressible as typed actions with
// deterministic policy behind them.
//
// The split matters: cordoning is reversible and cheap, so an agent may do it on
// measured evidence alone. Evacuation is neither, so it reuses the existing stop
// and delete actions and inherits every gate already on them, including the
// approval a stateful workload requires before its data moves.

// ControlPlaneLocal reports whether an action is settled by the control plane
// itself rather than by a node.
//
// Cordoning changes scheduling intent, which exists only in the control plane's
// world. Dispatching it would ask a node to attest to a fact it cannot observe,
// and worse, the usual reason to cordon a node is that it has stopped
// answering: an evacuation that required the failing node's cooperation would
// be unavailable exactly when it is needed.
//
// Giving up on a replica of a lost node, and taking it back, are decisions of
// the same sort. They change what the control plane counts on and nothing else.
func (k ActionKind) ControlPlaneLocal() bool {
	switch k {
	case ActionCordonNode, ActionUncordonNode, ActionAbandonAllocation, ActionReclaimAllocation,
		ActionBeginInit:
		return true
	}
	return false
}

// LocalEvidence renders the observation a ControlPlaneLocal action produces.
//
// Both the in-memory and remote executors call this rather than each building
// the evidence themselves, so the simulated and real control planes cannot
// record a node leaving service in two different shapes.
func LocalEvidence(action Action) (Evidence, error) {
	if action.Target == "" {
		return Evidence{}, fmt.Errorf("%s requires a target", action.Kind)
	}
	node, kind := action.Target, ""
	switch action.Kind {
	case ActionBeginInit:
		return initEvidence(action)
	case ActionCordonNode:
		kind = EvidenceNodeCordoned
	case ActionUncordonNode:
		kind = EvidenceNodeUncordoned
	case ActionAbandonAllocation:
		node, kind = action.Node, EvidenceAllocationAbandoned
	case ActionReclaimAllocation:
		node, kind = action.Node, EvidenceAllocationReclaimed
	default:
		return Evidence{}, fmt.Errorf("%s is not settled by the control plane", action.Kind)
	}
	if node == "" {
		return Evidence{}, fmt.Errorf("%s requires a node", action.Kind)
	}
	observed := map[string]string{"node": node, "reason": action.Reason}
	if action.Kind == ActionCordonNode || action.Kind == ActionUncordonNode {
		// Only agents act through here. What an operator decides is recorded by
		// the server, and does not carry this.
		observed["automatic"] = "true"
	}
	return Evidence{Kind: kind, Target: action.Target, Observed: observed}, nil
}

// Schedulable reports whether a node may receive new allocations.
//
// Health and cordon are both required, and they are checked together everywhere
// placement happens so the two cannot drift into meaning different things in
// different callers.
func (n *Node) Schedulable() bool {
	return n != nil && n.Healthy && !n.Cordoned
}

// cordon takes a node out of service.
//
// A cordon the control plane places leaves an operator's as it is. Taking it
// over would let the control plane lift it afterwards.
func (n *Node) cordon(reason string, automatic bool) {
	if automatic && n.Cordoned && !n.CordonAutomatic {
		return
	}
	n.Cordoned, n.CordonReason, n.CordonAutomatic = true, reason, automatic
}

// uncordon returns a node to service.
//
// The control plane lifts only its own cordon. The kernel has checked that
// already, but an operator may have cordoned the node since.
func (n *Node) uncordon(automatic bool) {
	if automatic && !n.CordonAutomatic {
		return
	}
	n.Cordoned, n.CordonReason, n.CordonAutomatic = false, "", false
}

// validateCordonNode authorizes taking a node out of service.
//
// Cordoning is permitted even on a node that is already cordoned, because the
// action is a statement of intent rather than a transition: a retry after an
// ambiguous failure must not be refused, which is the same idempotency every
// other action here has.
func validateCordonNode(_ Goal, world World, action Action) error {
	if action.Target == "" {
		return fmt.Errorf("cordon requires a node")
	}
	if _, ok := world.Nodes[action.Target]; !ok {
		return fmt.Errorf("node %q does not exist", action.Target)
	}
	return nil
}

// validateUncordonNode authorizes an agent to return a node to service.
//
// Only the control plane's own cordon may be lifted this way, and only once what
// it was for is over: the node answers again and holds no abandoned copies. An
// operator's cordon is somebody's decision about the machine, which the machine
// answering does not overturn. Operators lift cordons through the server and not
// through this.
func validateUncordonNode(_ Goal, world World, action Action) error {
	if action.Target == "" {
		return fmt.Errorf("uncordon requires a node")
	}
	node, ok := world.Nodes[action.Target]
	if !ok {
		return fmt.Errorf("node %q does not exist", action.Target)
	}
	if !node.Cordoned {
		// Already in service, which is what a retry finds.
		return nil
	}
	if !node.CordonAutomatic {
		return fmt.Errorf("node %q was cordoned by an operator, and only an operator may lift that", action.Target)
	}
	if !node.Healthy {
		return fmt.Errorf("node %q is not answering", action.Target)
	}
	if held := AbandonedOn(world, action.Target); len(held) > 0 {
		return fmt.Errorf("node %q still holds abandoned copies of %s", action.Target, strings.Join(held, ", "))
	}
	return nil
}

// NodeEvacuation describes what draining one node would cost.
//
// It is computed rather than proposed so an operator, a planner, and an agent
// all see the same answer. Stateful allocations are listed separately because
// they are the ones that cannot simply be recreated elsewhere: their data lives
// on the node being emptied.
type NodeEvacuation struct {
	Node string `json:"node"`
	// Allocations are the live allocations that would have to be removed.
	Allocations []string `json:"allocations,omitempty"`
	// Stateful lists the subset holding durable data. Each needs an operator
	// decision before its allocation is destroyed, because recreating it
	// elsewhere is a data move rather than a reschedule.
	Stateful []string `json:"stateful,omitempty"`
	// Abandoned lists copies the node may still be running although they were
	// given up on. They are removed once it answers and their replacements are
	// serving.
	Abandoned []string `json:"abandoned,omitempty"`
	// Staying lists replicas that belong to this node, see Placement.EveryNode. A cordon does
	// not move them. They run until the machine is turned off, and again once it is back.
	Staying []string `json:"staying,omitempty"`
}

// Empty reports whether the node holds nothing that needs moving.
func (e NodeEvacuation) Empty() bool { return len(e.Allocations) == 0 && len(e.Abandoned) == 0 }

// PlanEvacuation reports what still runs on a node. It takes the goals from the world, see
// WithGoals.
func PlanEvacuation(world World, nodeID string) NodeEvacuation {
	evacuation := NodeEvacuation{Node: nodeID, Abandoned: AbandonedOn(world, nodeID)}
	staying := make(map[string]bool)
	for _, goal := range world.goals {
		staying[goal.Workload.Name] = goal.everyNode()
	}
	for _, allocation := range world.Allocations {
		if allocation.Node != nodeID || allocation.Phase == AllocationStopped {
			continue
		}
		if staying[allocation.Workload] {
			evacuation.Staying = append(evacuation.Staying, allocation.ID)
			continue
		}
		evacuation.Allocations = append(evacuation.Allocations, allocation.ID)
		if allocation.Stateful {
			evacuation.Stateful = append(evacuation.Stateful, allocation.ID)
		}
	}
	sort.Strings(evacuation.Staying)
	sort.Strings(evacuation.Allocations)
	sort.Strings(evacuation.Stateful)
	return evacuation
}

// NodeFailureGrace is how long a node may be out of contact before the control
// plane treats it as failed rather than away.
//
// Losing contact stops new placement at once, and that reverses itself when the
// node answers again. Past the grace the node is cordoned and its stateless work
// is replaced elsewhere. The grace keeps that for machines that have a problem,
// so a daemon upgrade, a reboot, or a restart of the server itself does not move
// the work of a node that was about to come back.
const NodeFailureGrace = 5 * time.Minute

// FailedNodes lists nodes that have been unhealthy for longer than
// NodeFailureGrace and are not yet cordoned, in a stable order. A node declared
// unhealthy, with no time attached, has no outage to wait out and is included.
//
// This is the input to automatic cordoning. A node already cordoned is excluded
// so the decision is made once rather than re-proposed every round.
func FailedNodes(world World) []string {
	now := world.Now()
	var failed []string
	for id, node := range world.Nodes {
		if outageElapsed(node, now) && !node.Cordoned {
			failed = append(failed, id)
		}
	}
	sort.Strings(failed)
	return failed
}
