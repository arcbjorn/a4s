package control

import (
	"cmp"
	"fmt"
	"slices"
	"sort"
	"time"
)

// MaxReplicasPerProposal bounds how many replicas one authorization may create.
//
// It bounds blast radius: a proposal that placed every replica at once would
// commit the whole workload to an image before any of it had been observed
// running.
const MaxReplicasPerProposal = 2

// DefaultMaxActions is how many actions the default policy accepts in one
// proposal. Placement plans within it, because the kernel refuses the whole of a
// proposal that is over.
const DefaultMaxActions = 8

// PlacementAgent is a deterministic reference agent. A future model-backed
// agent implements the same interface and receives no additional authority.
type PlacementAgent struct{}

func (PlacementAgent) Descriptor() AgentDescriptor {
	return AgentDescriptor{
		ID: "placement-agent", Role: "place and start workload allocations",
		Capabilities: []ActionKind{
			ActionPullImage, ActionCreateAllocation, ActionStartAllocation,
			ActionBeginInit, ActionStartInit,
		},
	}
}

func (PlacementAgent) Propose(goal Goal, world World) (Proposal, error) {
	proposal, _, err := planPlacement(goal, world)
	return proposal, err
}

// planPlacement proposes the copies that are missing. If the next one has to
// wait because its node does not hold the workload's network policy yet, that
// node is returned, and the network agent sends the policy there.
func planPlacement(goal Goal, world World) (Proposal, string, error) {
	descriptor := (PlacementAgent{}).Descriptor()
	proposal := Proposal{
		ID: fmt.Sprintf("%s-r%d", descriptor.ID, world.Revision), AgentID: descriptor.ID,
		GoalID: goal.ID, BasedOnRevision: world.Revision,
		Reasoning: "place missing replicas on healthy nodes that satisfy hard constraints and capacity",
	}
	reserved := make(map[string]Resources)
	reservedBudget := make(map[string]Budget)
	// Domain occupancy is carried across the loop so replicas placed within one
	// proposal spread against each other, not just against what was already
	// running. Recomputing it from the world each time would let a proposal put
	// its whole batch in one domain and be refused by the kernel afterwards.
	occupancy := DomainOccupancy(world, goal.Workload.Name)
	placed := 0
	var waiting error
	// A queue-backed agent workload is sized by observed demand rather than by a
	// fixed replica count, bounded by the queue's own worker ceiling.
	desiredReplicas := desiredReplicas(goal, world)
	// A job is sized by its run: what is due, less what already succeeded.
	var job *JobTerms
	var missing []int
	if goal.Workload.Schedule != nil {
		var terms JobTerms
		terms, missing = missingCopies(goal, world)
		job, desiredReplicas = &terms, terms.Completions
		if desiredReplicas > 0 {
			proposal.Reasoning = fmt.Sprintf("start the run due at %s", terms.Slot.Format(time.RFC3339))
		}
	}
	// The one copy of a service is replaced only once a stand-in serves. If none
	// fits, the rollout stops the copy first, and its slot is then just free.
	numbers := make([]int, max(0, desiredReplicas))
	for i := range numbers {
		numbers[i] = i
	}
	beyond := desiredReplicas
	nodeOf := make(map[int]string)
	if goal.everyNode() {
		numbers = replicaNumbers(goal, world)
		for id, replica := range placesByNode(goal, world) {
			nodeOf[replica] = id
		}
	}
	if beside := standIn(goal, world); beside != nil {
		numbers = append(numbers, beyond)
	} else if needsStandIn(goal, world) && theCopy(goal, world).ReadyAt(world.Now()) {
		if _, err := standInNode(goal, world); err == nil {
			numbers = append(numbers, beyond)
			proposal.Reasoning = "start the new version beside the copy that serves, which is stopped once requests go to the new one"
		}
	}
	// Copies that differ from each other do not wait for each other: what holds one of them up is
	// about its node or its data.
	apart := goal.everyNode() || goal.Workload.ownVolumes()
	for _, replica := range numbers {
		allocationID := AllocationID(goal.Workload.Name, replica)
		held := world.Allocations[allocationID]
		// A failed copy waits before it is repeated, and does not hold up the
		// others of its run.
		if job != nil && held == nil &&
			(!slices.Contains(missing, replica) || world.Backoff[allocationID].Active(world.Now())) {
			continue
		}
		// A slot is free only once what held it is gone. Proposing one the
		// rollout has yet to retire would have the kernel refuse the whole
		// proposal, and with it the replica that can be created now.
		if held != nil && !unfinished(goal, world, held) {
			continue
		}
		// One that was created and never started is finished where it is. Its
		// node may have dropped the connection, or a later step have failed.
		first := len(proposal.Actions)
		if state := world.Backoff[allocationID]; apart && state.Active(world.Now()) {
			waiting = cmp.Or(waiting, fmt.Errorf("%q failed %d times and is tried again at %s", allocationID, state.Failures, state.Until.UTC().Format(time.RFC3339)))
			continue
		}
		if held != nil {
			if checkFiltered(goal, world, held.Node) != nil {
				return proposal, held.Node, nil
			}
			if err := prepareAndStart(&proposal, goal, world, replica, held.Node, held, nil); err != nil {
				// It waits for one of its steps, which holds up no other copy.
				proposal.Actions = proposal.Actions[:first]
				waiting = cmp.Or(waiting, err)
				continue
			}
			if placed++; trimToLimit(&proposal, first) || placed >= MaxReplicasPerProposal {
				break
			}
			continue
		}
		if err := checkTurn(goal, world, replica); err != nil {
			waiting = cmp.Or(waiting, err)
			break
		}
		if apart {
			node, err := nodeFor(goal, world, replica, nodeOf[replica], reserved, reservedBudget, occupancy)
			if err != nil {
				waiting = cmp.Or(waiting, err)
				continue
			}
			nodeOf[replica] = node
		}
		node, err := world.Nodes[nodeOf[replica]], error(nil)
		if !apart {
			node, err = selectNear(goal, world, reserved, reservedBudget, occupancy)
		}
		if err != nil {
			if placed > 0 {
				// The rest can go ahead. What does not fit is reported once it
				// is all that is left.
				break
			}
			return proposal, "", err
		}
		// Durable data does not move. A workload whose volume already exists is
		// pinned to that node, whatever placement would otherwise prefer.
		if moving := volumeInFlight(goal, world, replica); moving != "" {
			// A workload must not be placed while its data is in flight. The
			// move will settle on one node, and starting before it does could
			// attach a copy that is about to be superseded.
			return proposal, "", fmt.Errorf(
				"volume %q for workload %q is being moved; wait for the handoff to finish",
				moving, goal.Workload.Name)
		}
		home, err := volumeHome(goal, world, replica)
		if err != nil {
			return proposal, "", err
		}
		if home != "" {
			pinned, ok := world.Nodes[home]
			if !ok || !pinned.Schedulable() {
				// A cordoned home node is reported the same way an unhealthy
				// one is. Both mean the data has to move before the workload
				// can run, and moving it is an approved decision rather than
				// something placement may do on its own.
				return proposal, "", fmt.Errorf(
					"volume for workload %q lives on node %q, which is not available",
					goal.Workload.replicaTitle(replica), home)
			}
			node = pinned
		}
		if checkFiltered(goal, world, node.ID) != nil {
			return proposal, node.ID, nil
		}
		devices, err := world.pickGPUs(goal.Workload, *node)
		if err != nil {
			return proposal, "", err
		}
		var pulls []string
		for index, image := range goal.Workload.images() {
			if node.Images[image] {
				continue
			}
			pullID := "pull-" + allocationID
			if index > 0 {
				pullID = fmt.Sprintf("pull-%d-%s", index, allocationID)
			}
			pulls = append(pulls, pullID)
			proposal.Actions = append(proposal.Actions, Action{
				ID: pullID, Kind: ActionPullImage, Target: image, Node: node.ID, Image: image,
			})
		}
		createID := "create-" + allocationID
		create := Action{
			ID: createID, Kind: ActionCreateAllocation, Target: allocationID,
			Workload: goal.Workload.Name, Node: node.ID, Image: goal.Workload.Image,
			Replica: replica, Resources: goal.Workload.Resources,
			Port: goal.Workload.Port, Launch: goal.Workload.LaunchSpec.action(), Job: job,
			Group: goal.Workload.carried(), Digest: goal.Workload.Digest(), DependsOn: pulls,
			GPU: goal.Workload.GPU.clone(), Devices: devices,
		}
		if runtime := goal.Workload.Runtime; runtime != nil {
			create.Budget = runtime.Budget
		}
		proposal.Actions = append(proposal.Actions, create)
		if err := prepareAndStart(&proposal, goal, world, replica, node.ID, nil, []string{createID}); err != nil {
			// An earlier copy may still be at a step that this one would repeat.
			proposal.Actions = proposal.Actions[:first]
			waiting = cmp.Or(waiting, err)
			break
		}
		if err := world.retries.held(goal.ID, world.Now(), proposal.Actions[first:]...); apart && err != nil {
			proposal.Actions = proposal.Actions[:first]
			waiting = cmp.Or(waiting, err)
			continue
		}
		if trimToLimit(&proposal, first) {
			break
		}
		reserved[node.ID] = reserved[node.ID].Add(goal.Workload.Resources)
		world = world.claimingGPUs(node.ID, allocationID, goal.Workload.GPU, devices)
		if runtime := goal.Workload.Runtime; runtime != nil {
			reservedBudget[node.ID] = reservedBudget[node.ID].Add(runtime.Budget)
		}
		occupancy[node.FailureDomain()]++
		placed++
		// Placing every missing replica in one proposal would make the blast
		// radius of a single authorization the whole workload. Batching keeps
		// each authorized mutation small and forces re-observation before the
		// next batch, which is what lets a bad image be caught after one
		// replica rather than all of them.
		if placed >= MaxReplicasPerProposal {
			break
		}
	}
	if placed == 0 {
		return proposal, "", waiting
	}
	return proposal, "", nil
}

// nodeFor finds the node for one copy that differs from the others: the one that it belongs to, the
// one with its data, or else the best of all.
func nodeFor(goal Goal, world World, replica int, assigned string, reserved map[string]Resources,
	reservedBudget map[string]Budget, occupancy map[string]int) (string, error) {

	id := AllocationID(goal.Workload.Name, replica)
	if moving := volumeInFlight(goal, world, replica); moving != "" {
		return "", fmt.Errorf("volume %q of %q is being moved; wait for the handoff to finish", moving, id)
	}
	if err := checkFamily(goal, world, replica); err != nil {
		return "", err
	}
	home, err := volumeHome(goal, world, replica)
	if err != nil {
		return "", err
	}
	if home != "" {
		if node := world.Nodes[home]; !node.Schedulable() {
			return "", fmt.Errorf("the data of %q is on node %q, which is not available", id, home)
		}
	}
	if own := cmp.Or(assigned, home); own != "" {
		only := world
		only.Nodes = map[string]*Node{own: world.Nodes[own]}
		// It has only this place, so how many are there already does not matter.
		if _, err := selectNode(goal, only, reserved, reservedBudget, nil); err != nil {
			return "", fmt.Errorf("node %q has no replica: %w", own, err)
		}
		return own, nil
	}
	node, err := selectNode(goal, world, reserved, reservedBudget, occupancy)
	if err != nil {
		return "", fmt.Errorf("%q has no node: %w", id, err)
	}
	return node.ID, nil
}

// trimToLimit cuts a proposal down to what the kernel accepts, and reports
// whether it had to. The actions of the last replica begin at first.
//
// A replica that does not fit beside an earlier one waits for the next round.
// One that needs more steps than fit in any proposal is begun, and the next
// round goes on from there.
func trimToLimit(proposal *Proposal, first int) bool {
	if len(proposal.Actions) <= DefaultMaxActions {
		return false
	}
	if first == 0 {
		first = DefaultMaxActions
	}
	proposal.Actions = proposal.Actions[:first]
	proposal.ExpectedEvidence = proposal.ExpectedEvidence[:len(proposal.ExpectedEvidence)-1]
	return true
}

// unfinished reports whether an allocation was created as the goal wants it and
// never started, on a node that can be asked to go on. A cordoned one cannot:
// starting it there would put new work on a node that is being emptied.
func unfinished(goal Goal, world World, allocation *Allocation) bool {
	node := world.Nodes[allocation.Node]
	return allocation.Phase == AllocationCreated && node.Schedulable() &&
		allocation.runs(goal.Workload) && nodeAllowed(goal.Constraints, *node) &&
		(goal.Workload.Schedule == nil || currentCopy(goal, world, allocation) == nil)
}

// prepareAndStart appends every step between creating an allocation and it
// serving, leaving out what a held one already has.
//
// A workload with init steps gets the next one of those in place of its start, and is
// started once they are over. An error says what the copy waits for, and then nothing is
// to be done for it now.
func prepareAndStart(proposal *Proposal, goal Goal, world World, replica int, node string,
	held *Allocation, created []string) error {

	allocationID := AllocationID(goal.Workload.Name, replica)
	if held == nil {
		held = &Allocation{}
	}
	startDeps := slices.Clone(created)
	// An agent's tool envelope is installed before it runs, for the same
	// reason its secrets are: an agent that started first would be deciding
	// its own capabilities during the window before the grant landed.
	if runtime := goal.Workload.Runtime; runtime != nil && len(runtime.Tools) > 0 && len(held.Tools) == 0 {
		grantID := "grant-tools-" + allocationID
		proposal.Actions = append(proposal.Actions, Action{
			ID: grantID, Kind: ActionGrantTools, Target: allocationID,
			Workload: goal.Workload.Name, Node: node,
			Tools:     append([]ToolGrant(nil), runtime.Tools...),
			DependsOn: slices.Clone(created),
		})
		startDeps = append(startDeps, grantID)
	}
	// Storage must be in place before the process starts, or the workload
	// comes up and writes to an empty directory that is not its volume.
	for _, ref := range goal.Workload.volumesOf(replica) {
		existing := world.Volumes[ref.Name]
		if held.hasVolume(ref) && existing != nil && (ref.Shared || existing.Owner == allocationID &&
			existing.Generation == held.Volumes[ref.Name]) {
			continue
		}
		volume := ref
		attachDeps := slices.Clone(created)
		if existing == nil {
			createVolumeID := "create-volume-" + ref.Name
			made := goal.Workload.newVolume(ref)
			proposal.Actions = append(proposal.Actions, Action{
				ID: createVolumeID, Kind: ActionCreateVolume, Target: ref.Name,
				Workload: goal.Workload.Name, Node: node, Volume: &made,
			})
			attachDeps = append(attachDeps, createVolumeID)
		}
		attachID := "attach-volume-" + ref.Name + "-" + allocationID
		proposal.Actions = append(proposal.Actions, Action{
			ID: attachID, Kind: ActionAttachVolume, Target: allocationID,
			Workload: goal.Workload.Name, Node: node, Volume: &volume,
			DependsOn: attachDeps,
		})
		startDeps = append(startDeps, attachID)
	}
	// Credentials must be in place before the process starts, or the
	// workload comes up without them and fails in a way that looks like an
	// application bug rather than a missing mount.
	for _, ref := range goal.Workload.Secrets {
		if held.hasSecret(ref) {
			continue
		}
		mountID := "mount-" + ref.Name + "-" + allocationID
		secret := ref
		proposal.Actions = append(proposal.Actions, Action{
			ID: mountID, Kind: ActionMountSecret, Target: allocationID,
			Workload: goal.Workload.Name, Node: node, Secret: &secret,
			DependsOn: slices.Clone(created),
		})
		startDeps = append(startDeps, mountID)
	}
	// Every workload needs its own address before it starts: to be reached
	// without contending for a host port, and to reach anything itself.
	if held.Address == "" {
		attachID := "attach-" + allocationID
		proposal.Actions = append(proposal.Actions, Action{
			ID: attachID, Kind: ActionAttachNetwork, Target: allocationID,
			Workload: goal.Workload.Name, Node: node, Port: goal.Workload.Port,
			DependsOn: slices.Clone(created),
		})
		startDeps = append(startDeps, attachID)
	}
	steps, err := nextInit(goal, world, allocationID, node, held, startDeps)
	if err != nil {
		return err
	}
	if len(steps) > 0 {
		proposal.Actions = append(proposal.Actions, steps...)
		proposal.ExpectedEvidence = append(proposal.ExpectedEvidence,
			Check{Kind: CheckInitStep, Target: allocationID, Want: "true"})
		return nil
	}
	proposal.Actions = append(proposal.Actions, Action{
		ID: "start-" + allocationID, Kind: ActionStartAllocation,
		Target: allocationID, Workload: goal.Workload.Name, Node: node,
		DependsOn: startDeps,
	})
	// What counts as started depends on the kind of workload: an agent has to
	// reach its provider with budget remaining, and a job only has to have run.
	proposal.ExpectedEvidence = append(proposal.ExpectedEvidence,
		Check{Kind: startCheck(goal), Target: allocationID, Want: "true"})
	return nil
}

func selectNode(goal Goal, world World, reserved map[string]Resources,
	reservedBudget map[string]Budget, occupancy map[string]int) (*Node, error) {

	ids := make([]string, 0, len(world.Nodes))
	for id := range world.Nodes {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	runtime := goal.Workload.Runtime
	ceiling := goal.MaxPerDomain()
	var selected *Node
	// Copies that keep data go apart while there is room for that. They are there so that one
	// of them is left when a node is not.
	apart := goal.Workload.ownVolumes()
	bestFreeMemory, beside := -1, 0
	unreachable := 0
	crowded := 0
	var unserved error
	var unfiltered *PolicyUnenforced
	var withoutGPU error
	for _, id := range ids {
		node := world.Nodes[id]
		if !node.Schedulable() || !nodeAllowed(goal.Constraints, *node) {
			continue
		}
		if ceiling > 0 && occupancy[node.FailureDomain()] >= ceiling {
			// The domain is full. Counting these separately is what lets the
			// failure say "spread" rather than "capacity", which are different
			// problems with different fixes.
			crowded++
			continue
		}
		if err := checkServedFrom(goal, world, id); err != nil {
			unserved = err
			continue
		}
		// A workload that is to be filtered does not go where nothing filters.
		if goal.Workload.Policy != nil && node.FirewallMissing != "" {
			unfiltered = &PolicyUnenforced{Workload: goal.Workload.Name, Node: id, Why: node.FirewallMissing}
			continue
		}
		used := node.Used.Add(reserved[id]).Add(goal.Workload.Resources)
		if !used.Fits(node.Capacity) {
			continue
		}
		if _, err := world.pickGPUs(goal.Workload, *node); err != nil {
			withoutGPU = cmp.Or(withoutGPU, err)
			continue
		}
		if runtime != nil {
			// An agent cannot work where its provider is unreachable, so those
			// nodes are infeasible rather than merely less preferred.
			if !node.CanReach(runtime.Provider, world.Now()) {
				unreachable++
				continue
			}
			committed := node.BudgetUsed.Add(reservedBudget[id]).Add(runtime.Budget)
			if !committed.Fits(node.BudgetCapacity) {
				continue
			}
		}
		freeMemory, others := node.Capacity.MemoryMB-used.MemoryMB, 0
		if apart {
			others = occupancy[node.FailureDomain()]
		}
		if selected == nil || others < beside || others == beside && freeMemory > bestFreeMemory {
			selected = node
			bestFreeMemory, beside = freeMemory, others
		}
	}
	if selected == nil {
		if runtime != nil && unreachable > 0 {
			return nil, fmt.Errorf(
				"no healthy node can reach provider %q with budget capacity for workload %q",
				runtime.Provider, goal.Workload.Name)
		}
		if unserved != nil {
			return nil, fmt.Errorf("no healthy node has room for workload %q where it is served: %w",
				goal.Workload.Name, unserved)
		}
		if crowded > 0 {
			return nil, fmt.Errorf(
				"every candidate failure domain already holds %d replicas of workload %q",
				ceiling, goal.Workload.Name)
		}
		if unfiltered != nil {
			return nil, unfiltered
		}
		if withoutGPU != nil {
			return nil, withoutGPU
		}
		return nil, fmt.Errorf("no healthy node satisfies placement and capacity constraints")
	}
	return selected, nil
}

type NetworkAgent struct{}

func (NetworkAgent) Descriptor() AgentDescriptor {
	return AgentDescriptor{
		ID: "network-agent", Role: "publish approved workload routes and service names",
		Capabilities: []ActionKind{ActionPublishRoute, ActionRemoveRoute, ActionPublishZone, ActionApplyPolicy},
		// Names and rules are lost with the node that held them, and they change
		// with the workloads of other goals. Neither makes a goal unmet.
		Upkeep: true, Shared: true,
	}
}

func (NetworkAgent) Propose(goal Goal, world World) (Proposal, error) {
	descriptor := (NetworkAgent{}).Descriptor()
	proposal := Proposal{
		ID: fmt.Sprintf("%s-r%d", descriptor.ID, world.Revision), AgentID: descriptor.ID,
		GoalID: goal.ID, BasedOnRevision: world.Revision,
		Reasoning: "publish the requested route only after every desired replica is ready",
	}

	// The policy goes first. A copy waits for it before it is created, and one
	// that was already running gets no name before it is filtered.
	if rules := stalePolicies(goal, world); len(rules) > 0 {
		proposal.Reasoning = "send the network policy to a node that does not hold the current one"
		proposal.Actions = rules
		return proposal, nil
	}
	// The same holds where the rules cannot be installed at all: the workload
	// runs, and gets neither a name nor a route.
	if err := policyObstacle(goal, world); err != nil {
		return proposal, err
	}

	// Service names are published independently of routes. A workload with no
	// external route still needs to be reachable by name from other workloads,
	// which is the whole point of internal service discovery.
	//
	// A pending zone does not short-circuit the route below. Returning early
	// would hide an unapproved route behind routine name publication, so an
	// operator would stop seeing the denial that explains why their route never
	// appeared.
	proposal.Actions = staleZones(goal, world)
	if len(proposal.Actions) > 0 {
		proposal.Reasoning = "publish service names to nodes whose resolver is out of date"
	}
	// Names first, then the route: a route whose backends cannot be resolved by
	// name is only half a publication.
	if route := staleRoute(goal, world); len(route) > 0 {
		proposal.Reasoning = "give the gateway the copies that serve the route now"
		proposal.Actions = append(proposal.Actions, route...)
		proposal.ExpectedEvidence = []Check{{Kind: CheckRouteReachable, Target: goal.Route.Key(), Want: "true"}}
		return proposal, nil
	}
	// Only once the route is where it belongs is it taken away elsewhere, so
	// that moving it leaves no moment in which nothing serves it.
	if unwanted := unwantedRoutes(goal, world); len(unwanted) > 0 {
		proposal.Reasoning = "stop serving hosts the goal does not ask for"
		proposal.Actions = append(proposal.Actions, unwanted...)
	}
	if len(proposal.Actions) > 0 {
		return proposal, nil
	}
	if outdated := outdatedPolicies(goal, world); len(outdated) > 0 {
		proposal.Reasoning = "bring the network policy of another node up to date"
		proposal.Actions = outdated
		return proposal, nil
	}
	// Nothing is left to do, and still nobody gets an answer.
	if err := routeObstacle(goal, world); err != nil {
		return proposal, err
	}
	if goal.Route != nil && routeInstalled(goal, world) {
		if route := world.Routes[goal.Route.Key()]; !route.ReachableAt(world.Now()) {
			return proposal, routeProblem(route)
		}
	}
	return proposal, nil
}

// stalePolicies proposes the current policy for a node that runs this workload,
// or is about to, and does not hold it. One node per round, like every other
// rollout step.
func stalePolicies(goal Goal, world World) []Action {
	if goal.Workload.Policy == nil {
		return nil
	}
	nodes := policedNodes(goal, world)
	if _, waiting, _ := planPlacement(goal, world); waiting != "" {
		nodes = append(nodes, waiting)
	}
	for _, id := range nodes {
		compiled, err := nodePolicy(goal, world, id)
		// What cannot be compiled, or cannot be enforced, is reported by
		// policyObstacle once nothing else is left to install.
		if err != nil || world.Nodes[id].FirewallMissing != "" ||
			world.Nodes[id].PolicyFingerprint == compiled.Fingerprint() {
			continue
		}
		return []Action{applyPolicy(goal, id, compiled)}
	}
	return nil
}

// policyObstacle reports why this goal's policy cannot hold on a node that
// already runs its workload.
func policyObstacle(goal Goal, world World) error {
	if goal.Workload.Policy == nil {
		return nil
	}
	for _, id := range policedNodes(goal, world) {
		if _, err := nodePolicy(goal, world, id); err != nil {
			return fmt.Errorf("network policy of workload %q: %w", goal.Workload.Name, err)
		}
		if why := world.Nodes[id].FirewallMissing; why != "" {
			return &PolicyUnenforced{Workload: goal.Workload.Name, Node: id, Why: why}
		}
	}
	return nil
}

// outdatedPolicies proposes the current policy for any node that holds another
// one. Whoever notices sends it, because the goal concerned may have dropped its
// policy and ask for nothing any more, while its workload stays cut off.
func outdatedPolicies(goal Goal, world World) []Action {
	ids := make([]string, 0, len(world.Nodes))
	for id, node := range world.Nodes {
		if node.Healthy && node.FirewallMissing == "" && node.PolicyFingerprint != "" {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	for _, id := range ids {
		compiled, err := nodePolicy(goal, world, id)
		if err != nil || world.Nodes[id].PolicyFingerprint == compiled.Fingerprint() {
			continue
		}
		return []Action{applyPolicy(goal, id, compiled)}
	}
	return nil
}

func applyPolicy(goal Goal, node string, compiled CompiledPolicy) Action {
	return Action{
		ID: "apply-policy-" + node, Kind: ActionApplyPolicy,
		Target: node, Node: node, Workload: goal.Workload.Name, Policy: &compiled,
	}
}

// staleZones proposes a zone for a node whose resolver has not yet been told
// about the currently serving endpoints.
//
// Publishing to every healthy node rather than only those running the workload
// is deliberate: a caller anywhere in the cluster must be able to resolve the
// name, including from a node that holds no replica of it. One node per round
// keeps each proposal small and lets a failure be observed before the next node
// is touched.
func staleZones(goal Goal, world World) []Action {
	directory := BuildDirectory(world, WorkloadPorts(world.sharing(goal)))
	if len(directory[goal.Workload.Name].Endpoints) == 0 {
		// Nothing is serving yet, so there is no name worth publishing.
		return nil
	}

	nodes := make([]string, 0, len(world.Nodes))
	for id, node := range world.Nodes {
		if node.Healthy && !node.ResolverMissing {
			nodes = append(nodes, id)
		}
	}
	sort.Strings(nodes)

	zones := newZones(world, world.sharing(goal))
	for _, id := range nodes {
		zone := zones.of(id)
		if len(zone.Records) == 0 && world.Nodes[id].ZoneFingerprint == "" {
			// Nothing to serve, and nothing served before that has to go.
			continue
		}
		if world.Nodes[id].ZoneFingerprint == zone.Fingerprint() {
			// This node already has the current view, so republishing would be
			// churn the gateway and resolver both have to absorb.
			continue
		}
		return []Action{{
			ID: "publish-zone-" + id, Kind: ActionPublishZone,
			Target: id, Node: id, Workload: goal.Workload.Name, Zone: &zone,
		}}
	}
	return nil
}

// desiredReplicas is how many instances the goal currently justifies.
//
// For an ordinary workload this is exactly what the goal declared. A queue-backed
// agent workload is different: the point of a queue is that demand, not the
// author of the goal, decides how many workers are useful. The goal's replica
// count becomes a floor and the queue's MaxWorkers becomes the ceiling, so
// scaling stays inside a bound the operator wrote down.
func desiredReplicas(goal Goal, world World) int {
	queue := workloadQueue(goal, world)
	if queue == nil {
		return goal.Workload.Replicas
	}
	// A depth measured too long ago is not evidence of current demand. Scaling
	// on it would keep adding workers for work that has already drained.
	if !queueFresh(queue, world.Now()) {
		return goal.Workload.Replicas
	}
	// Use the busy workers measured with this depth. Counting newly placed
	// workers as busy would add the same backlog again on every round.
	desired := queue.DesiredWorkers(queue.InFlight)
	if desired < goal.Workload.Replicas {
		return goal.Workload.Replicas
	}
	return desired
}

// maxQueueDepthAge bounds how old a depth observation may be and still drive
// scaling. It is deliberately short: queue depth is the most perishable fact in
// the world view, because the workers themselves are consuming it.
const maxQueueDepthAge = 60 * time.Second

// queueFresh reports whether a depth observation is recent enough to scale on.
func queueFresh(queue *Queue, now time.Time) bool {
	if queue.ObservedAt.IsZero() {
		return false
	}
	return now.Sub(queue.ObservedAt) <= maxQueueDepthAge
}

// workloadQueue returns the queue backing this workload, if any.
func workloadQueue(goal Goal, world World) *Queue {
	runtime := goal.Workload.Runtime
	if runtime == nil || runtime.Queue == "" {
		return nil
	}
	queue, ok := world.Queues[runtime.Queue]
	if !ok || queue.Workload != goal.Workload.Name {
		return nil
	}
	return queue
}

// volumeHome reports the node a workload's existing volumes live on.
//
// Local storage stays local, so an existing volume determines placement rather
// than the other way around. A workload with no volumes yet is placed freely.
//
// A volume that is only read has to be there already: made here, it would be an empty one
// under the name of somebody else's data.
func volumeHome(goal Goal, world World, replica int) (string, error) {
	home, first := "", ""
	for _, ref := range goal.Workload.volumesOf(replica) {
		volume, ok := world.Volumes[ref.Name]
		switch {
		case !ok && ref.Shared:
			return "", fmt.Errorf("volume %q, which workload %q reads, does not exist yet", ref.Name, goal.Workload.Name)
		case !ok:
		case home == "":
			home, first = volume.Node, ref.Name
		case volume.Node != home:
			return "", fmt.Errorf("workload %q needs volume %q on node %q and volume %q on node %q",
				goal.Workload.Name, first, home, ref.Name, volume.Node)
		}
	}
	return home, nil
}

// volumeInFlight reports a volume the workload needs that is mid-move.
func volumeInFlight(goal Goal, world World, replica int) string {
	for _, ref := range goal.Workload.volumesOf(replica) {
		if volume, ok := world.Volumes[ref.Name]; ok && volume.Handoff != nil {
			return ref.Name
		}
	}
	return ""
}
