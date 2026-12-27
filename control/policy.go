package control

import (
	"crypto/ed25519"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"sort"
	"strings"
	"time"
)

type Policy struct {
	MaxActionsPerProposal int
	Grants                map[string]map[ActionKind]bool
	// MaxDisruptionsPerWindow bounds how many disruptive actions the whole
	// cluster may take within DisruptionWindow. Zero disables the budget, which
	// is what a Policy built by hand before this existed asks for.
	MaxDisruptionsPerWindow int
	DisruptionWindow        time.Duration
	// DisruptionCooldown is how long a failure domain counts as under
	// disruption after one of its allocations was disrupted. While it is, no
	// other domain may be disrupted. Zero disables the rule.
	DisruptionCooldown time.Duration
	// ImageSigners are the build signers whose attestations this cluster
	// accepts, by key id. The kernel holds public keys only: it verifies that
	// somebody trusted built an image and can never claim so itself.
	ImageSigners map[string]ed25519.PublicKey
	// RequireSignedImages refuses to run any image without a valid attestation.
	//
	// It is off by default, and that default is a compatibility decision rather
	// than a security judgement: turning it on refuses every goal written
	// before provenance existed, including the shipped examples, whose digests
	// are simulation placeholders that nothing ever built. A production
	// deployment should enable it. An attestation that is supplied is verified
	// either way, so leaving this off never makes a forged one acceptable.
	RequireSignedImages bool
	// ClusterCeiling bounds the compute every live allocation may commit across
	// the whole cluster, and MaxAllocations bounds how many there may be. Zero
	// in any dimension means no ceiling there.
	ClusterCeiling Resources
	MaxAllocations int
	// Workloads says which workloads may have what others are refused, such as root or a
	// directory of the node. Nil grants nothing.
	Workloads *WorkloadPolicy
	// ClusterBudget bounds the agent spend the cluster may have committed at
	// once. Per-node budget capacity already stops one machine underwriting
	// everything; this is the total.
	ClusterBudget Budget
	// Environment is what the cluster is for. Production refuses to start a copy of a
	// goal that leaves its network, its user or its place open, see CheckProduction.
	Environment Environment
}

func DefaultPolicy() Policy {
	return Policy{
		MaxActionsPerProposal: DefaultMaxActions,
		// A budget that is on by default, because a governor nobody enabled
		// governs nothing, and the failure it prevents only happens when
		// nobody is looking.
		MaxDisruptionsPerWindow: DefaultMaxDisruptions,
		DisruptionWindow:        DefaultDisruptionWindow,
		DisruptionCooldown:      DefaultDisruptionCooldown,
		Grants: map[string]map[ActionKind]bool{
			"placement-agent": {
				ActionPullImage:        true,
				ActionCreateAllocation: true,
				ActionAttachNetwork:    true,
				ActionMountSecret:      true,
				ActionCreateVolume:     true,
				ActionAttachVolume:     true,
				ActionStartAllocation:  true,
				// Installing an agent's tool envelope is part of preparing an
				// allocation to run, alongside mounting its secrets.
				ActionGrantTools: true,
				// So is running the steps that come before it.
				ActionBeginInit: true,
				ActionStartInit: true,
			},
			"network-agent": {
				ActionPublishRoute: true,
				ActionRemoveRoute:  true,
				// Compiling and applying firewall policy is network work, and it
				// belongs with the agent that already owns reachability.
				ActionApplyPolicy: true,
				// Publishing names is the same job as publishing routes: both
				// tell the data plane where a service currently lives.
				ActionPublishZone: true,
			},
			// The remediation agent repairs what the cluster observed to be
			// broken. Like the rollout agent it may subtract but never add:
			// it can take a node out of service and remove an allocation, and
			// replacement is still placement's job under placement's rules.
			"remediation-agent": {
				ActionCordonNode:       true,
				ActionStopAllocation:   true,
				ActionDeleteAllocation: true,
				// A copy that is deleted lets go of its volumes, which nobody deletes.
				ActionDetachVolume: true,
				// Following a lost node through to its return. None of these
				// starts anything: the kernel limits the uncordon to a cordon
				// the control plane placed itself.
				ActionUncordonNode:      true,
				ActionAbandonAllocation: true,
				ActionReclaimAllocation: true,
				// Restarting a copy that hangs adds nothing: the kernel allows
				// it only for one that is there, runs, and does not serve.
				ActionRestartAllocation: true,
			},
			// Destroying what a returned node still runs is a grant of its own,
			// so nothing else can remove a copy the world no longer counts.
			"cleanup-agent": {
				ActionRemoveAbandoned: true,
			},
			// The rollout agent may retire an allocation but may not create
			// one. Replacement is placement's job, which keeps destruction and
			// creation in separate capability sets.
			"rollout-agent": {
				ActionStopAllocation:   true,
				ActionDeleteAllocation: true,
				// Draining is how a rollout retires an agent instance without
				// destroying the task it holds.
				ActionDrainAllocation: true,
				// Releasing a volume is part of retiring an allocation, but the
				// rollout agent may not create, snapshot, or restore one.
				ActionDetachVolume: true,
			},
			// The storage agent may protect and recover data but may not place
			// or start workloads. Backup authority and execution authority stay
			// in separate capability sets.
			"storage-agent": {
				ActionSnapshotVolume:  true,
				ActionDatabaseBackup:  true,
				ActionBackupSnapshot:  true,
				ActionRestoreSnapshot: true,
				ActionQuiesceVolume:   true,
				ActionTransferVolume:  true,
				ActionAdoptVolume:     true,
				ActionPruneSnapshots:  true,
				ActionCollectImages:   true,
				ActionVerifyBackup:    true,
			},
		},
	}
}

type Kernel struct {
	Policy Policy
}

// Authorize validates the entire proposal against a cloned world. Agents never
// execute a partial plan that the kernel has not proved valid end to end.
func (k Kernel) Authorize(actor AgentDescriptor, goal Goal, world World, proposal Proposal) error {
	if proposal.AgentID != actor.ID {
		return fmt.Errorf("proposal agent %q does not match authenticated actor %q", proposal.AgentID, actor.ID)
	}
	if proposal.AgentID == "" || proposal.GoalID != goal.ID {
		return fmt.Errorf("proposal identity does not match goal")
	}
	if proposal.BasedOnRevision != world.Revision {
		return fmt.Errorf("stale proposal: based on revision %d, current revision is %d", proposal.BasedOnRevision, world.Revision)
	}
	if len(proposal.Actions) == 0 {
		return fmt.Errorf("proposal contains no actions")
	}
	if len(proposal.Actions) > k.Policy.MaxActionsPerProposal {
		return fmt.Errorf("proposal exceeds %d action limit", k.Policy.MaxActionsPerProposal)
	}
	grants := k.Policy.Grants[proposal.AgentID]
	if len(grants) == 0 {
		return fmt.Errorf("agent %q has no capability grants", proposal.AgentID)
	}

	goal = goal.Effective()
	world.limits = &k.Policy
	sim := cloneWorld(world)
	completed := make(map[string]bool, len(proposal.Actions))
	drains := make(map[string]bool)
	for _, action := range proposal.Actions {
		if action.ID == "" || completed[action.ID] {
			return fmt.Errorf("action ids must be non-empty and unique")
		}
		if !grants[action.Kind] {
			return fmt.Errorf("agent %q is not granted %s", proposal.AgentID, action.Kind)
		}
		for _, dependency := range action.DependsOn {
			if !completed[dependency] {
				return fmt.Errorf("action %q has unsatisfied dependency %q", action.ID, dependency)
			}
		}
		// A drain can discover a task even if the last observation showed
		// an idle worker. Only a later proposal can rely on its result.
		if action.Kind == ActionDrainAllocation {
			drains[action.Target] = true
		}
		if action.Kind == ActionStopAllocation && drains[action.Target] {
			return fmt.Errorf("stop of %q requires a separate proposal after drain", action.Target)
		}
		// A simulated backup or transfer cannot establish a recovery point.
		// Bind recovery actions to evidence from before this proposal too.
		switch action.Kind {
		case ActionRestoreSnapshot, ActionBackupSnapshot, ActionVerifyBackup, ActionTransferVolume, ActionAdoptVolume:
			if err := validateAction(goal, world, action); err != nil {
				return fmt.Errorf("action %q: %w", action.ID, err)
			}
		}
		if err := validateAction(goal, sim, action); err != nil {
			return fmt.Errorf("action %q: %w", action.ID, err)
		}
		if err := simulateAction(&sim, action); err != nil {
			return fmt.Errorf("simulate action %q: %w", action.ID, err)
		}
		completed[action.ID] = true
	}
	if err := requireEvidenceChecks(goal, proposal); err != nil {
		return err
	}
	// The governor runs against the observed world rather than the simulation,
	// because it bounds change relative to what the cluster has actually been
	// through. Measuring it against a world this proposal had already mutated
	// would let a large proposal grade its own blast radius.
	if err := k.checkDisruptionBudget(world, proposal); err != nil {
		return err
	}
	if err := checkBackoff(world, proposal); err != nil {
		return err
	}
	if err := k.checkImageProvenance(goal, world, proposal); err != nil {
		return err
	}
	if err := k.checkProduction(goal, proposal); err != nil {
		return err
	}
	if err := k.checkClusterBudget(world, proposal); err != nil {
		return err
	}
	return k.checkGranted(goal, proposal)
}

// checkGranted refuses to make or to start a copy of a workload that has more than the
// server's workload policy gives it.
func (k Kernel) checkGranted(goal Goal, proposal Proposal) error {
	for _, action := range proposal.Actions {
		switch action.Kind {
		case ActionCreateAllocation, ActionStartInit, ActionStartAllocation:
			return k.Policy.Workloads.Check(goal)
		}
	}
	return nil
}

func requireEvidenceChecks(goal Goal, proposal Proposal) error {
	for _, check := range proposal.ExpectedEvidence {
		if _, ok := probeEvidence[check.Kind]; !ok {
			return fmt.Errorf("unknown evidence check %q", check.Kind)
		}
		if check.Target == "" || (check.Want != "true" && check.Want != "false") {
			return fmt.Errorf("check %q requires a target and boolean expectation", check.Kind)
		}
	}
	for _, action := range proposal.Actions {
		var requiredKind string
		switch action.Kind {
		case ActionStartAllocation:
			// An agent is ready when it has reached its provider with budget
			// remaining. A TCP accept would not establish that: an agent runtime
			// can be listening and unable to do any work at all.
			requiredKind = startCheck(goal)
		case ActionPublishRoute:
			requiredKind = CheckRouteReachable
		case ActionDrainAllocation:
			requiredKind = CheckAllocationDrained
		case ActionStartInit:
			requiredKind = CheckInitStep
		default:
			continue
		}
		found := false
		for _, check := range proposal.ExpectedEvidence {
			if check.Kind == requiredKind && check.Target == action.Target && check.Want == "true" {
				found = true
				break
			}
		}
		if !found {
			return fmt.Errorf("action %q requires %s evidence", action.ID, requiredKind)
		}
	}
	return nil
}

// startCheck is what a started copy of a workload has to be measured as.
func startCheck(goal Goal) string {
	switch {
	case goal.Workload.Runtime != nil:
		return CheckAgentReady
	case goal.Workload.Schedule != nil:
		return CheckJobStarted
	}
	return CheckAllocationReady
}

// actionValidators maps each action kind to the function that checks it against
// the goal and world. Splitting one validator per kind keeps the kernel's
// authorization logic reviewable case by case: each function is the complete,
// self-contained argument for why one action is safe.
var actionValidators = map[ActionKind]func(Goal, World, Action) error{
	ActionPullImage:        validatePullImage,
	ActionCreateAllocation: validateCreateAllocation,
	ActionCreateVolume:     validateCreateVolume,
	ActionAttachVolume:     validateAttachVolume,
	ActionDetachVolume:     validateDetachVolume,
	ActionSnapshotVolume:   validateSnapshotVolume,
	ActionQuiesceVolume:    validateQuiesceVolume,
	ActionTransferVolume:   validateTransferVolume,
	ActionAdoptVolume:      validateAdoptVolume,
	ActionDatabaseBackup:   validateDatabaseBackup,
	ActionVerifyBackup:     validateVerifyBackup,
	ActionPruneSnapshots:   validatePruneSnapshots,
	ActionCollectImages:    validateCollectImages,
	ActionPublishZone:      validatePublishZone,
	ActionApplyPolicy:      validateApplyPolicy,
	ActionBackupSnapshot:   validateBackupSnapshot,
	ActionRestoreSnapshot:  validateRestoreSnapshot,
	ActionMountSecret:      validateMountSecret,
	ActionGrantTools:       validateGrantTools,
	ActionDrainAllocation:  validateDrainAllocation,
	ActionAttachNetwork:    validateAttachNetwork,
	ActionStartAllocation:  validateStartAllocation,
	ActionStopAllocation:   validateStopAllocation,
	ActionDeleteAllocation: validateDeleteAllocation,
	ActionPublishRoute:     validatePublishRoute,

	ActionRestartAllocation: validateRestartAllocation,

	ActionRemoveRoute:  validateRemoveRoute,
	ActionCordonNode:   validateCordonNode,
	ActionUncordonNode: validateUncordonNode,

	ActionAbandonAllocation: validateAbandonAllocation,
	ActionReclaimAllocation: validateReclaimAllocation,
	ActionRemoveAbandoned:   validateRemoveAbandoned,

	ActionBeginInit: validateBeginInit,
	ActionStartInit: validateStartInit,
}

func validateAction(goal Goal, world World, action Action) error {
	validator, ok := actionValidators[action.Kind]
	if !ok {
		return fmt.Errorf("unknown action kind %q", action.Kind)
	}
	if err := checkActionScope(goal, world, action); err != nil {
		return err
	}
	if err := checkInService(world, action); err != nil {
		return err
	}
	return validator(goal, world, action)
}

// placing are the steps that end in a new copy running on a node.
var placing = map[ActionKind]bool{
	ActionPullImage:        true,
	ActionCreateAllocation: true,
	ActionCreateVolume:     true,
	ActionAttachVolume:     true,
	ActionMountSecret:      true,
	ActionGrantTools:       true,
	ActionAttachNetwork:    true,
	ActionStartAllocation:  true,
	ActionBeginInit:        true,
	ActionStartInit:        true,
}

// checkInService refuses every step of a placement on a cordoned node.
//
// Refusing only the create would leave a copy that was created just before the
// cordon to be prepared and started after it, on a machine that somebody is
// waiting to see empty. It is refused here and not only in the agent, because a
// cordon that only the proposing agent respected would be advisory.
func checkInService(world World, action Action) error {
	if node := world.Nodes[action.Node]; placing[action.Kind] && node != nil && node.Cordoned {
		return fmt.Errorf("node %q is cordoned: %s", action.Node, node.CordonReason)
	}
	return nil
}

// allocationScoped are the actions whose target is an existing allocation.
var allocationScoped = map[ActionKind]bool{
	ActionAttachNetwork:    true,
	ActionMountSecret:      true,
	ActionStartAllocation:  true,
	ActionStopAllocation:   true,
	ActionDeleteAllocation: true,
	ActionGrantTools:       true,
	ActionDrainAllocation:  true,
	ActionAttachVolume:     true,
	ActionDetachVolume:     true,

	ActionAbandonAllocation: true,
	ActionRestartAllocation: true,

	ActionBeginInit: true,
	ActionStartInit: true,
}

// volumeScoped are the actions that read or write one named volume.
var volumeScoped = map[ActionKind]bool{
	ActionCreateVolume:    true,
	ActionAttachVolume:    true,
	ActionDetachVolume:    true,
	ActionSnapshotVolume:  true,
	ActionRestoreSnapshot: true,
	ActionBackupSnapshot:  true,
	ActionQuiesceVolume:   true,
	ActionTransferVolume:  true,
	ActionAdoptVolume:     true,
	ActionPruneSnapshots:  true,
	ActionVerifyBackup:    true,
	ActionDatabaseBackup:  true,
}

// checkActionScope confines a proposal to the goal it was made for.
//
// Every gate the kernel applies is evaluated for one goal: its approvals, its
// availability floor, its declared secrets and tools. An action reaching a
// different workload's allocation or volume would be judged by this goal's
// rules while acting on another's state, so one goal's restore-volume approval
// could overwrite another goal's data, and a rollout could stop every replica
// of a workload whose floor nobody was computing. Checked once here, ahead of
// the per-kind validators, so no validator can forget it.
func checkActionScope(goal Goal, world World, action Action) error {
	if action.Workload != "" && action.Workload != goal.Workload.Name {
		return fmt.Errorf("action %q names workload %q, but goal %q owns workload %q",
			action.ID, action.Workload, goal.ID, goal.Workload.Name)
	}
	if allocationScoped[action.Kind] {
		if allocation, ok := world.Allocations[action.Target]; ok {
			if allocation.Workload != goal.Workload.Name {
				return fmt.Errorf("allocation %q belongs to workload %q, not to goal %q",
					action.Target, allocation.Workload, goal.ID)
			}
			// The node is where the action will be sent. Omitting it leaves
			// nowhere to send it, and naming another is worse: a node that
			// never held the allocation can truthfully report it stopped
			// while it keeps running where it is.
			if action.Node != allocation.Node {
				return fmt.Errorf("allocation %q is on node %q, but action %q names node %q",
					action.Target, allocation.Node, action.ID, action.Node)
			}
			if err := checkCopy(action, allocation); err != nil {
				return err
			}
		}
	}
	if volumeScoped[action.Kind] && action.Volume != nil && !mayTouchVolume(goal, world, action) {
		return fmt.Errorf("volume %q is not declared by goal %q", action.Volume.Name, goal.ID)
	}
	if action.Kind == ActionCreateAllocation {
		// The target is derived, not chosen. Backoff, spread, and replica
		// accounting are all keyed by this id, so a free-form target could
		// add replicas beyond the goal or rename one out of its backoff.
		if want := AllocationID(goal.Workload.Name, action.Replica); action.Target != want {
			return fmt.Errorf("replica %d must be created as %q, not %q",
				action.Replica, want, action.Target)
		}
	}
	return nil
}

// mayTouchVolume reports whether a volume is the goal's business. Besides its own that is
// one it reads, to mount it, and one that a copy of it still holds although the goal has
// changed since, to let go of it: the copy could not be removed otherwise.
func mayTouchVolume(goal Goal, world World, action Action) bool {
	name := action.Volume.Name
	switch action.Kind {
	case ActionAttachVolume:
		if readsVolume(goal, name) {
			return true
		}
	case ActionDetachVolume:
		if held := world.Allocations[action.Target]; held != nil && held.Workload == goal.Workload.Name {
			if _, holds := held.Volumes[name]; holds {
				return true
			}
		}
	}
	return workloadDeclaresVolume(goal, name)
}

func validatePullImage(goal Goal, world World, action Action) error {
	node, ok := world.Nodes[action.Node]
	if !ok || !node.Healthy {
		return fmt.Errorf("node %q is missing or unhealthy", action.Node)
	}
	if !slices.Contains(goal.Workload.images(), action.Image) || !strings.Contains(action.Image, "@sha256:") {
		return fmt.Errorf("image must match the goal's pinned digest")
	}
	return nil
}

func validateCreateAllocation(goal Goal, world World, action Action) error {
	if _, exists := world.Allocations[action.Target]; exists {
		return fmt.Errorf("allocation %q already exists", action.Target)
	}
	if _, held := world.Abandoned[CopyKey(action.Node, action.Target)]; held {
		return fmt.Errorf("node %q still holds an abandoned copy of %q", action.Node, action.Target)
	}
	node, ok := world.Nodes[action.Node]
	if !ok || !node.Healthy {
		return fmt.Errorf("node %q is missing or unhealthy", action.Node)
	}
	if !nodeAllowed(goal.Constraints, *node) {
		return fmt.Errorf("node %q violates placement constraints", action.Node)
	}
	if err := checkServedFrom(goal, world, action.Node); err != nil {
		return err
	}
	if action.Workload != goal.Workload.Name {
		return fmt.Errorf("workload differs from goal")
	}
	if action.Image != goal.Workload.Image {
		return fmt.Errorf("image differs from goal")
	}
	for _, image := range goal.Workload.images() {
		if !node.Images[image] {
			return fmt.Errorf("pinned image is not present on node %q", action.Node)
		}
	}
	// The containers are compared as they are, and the digest that a copy is recognized
	// by is computed here and not taken over.
	if !sameGroup(action.Group, goal.Workload.carried()) || action.Digest != goal.Workload.Digest() {
		return fmt.Errorf("containers differ from goal")
	}
	if action.Resources != goal.Workload.Resources {
		return fmt.Errorf("resources differ from goal")
	}
	// The node records these with the reservation and starts from the record, so
	// a difference here would run something other than what was accepted.
	if action.Port != goal.Workload.Port {
		return fmt.Errorf("port differs from goal")
	}
	var launch LaunchSpec
	if action.Launch != nil {
		launch = *action.Launch
	}
	if !launch.Equal(goal.Workload.LaunchSpec) {
		return fmt.Errorf("launch settings differ from goal")
	}
	if !node.Used.Add(action.Resources).Fits(node.Capacity) {
		return fmt.Errorf("node %q lacks capacity", action.Node)
	}
	if err := checkGPUs(goal, world, *node, action); err != nil {
		return err
	}
	if err := checkJobCreate(goal, world, action); err != nil {
		return err
	}
	if err := checkFiltered(goal, world, action.Node); err != nil {
		return err
	}
	// A queue-backed agent workload may exceed the goal's replica count, but
	// only up to the ceiling the queue declares. The kernel recomputes that
	// bound itself rather than trusting the agent's arithmetic. The other way to
	// be beyond the count is to stand in for the one copy while it is replaced.
	standsIn := action.Replica == goal.Workload.Replicas && needsStandIn(goal, world)
	if action.Replica < 0 || !hasPlace(goal, world, action.Replica) && !standsIn {
		return fmt.Errorf("replica index is outside goal")
	}
	if err := checkPlace(goal, world, action); err != nil {
		return err
	}
	if err := checkTurn(goal, world, action.Replica); err != nil {
		return err
	}
	// Spread is enforced here rather than trusted from the proposing agent. An
	// agent that could choose its own domain distribution could satisfy every
	// replica count while leaving the workload one reboot from an outage.
	if err := checkSpread(goal, world, action); err != nil {
		return err
	}
	return validateAgentPlacement(goal, *node, action, world.Now())
}

func validateCreateVolume(goal Goal, world World, action Action) error {
	if action.Volume == nil {
		return fmt.Errorf("create volume requires a volume reference")
	}
	if !workloadDeclaresVolume(goal, action.Volume.Name) {
		return fmt.Errorf("volume %q is not declared by the goal", action.Volume.Name)
	}
	node, ok := world.Nodes[action.Node]
	if !ok || !node.Healthy {
		return fmt.Errorf("node %q is missing or unhealthy", action.Node)
	}
	if existing, exists := world.Volumes[action.Volume.Name]; exists && existing.Node != action.Node {
		// Creating the same volume on a second node would silently produce
		// two divergent copies of what the operator thinks is one volume.
		return fmt.Errorf("volume %q already exists on node %q", action.Volume.Name, existing.Node)
	}
	for _, ref := range goal.Workload.Volumes {
		if replica, own := ref.replica(action.Volume.Name); own && ref.Each {
			// It is made for a copy that is there already.
			if held := world.Allocations[AllocationID(goal.Workload.Name, replica)]; held == nil || held.Node != action.Node {
				return fmt.Errorf("volume %q is for replica %d, which is not on node %q", action.Volume.Name, replica, action.Node)
			}
		}
		if _, own := ref.replica(action.Volume.Name); own && !reflect.DeepEqual(goal.Workload.newVolume(ref).Owner, action.Volume.Owner) {
			return fmt.Errorf("volume %q is not for the user that the goal makes it for", action.Volume.Name)
		}
	}

	return nil
}

func validateAttachVolume(goal Goal, world World, action Action) error {
	if action.Volume == nil {
		return fmt.Errorf("attach volume requires a volume reference")
	}
	allocation, ok := world.Allocations[action.Target]
	if !ok {
		return fmt.Errorf("allocation %q does not exist", action.Target)
	}
	if allocation.Phase != AllocationCreated {
		return fmt.Errorf("volumes must be attached before allocation %q starts", action.Target)
	}
	volume, ok := world.Volumes[action.Volume.Name]
	if !ok {
		return fmt.Errorf("volume %q does not exist", action.Volume.Name)
	}
	// Whether it is read or held is the goal's to say. A plan that takes for itself what
	// the goal only reads would lock the owner out.
	if reads := readsVolume(goal, action.Volume.Name); reads != action.Volume.Shared ||
		!reads && !workloadDeclaresVolume(goal, action.Volume.Name) {
		return fmt.Errorf("volume %q is not declared by the goal as the action attaches it", action.Volume.Name)
	}
	if action.Volume.Shared {
		if err := checkReader(goal, world, action.Volume.Name); err != nil {
			return err
		}
	} else if !slices.ContainsFunc(goal.Workload.volumesOf(allocation.Replica), func(ref VolumeRef) bool {
		return ref.Name == action.Volume.Name && ref.As == action.Volume.As
	}) {
		return fmt.Errorf("volume %q does not belong to replica %d", action.Volume.Name, allocation.Replica)
	} else if err := checkFamily(goal, world, allocation.Replica); err != nil {
		return err
	}
	// The single-writer rule. Attaching a volume that another allocation
	// still owns is how two processes end up writing one filesystem.
	if !action.Volume.Shared && volume.Owner != "" && volume.Owner != action.Target {
		return fmt.Errorf("volume %q is owned by allocation %q", action.Volume.Name, volume.Owner)
	}
	// A volume mid-move must not be attached. The data is in flight, and a
	// writer on either node could diverge from what is being transferred.
	if volume.Handoff != nil {
		return fmt.Errorf("volume %q is being moved to node %q and cannot be attached",
			action.Volume.Name, volume.Handoff.To)
	}
	// Local storage stays local. Attaching across nodes would mean the data
	// is not where the workload is.
	if volume.Node != allocation.Node {
		return fmt.Errorf("volume %q lives on node %q but allocation %q is on %q",
			action.Volume.Name, volume.Node, action.Target, allocation.Node)
	}

	return nil
}

func validateDetachVolume(goal Goal, world World, action Action) error {
	if action.Volume == nil {
		return fmt.Errorf("detach volume requires a volume reference")
	}
	volume, ok := world.Volumes[action.Volume.Name]
	if !ok {
		return fmt.Errorf("volume %q does not exist", action.Volume.Name)
	}
	if volume.Owner != "" && volume.Owner != action.Target {
		return fmt.Errorf("allocation %q does not own volume %q", action.Target, action.Volume.Name)
	}
	// Detaching from a running writer would pull storage out from under a
	// live process. Stopping first is what makes the release safe.
	if allocation, ok := world.Allocations[action.Target]; ok && allocation.Phase == AllocationRunning {
		return fmt.Errorf("allocation %q must stop before releasing volume %q",
			action.Target, action.Volume.Name)
	}

	return nil
}

func validateSnapshotVolume(goal Goal, world World, action Action) error {
	if action.Volume == nil {
		return fmt.Errorf("snapshot volume requires a volume reference")
	}
	volume, ok := world.Volumes[action.Volume.Name]
	if !ok {
		return fmt.Errorf("volume %q does not exist", action.Volume.Name)
	}
	// A raw filesystem snapshot of a running database is inconsistent: its
	// files change under the copy, and a restore of it may not start. A
	// database must be backed up with database_backup instead.
	if goal.Workload.Engine != "" {
		return fmt.Errorf(
			"volume %q backs a %s database; use database_backup for a consistent copy",
			action.Volume.Name, goal.Workload.Engine)
	}
	// A snapshot taken from a live writer may be internally inconsistent,
	// and an operator would later trust it for restore.
	if volume.Owner != "" {
		return fmt.Errorf("volume %q must be quiesced before snapshotting; it is attached to %q",
			action.Volume.Name, volume.Owner)
	}

	return nil
}

func validateQuiesceVolume(goal Goal, world World, action Action) error {
	if action.Volume == nil {
		return fmt.Errorf("quiesce volume requires a volume reference")
	}
	volume, ok := world.Volumes[action.Volume.Name]
	if !ok {
		return fmt.Errorf("volume %q does not exist", action.Volume.Name)
	}
	// Quiescing means the writer has stopped. Beginning a move under a live
	// process would snapshot data that is still changing.
	if volume.Owner != "" {
		return fmt.Errorf("volume %q must be detached before a move; it is held by %q",
			action.Volume.Name, volume.Owner)
	}
	target, ok := world.Nodes[action.Node]
	if !ok || !target.Healthy {
		return fmt.Errorf("handoff target %q is missing or unhealthy", action.Node)
	}
	if target.Cordoned {
		// Moving data onto a node that is being drained would mean moving it
		// straight back off again.
		return fmt.Errorf("handoff target %q is cordoned: %s", action.Node, target.CordonReason)
	}
	if action.Node == volume.Node {
		return fmt.Errorf("volume %q already lives on node %q", action.Volume.Name, action.Node)
	}
	// Moving data is irreversible in practice: the origin copy is expected
	// to be reclaimed. It needs a separately authenticated decision.
	if !hasApproval(world, goal, "move-volume") {
		return fmt.Errorf("moving volume %q requires move-volume approval", action.Volume.Name)
	}

	return nil
}

func validateRecordedSnapshot(volume *Volume, action Action) error {
	checksum, known := volume.Snapshots[action.Snapshot]
	if !known || action.Snapshot == "" {
		return fmt.Errorf("snapshot %q of volume %q was never recorded", action.Snapshot, action.Volume.Name)
	}
	if checksum == "" || action.Volume.Checksum != checksum {
		return fmt.Errorf("snapshot %q of volume %q requires its recorded checksum", action.Snapshot, action.Volume.Name)
	}
	return nil
}

func validateHandoffSnapshot(goal Goal, world World, volume *Volume, action Action) error {
	if !hasApproval(world, goal, "move-volume") {
		return fmt.Errorf("moving volume %q requires move-volume approval", volume.Name)
	}
	if action.Snapshot != volume.Handoff.Snapshot || action.Volume.Checksum != volume.Handoff.Checksum {
		return fmt.Errorf("volume %q requires the handoff snapshot and checksum", volume.Name)
	}
	return validateRecordedSnapshot(volume, action)
}

func validateTransferVolume(goal Goal, world World, action Action) error {
	if action.Volume == nil {
		return fmt.Errorf("transfer volume requires a volume reference")
	}
	volume, ok := world.Volumes[action.Volume.Name]
	if !ok {
		return fmt.Errorf("volume %q does not exist", action.Volume.Name)
	}
	if volume.Handoff == nil {
		return fmt.Errorf("volume %q has no handoff in progress", action.Volume.Name)
	}
	if volume.Handoff.Phase != HandoffSnapshotted {
		return fmt.Errorf("volume %q must be snapshotted before transfer, not %q",
			action.Volume.Name, volume.Handoff.Phase)
	}
	if action.Node != volume.Handoff.To {
		return fmt.Errorf("transfer target %q is not the handoff target %q",
			action.Node, volume.Handoff.To)
	}

	return validateHandoffSnapshot(goal, world, volume, action)
}

func validateAdoptVolume(goal Goal, world World, action Action) error {
	if action.Volume == nil {
		return fmt.Errorf("adopt volume requires a volume reference")
	}
	volume, ok := world.Volumes[action.Volume.Name]
	if !ok {
		return fmt.Errorf("volume %q does not exist", action.Volume.Name)
	}
	if volume.Handoff == nil {
		return fmt.Errorf("volume %q has no handoff in progress", action.Volume.Name)
	}
	// Ownership moves only after the target proved it holds the data.
	if volume.Handoff.Phase != HandoffTransferred {
		return fmt.Errorf("volume %q must be transferred before adoption, not %q",
			action.Volume.Name, volume.Handoff.Phase)
	}
	if action.Node != volume.Handoff.To {
		return fmt.Errorf("adoption node %q is not the handoff target %q",
			action.Node, volume.Handoff.To)
	}

	return validateHandoffSnapshot(goal, world, volume, action)
}

func validateDatabaseBackup(goal Goal, world World, action Action) error {
	if action.Volume == nil {
		return fmt.Errorf("database backup requires a volume reference")
	}
	if action.Snapshot == "" {
		return fmt.Errorf("database backup requires a backup label")
	}
	if goal.Workload.Engine == "" {
		return fmt.Errorf("database backup is only for database workloads")
	}
	volume, ok := world.Volumes[action.Volume.Name]
	if !ok {
		return fmt.Errorf("volume %q does not exist", action.Volume.Name)
	}
	// Unlike a filesystem snapshot, a database backup runs against the live
	// database. The engine produces a consistent copy while serving, so it
	// must be attached and running, not detached.
	if volume.Owner == "" {
		return fmt.Errorf("database volume %q must be attached to back it up", action.Volume.Name)
	}

	return nil
}

func validateVerifyBackup(goal Goal, world World, action Action) error {
	if action.Volume == nil {
		return fmt.Errorf("verify backup requires a volume reference")
	}
	if action.Snapshot == "" {
		return fmt.Errorf("verify backup requires a snapshot id")
	}
	volume, ok := world.Volumes[action.Volume.Name]
	if !ok {
		return fmt.Errorf("volume %q does not exist", action.Volume.Name)
	}
	// Only a recorded snapshot can be verified; there is nothing else whose
	// recoverability is meaningful to check.
	return validateRecordedSnapshot(volume, action)
}

func validatePruneSnapshots(goal Goal, world World, action Action) error {
	if action.Volume == nil {
		return fmt.Errorf("prune snapshots requires a volume reference")
	}
	volume, ok := world.Volumes[action.Volume.Name]
	if !ok {
		return fmt.Errorf("volume %q does not exist", action.Volume.Name)
	}
	// Keeping zero snapshots would leave no recovery point at all, which
	// defeats the reason snapshots exist. Retention has a floor of one.
	if action.Retain < 1 {
		return fmt.Errorf("prune must retain at least one snapshot")
	}
	// Pruning during a move could remove the very snapshot being
	// transferred, stranding the handoff.
	if volume.Handoff != nil {
		return fmt.Errorf("volume %q is being moved and cannot be pruned", action.Volume.Name)
	}

	return nil
}

// validateApplyPolicy authorizes what a node has to enforce for its workloads.
func validateApplyPolicy(goal Goal, world World, action Action) error {
	if action.Node == "" {
		return fmt.Errorf("apply policy requires a node")
	}
	if _, ok := world.Nodes[action.Node]; !ok {
		return fmt.Errorf("node %q does not exist", action.Node)
	}
	if action.Policy == nil {
		return fmt.Errorf("apply policy requires a compiled policy")
	}
	if action.Policy.Node != action.Node {
		return fmt.Errorf("policy was compiled for node %q but is addressed to %q",
			action.Policy.Node, action.Node)
	}
	// The kernel does not trust the proposal's permissions at all. It compiles
	// the declared intent of every goal itself and authorizes only an exact
	// match, so an agent can neither widen a policy nor leave one out.
	expected, err := nodePolicy(goal, world, action.Node)
	if err != nil {
		return fmt.Errorf("apply policy: %w", err)
	}
	if goal.Workload.Policy == nil && world.Nodes[action.Node].PolicyFingerprint == "" {
		// Such a goal may only bring a node up to date that holds a policy.
		return fmt.Errorf("goal %q declares no network policy", goal.ID)
	}
	if action.Policy.Fingerprint() != expected.Fingerprint() {
		return fmt.Errorf("policy for node %q differs from what the kernel compiles for goal %q "+
			"and the goals beside it", action.Node, goal.ID)
	}
	return nil
}

// validatePublishZone authorizes installing a node's resolvable service names.
//
// The zone must be built for the node it is being sent to. A zone resolved from
// another node's vantage point would hand out addresses that are not routable
// where they land, turning every cross-node call into a timeout.
func validatePublishZone(goal Goal, world World, action Action) error {
	if action.Node == "" {
		return fmt.Errorf("publish zone requires a node")
	}
	if _, ok := world.Nodes[action.Node]; !ok {
		return fmt.Errorf("node %q does not exist", action.Node)
	}
	if action.Zone == nil {
		return fmt.Errorf("publish zone requires a zone")
	}
	if action.Zone.Node != action.Node {
		return fmt.Errorf("zone was built for node %q but is addressed to %q",
			action.Zone.Node, action.Node)
	}
	// Every record is what the kernel itself resolves from observed
	// endpoints. A zone taken on trust could point any service name at any
	// address, which is in-cluster DNS hijack.
	expected := nodeZone(goal, world, action.Node)
	if action.Zone.Fingerprint() != expected.Fingerprint() {
		return fmt.Errorf("zone for node %q differs from the records the kernel resolves for goal %q "+
			"and the goals it shares the node with", action.Node, goal.ID)
	}
	return nil
}

// validateCollectImages authorizes reclaiming unreferenced image storage.
//
// The kernel does not enumerate what exists on the node; it authorizes the
// operation and states the protected set. The node reports what it found and
// what it removed, and the two are reconciled through evidence. That split
// matters: only the node can see its own content store, and only the kernel
// knows which images the world still depends on.
func validateCollectImages(goal Goal, world World, action Action) error {
	if action.Node == "" {
		return fmt.Errorf("collect images requires a node")
	}
	node, ok := world.Nodes[action.Node]
	if !ok || !node.Healthy {
		// Collecting on an unhealthy node risks acting on a partial view of
		// what is running, which is exactly when deleting storage is unsafe.
		return fmt.Errorf("node %q is not healthy enough to collect images", action.Node)
	}

	// The proposed protected set must cover every image the world still
	// depends on. Without this check an agent could propose an empty set and
	// the node would faithfully delete images running workloads need.
	declared := make(map[string]bool, len(action.Protected))
	for _, image := range action.Protected {
		declared[image] = true
	}
	for _, image := range world.ProtectedImages() {
		if !declared[image] {
			return fmt.Errorf(
				"collect images must protect %q, which an allocation still references", image)
		}
	}
	return nil
}

// ProtectedImages reports the images the world still depends on.
//
// This is the set garbage collection must never reclaim. It is derived from the
// world rather than from the node's own view, because an image whose last
// allocation is being recreated is still needed even though nothing references
// it on disk at that instant.
func (w World) ProtectedImages() []string {
	protected := make(map[string]bool)
	// An abandoned copy may still be running, and may yet be taken back.
	for _, held := range []map[string]*Allocation{w.Allocations, w.Abandoned} {
		for _, allocation := range held {
			for _, image := range append([]string{allocation.Image}, allocation.Images...) {
				if image != "" {
					protected[image] = true
				}
			}
		}
	}
	// Nor does anything refer to a job's image between two runs.
	for _, run := range w.Jobs {
		if run.Image != "" {
			protected[run.Image] = true
		}
	}
	images := make([]string, 0, len(protected))
	for image := range protected {
		images = append(images, image)
	}
	sort.Strings(images)
	return images
}

func validateBackupSnapshot(goal Goal, world World, action Action) error {
	if action.Volume == nil {
		return fmt.Errorf("backup snapshot requires a volume reference")
	}
	if action.Snapshot == "" {
		return fmt.Errorf("backup snapshot requires a snapshot id")
	}
	volume, ok := world.Volumes[action.Volume.Name]
	if !ok {
		return fmt.Errorf("volume %q does not exist", action.Volume.Name)
	}
	// Only a verified snapshot may be shipped. Backing up unverified
	// content would put something off-host that nobody has checked.
	return validateRecordedSnapshot(volume, action)
}

func validateRestoreSnapshot(goal Goal, world World, action Action) error {
	if action.Volume == nil {
		return fmt.Errorf("restore snapshot requires a volume reference")
	}
	if action.Snapshot == "" {
		return fmt.Errorf("restore snapshot requires a snapshot id")
	}
	volume, ok := world.Volumes[action.Volume.Name]
	if !ok {
		return fmt.Errorf("volume %q does not exist", action.Volume.Name)
	}
	// Only a snapshot this cluster took and verified may be restored. An
	// operator cannot name arbitrary content and have it written over data.
	//
	// A snapshot recorded as backed up remains restorable even when the
	// node's local copy is gone, which is exactly the host-loss case.
	if err := validateRecordedSnapshot(volume, action); err != nil {
		return err
	}
	// Restoring over a live writer would replace the filesystem underneath
	// a running process.
	if volume.Owner != "" {
		return fmt.Errorf("volume %q must be detached before restore; it is attached to %q",
			action.Volume.Name, volume.Owner)
	}
	// Restore overwrites durable data irreversibly. Like destruction, it
	// needs a separately authenticated decision rather than an agent's.
	if !hasApproval(world, goal, "restore-volume") {
		return fmt.Errorf("restoring volume %q requires restore-volume approval", action.Volume.Name)
	}

	return nil
}

func validateMountSecret(goal Goal, world World, action Action) error {
	allocation, ok := world.Allocations[action.Target]
	if !ok {
		return fmt.Errorf("allocation %q does not exist", action.Target)
	}
	if allocation.Phase != AllocationCreated {
		return fmt.Errorf("secrets must be mounted before allocation %q starts", action.Target)
	}
	if action.Secret == nil {
		return fmt.Errorf("mount secret requires a secret reference")
	}
	// The reference must be one the goal actually declared. Otherwise an
	// agent could mount material the operator never authorized for this
	// workload.
	if !goalDeclaresSecret(goal, *action.Secret) {
		return fmt.Errorf("secret %q is not declared by the goal", action.Secret.Name)
	}

	return nil
}

func validateGrantTools(goal Goal, world World, action Action) error {
	allocation, ok := world.Allocations[action.Target]
	if !ok {
		return fmt.Errorf("allocation %q does not exist", action.Target)
	}
	// The envelope is installed before the agent runs. Granting a tool to a
	// started agent would widen a blast radius the kernel already authorized,
	// which is the escalation this ordering exists to prevent.
	if allocation.Phase != AllocationCreated {
		return fmt.Errorf("tools must be granted before allocation %q starts", action.Target)
	}
	if goal.Workload.Runtime == nil {
		return fmt.Errorf("tool grants are only for agent workloads")
	}
	// Every granted tool must be one the goal declared. Otherwise an agent
	// could receive a capability the operator never authorized, which is the
	// tool-grant equivalent of mounting an undeclared secret.
	for _, grant := range action.Tools {
		if !goalDeclaresTool(goal, grant) {
			return fmt.Errorf("tool %q is not declared by the goal", grant.Name)
		}
	}
	// A mutating tool lets an agent change state outside a4s, where no
	// compensation or event log reaches. That needs a separately
	// authenticated decision rather than an agent's judgement.
	if actionGrantsMutatingTool(action) && !hasApproval(world, goal, "agent-mutating-tools") {
		return fmt.Errorf("granting mutating tools to %q requires agent-mutating-tools approval",
			action.Target)
	}

	return nil
}

func validateDrainAllocation(goal Goal, world World, action Action) error {
	allocation, ok := world.Allocations[action.Target]
	if !ok {
		return fmt.Errorf("allocation %q does not exist", action.Target)
	}
	if allocation.Phase != AllocationRunning {
		return fmt.Errorf("allocation %q is not running", action.Target)
	}
	if goal.Workload.Runtime == nil {
		return fmt.Errorf("drain is only for agent workloads")
	}
	if action.Workload != allocation.Workload {
		return fmt.Errorf("workload differs from allocation")
	}

	return nil
}

func validateAttachNetwork(goal Goal, world World, action Action) error {
	allocation, ok := world.Allocations[action.Target]
	if !ok {
		return fmt.Errorf("allocation %q does not exist", action.Target)
	}
	if allocation.Phase != AllocationCreated {
		return fmt.Errorf("allocation %q must be attached before it starts", action.Target)
	}
	if action.Workload != allocation.Workload {
		return fmt.Errorf("workload differs from allocation")
	}

	return nil
}

func validateStartAllocation(goal Goal, world World, action Action) error {
	allocation, ok := world.Allocations[action.Target]
	if !ok || allocation.Phase != AllocationCreated {
		return fmt.Errorf("allocation %q is not created", action.Target)
	}
	if action.Workload != goal.Workload.Name || allocation.Workload != action.Workload {
		return fmt.Errorf("workload differs from goal")
	}
	if goal.Workload.Schedule != nil {
		if err := currentCopy(goal, world, allocation); err != nil {
			return err
		}
	}
	if err := checkPrepared(goal, world, allocation); err != nil {
		return err
	}
	if err := checkInitDone(goal, world, allocation); err != nil {
		return err
	}
	// An agent workload that declared tools must hold its envelope before it
	// runs. Starting without it would leave the runtime to decide its own
	// capabilities, which is precisely what the envelope removes.
	if runtime := goal.Workload.Runtime; runtime != nil {
		if len(runtime.Tools) > 0 && len(allocation.Tools) == 0 {
			return fmt.Errorf("agent allocation %q has no tool grant", action.Target)
		}
		if allocation.Budget.IsZero() {
			return fmt.Errorf("agent allocation %q holds no budget", action.Target)
		}
		// Starting an agent that already spent its ceiling would burn the
		// budget again to reach the same exhausted state.
		if allocation.Exhausted() {
			return fmt.Errorf("agent allocation %q has exhausted its budget", action.Target)
		}
	}

	return nil
}

// checkPrepared refuses to run anything in a copy that does not have what the goal gives
// it: its volumes, its secrets, its address, and its network policy.
func checkPrepared(goal Goal, world World, allocation *Allocation) error {
	target := allocation.ID
	// Every declared volume must be attached at the current generation. A
	// stale generation means this allocation was fenced while it was
	// unreachable and must not resume writing.
	for _, ref := range goal.Workload.volumesOf(allocation.Replica) {
		volume, ok := world.Volumes[ref.Name]
		if !ok {
			return fmt.Errorf("allocation %q needs volume %q, which does not exist", target, ref.Name)
		}
		if ref.Shared {
			if !allocation.hasVolume(ref) {
				return fmt.Errorf("allocation %q is missing volume %q, which it reads", target, ref.Name)
			}
			continue
		}
		attached, held := allocation.Volumes[ref.Name]
		if !held {
			return fmt.Errorf("allocation %q is missing volume %q", target, ref.Name)
		}
		if attached != volume.Generation {
			return fmt.Errorf("allocation %q holds a fenced generation of volume %q", target, ref.Name)
		}
		if volume.Owner != target {
			return fmt.Errorf("volume %q is no longer owned by allocation %q", ref.Name, target)
		}
		if !allocation.hasVolume(ref) {
			return fmt.Errorf("allocation %q has volume %q at another path than the goal asks for",
				target, ref.Name)
		}
	}
	// Every declared secret must be mounted before the workload starts, or
	// it would run without credentials it was promised.
	for _, ref := range goal.Workload.Secrets {
		if !allocation.hasSecret(ref) {
			return fmt.Errorf("allocation %q is missing secret %q version %q at %s",
				target, ref.Name, ref.Version, ref.MountPath)
		}
	}
	// A workload needs its own address before it starts. Starting first would
	// leave it cut off: it could neither be reached nor reach anything, and one
	// that serves no port still has to call others.
	if allocation.Address == "" {
		return fmt.Errorf("allocation %q has no network address", target)
	}
	if err := checkFiltered(goal, world, allocation.Node); err != nil {
		return err
	}
	return nil
}

func validateStopAllocation(goal Goal, world World, action Action) error {
	allocation, ok := world.Allocations[action.Target]
	if !ok {
		return fmt.Errorf("allocation %q does not exist", action.Target)
	}
	if !allocation.mayRun() {
		return fmt.Errorf("allocation %q is not running", action.Target)
	}
	if action.Workload != allocation.Workload {
		return fmt.Errorf("workload differs from allocation")
	}
	if err := checkInitSettled(allocation); err != nil {
		return err
	}
	if allocation.Phase == AllocationCreated {
		// It has never served and holds no work, so it goes as it would without a stop.
		return nil
	}
	if err := checkJobStop(goal, world, allocation); err != nil {
		return err
	}
	// An agent instance holds task context that a stateless replica does
	// not. Stopping it mid-task destroys work rather than shifting load, so
	// the instance must first be drained and observed holding nothing.
	//
	// An exhausted agent is exempt: it has hit a declared ceiling and cannot
	// make progress on its task, so waiting for it to finish would wait
	// forever.
	if goal.Workload.Runtime != nil && allocation.Task != "" && !allocation.Exhausted() {
		if !allocation.Draining {
			return fmt.Errorf("agent allocation %q must be drained before it stops", action.Target)
		}
		return fmt.Errorf("agent allocation %q is still working on task %q",
			action.Target, allocation.Task)
	}
	// The kernel enforces the availability floor independently. An agent
	// that respects its own budget is convenient; an agent that cannot
	// exceed it is a safety property.
	if allocation.ReadyAt(world.Now()) {
		floor := disruptionFloor(goal)
		if remaining := servingWithout(goal, world, allocation); remaining < floor {
			return fmt.Errorf("stopping %q would leave %d ready replicas, below the availability floor of %d",
				action.Target, remaining, floor)
		}
		if err := checkLastCopy(goal, world, allocation); err != nil {
			return err
		}
	}

	if err := checkHeld(goal, world, allocation); err != nil {
		return err
	}
	if err := checkCovered(goal, world, allocation); err != nil {
		return err
	}
	return checkRelieved(goal, world, allocation)
}

func validateDeleteAllocation(goal Goal, world World, action Action) error {
	allocation, ok := world.Allocations[action.Target]
	if !ok {
		return fmt.Errorf("allocation %q does not exist", action.Target)
	}
	// Deleting a running allocation would destroy a workload without the
	// operator ever observing it stop. Stop is a required prior step.
	if allocation.mayRun() {
		return fmt.Errorf("allocation %q must be stopped before deletion", action.Target)
	}
	if action.Workload != allocation.Workload {
		return fmt.Errorf("workload differs from allocation")
	}
	if err := checkInitSettled(allocation); err != nil {
		return err
	}
	// Deleting an allocation that still owns a volume would orphan the
	// storage, leaving data no workload can reach and no operator expects.
	if len(allocation.Volumes) > 0 {
		return fmt.Errorf("allocation %q must release its volumes before deletion", action.Target)
	}
	// Destroying durable data is the one action that cannot be undone by
	// reconciliation, so it requires a separately authenticated approval
	// rather than an agent's judgement.
	if err := checkMayDelete(goal, world, allocation); err != nil {
		return err
	}

	return nil
}

func nodeAllowed(constraints Constraints, node Node) bool {
	if len(constraints.AllowedNodes) > 0 {
		allowed := false
		for _, id := range constraints.AllowedNodes {
			if node.ID == id {
				allowed = true
				break
			}
		}
		if !allowed {
			return false
		}
	}
	for key, value := range constraints.RequiredLabels {
		if node.Labels[key] != value {
			return false
		}
	}
	return true
}

func cloneWorld(world World) World {
	clone := World{
		Revision:    world.Revision,
		ObservedAt:  world.ObservedAt,
		Nodes:       make(map[string]*Node, len(world.Nodes)),
		Allocations: make(map[string]*Allocation, len(world.Allocations)),
		Routes:      make(map[string]*Route, len(world.Routes)),
		Volumes:     make(map[string]*Volume, len(world.Volumes)),
		Queues:      make(map[string]*Queue, len(world.Queues)),
		Approvals:   make(map[string]*Approval, len(world.Approvals)),
		KnownGood:   make(map[string]string, len(world.KnownGood)),
		Backoff:     make(map[string]*Backoff, len(world.Backoff)),
		Epoch:       world.Epoch,
		Repairs:     cloneRepairs(world.Repairs),
		// Never written to, so the kernel's simulation can share them.
		goals: world.goals, limits: world.limits, promised: world.promised, gpuClaims: world.gpuClaims,
	}
	for workload, image := range world.KnownGood {
		clone.KnownGood[workload] = image
	}
	if world.Jobs != nil {
		clone.Jobs = make(map[string]*JobRun, len(world.Jobs))
		for workload, run := range world.Jobs {
			copyRun := *run
			copyRun.Succeeded = slices.Clone(run.Succeeded)
			clone.Jobs[workload] = &copyRun
		}
	}
	if world.Goals != nil {
		clone.Goals = make(map[string]*GoalStatus, len(world.Goals))
		for id, status := range world.Goals {
			clone.Goals[id] = status.clone()
		}
	}
	if world.InitDone != nil {
		clone.InitDone = make(map[string][]*InitProgress, len(world.InitDone))
		for workload, versions := range world.InitDone {
			for _, known := range versions {
				clone.InitDone[workload] = append(clone.InitDone[workload], &InitProgress{
					Digest: known.Digest, Steps: slices.Clone(known.Steps), Asking: slices.Clone(known.Asking),
				})
			}
		}
	}
	// The disruption ledger is append-only history, so a copy of the slice is
	// enough: nothing rewrites an entry in place.
	clone.Disruptions = append([]Disruption(nil), world.Disruptions...)
	for target, state := range world.Backoff {
		copyBackoff := *state
		clone.Backoff[target] = &copyBackoff
	}
	for id, node := range world.Nodes {
		copyNode := *node
		copyNode.Labels = make(map[string]string, len(node.Labels))
		for key, value := range node.Labels {
			copyNode.Labels[key] = value
		}
		copyNode.Images = make(map[string]bool, len(node.Images))
		for image, present := range node.Images {
			copyNode.Images[image] = present
		}
		copyNode.Providers = make(map[string]ProviderReach, len(node.Providers))
		for provider, reach := range node.Providers {
			copyNode.Providers[provider] = reach
		}
		clone.Nodes[id] = &copyNode
	}
	for name, queue := range world.Queues {
		copyQueue := *queue
		clone.Queues[name] = &copyQueue
	}
	for id, allocation := range world.Allocations {
		clone.Allocations[id] = cloneAllocation(allocation)
	}
	if world.Abandoned != nil {
		clone.Abandoned = make(map[string]*Allocation, len(world.Abandoned))
		for key, left := range world.Abandoned {
			clone.Abandoned[key] = cloneAllocation(left)
		}
	}
	for host, route := range world.Routes {
		copyRoute := *route
		copyRoute.Leftover = slices.Clone(route.Leftover)
		copyRoute.Aliases = slices.Clone(route.Aliases)
		clone.Routes[host] = &copyRoute
	}
	for name, volume := range world.Volumes {
		copyVolume := *volume
		copyVolume.Held = slices.Clone(volume.Held)
		if volume.Snapshots != nil {
			copyVolume.Snapshots = make(map[string]string, len(volume.Snapshots))
			for id, checksum := range volume.Snapshots {
				copyVolume.Snapshots[id] = checksum
			}
		}
		if volume.SnapshotOrder != nil {
			copyVolume.SnapshotOrder = append([]string(nil), volume.SnapshotOrder...)
		}
		if volume.Handoff != nil {
			copyHandoff := *volume.Handoff
			copyVolume.Handoff = &copyHandoff
		}
		if volume.Backups != nil {
			copyVolume.Backups = make(map[string]string, len(volume.Backups))
			for id, location := range volume.Backups {
				copyVolume.Backups[id] = location
			}
		}
		clone.Volumes[name] = &copyVolume
	}
	for id, approval := range world.Approvals {
		copyApproval := *approval
		clone.Approvals[id] = &copyApproval
	}
	return clone
}

func cloneAllocation(allocation *Allocation) *Allocation {
	clone := *allocation
	clone.Volumes = maps.Clone(allocation.Volumes)
	clone.Secrets = maps.Clone(allocation.Secrets)
	clone.Mounts = maps.Clone(allocation.Mounts)
	clone.Tools = slices.Clone(allocation.Tools)
	clone.Images = slices.Clone(allocation.Images)
	if allocation.Init != nil {
		clone.Init = make(map[string]*InitRun, len(allocation.Init))
		for step, run := range allocation.Init {
			copyRun := *run
			clone.Init[step] = &copyRun
		}
	}
	return &clone
}

// disruptionFloor is the number of ready replicas that must survive any single
// authorized disruption. It is zero for a single replica, which may have to stop
// first because nothing fits beside it. See checkLastCopy for when it does not.
// Anything larger keeps a replica serving.
func disruptionFloor(goal Goal) int {
	// Nobody is served by a job, nor by what is left of a service that became one.
	if goal.Workload.Replicas <= 1 || goal.Workload.Schedule != nil {
		return 0
	}
	return goal.Workload.Replicas - 1
}

// servingAllocations counts replicas currently serving the workload, whatever
// image they run.
//
// Availability during a rollout is about what users can reach, not about which
// version is deployed. Counting only allocations matching the goal's new image
// would read as zero availability at the start of every rollout and either
// block it forever or permit unlimited disruption.
func servingAllocations(goal Goal, world World) int {
	serving := 0
	now := world.Now()
	for _, allocation := range world.Allocations {
		if allocation.Workload == goal.Workload.Name && allocation.ReadyAt(now) && counts(goal, world, allocation) {
			serving++
		}
	}
	return serving
}

func matchingReadyAllocations(goal Goal, world World) int {
	ready := 0
	now := world.Now()
	for _, allocation := range world.Allocations {
		node := world.Nodes[allocation.Node]
		if node != nil && allocation.ReadyAt(now) && allocation.runs(goal.Workload) &&
			nodeAllowed(goal.Constraints, *node) && counts(goal, world, allocation) {
			// A draining or exhausted agent is not serving capacity. Counting it
			// would let a goal look satisfied by instances that are on their way
			// out or can no longer afford to do anything.
			if allocation.Draining || allocation.Exhausted() {
				continue
			}
			ready++
		}
	}
	return ready
}

// goalDeclaresSecret reports whether the goal authorized this exact reference.
func goalDeclaresSecret(goal Goal, ref SecretRef) bool {
	for _, declared := range goal.Workload.Secrets {
		if reflect.DeepEqual(declared, ref) {
			return true
		}
	}
	return false
}

// authorizedReplicas is the highest replica count the kernel will permit.
//
// For an ordinary workload this is the goal's declared count. A queue-backed
// agent workload may scale above it on observed demand, but never above the
// queue's MaxWorkers: that ceiling is what keeps a queue spike from becoming an
// unbounded spend incident, so the kernel enforces it independently of whatever
// the placement agent calculated.
func authorizedReplicas(goal Goal, world World) int {
	runtime := goal.Workload.Runtime
	if runtime == nil || runtime.Queue == "" {
		return goal.Workload.Replicas
	}
	queue, ok := world.Queues[runtime.Queue]
	if !ok || queue.Workload != goal.Workload.Name {
		return goal.Workload.Replicas
	}
	if queue.MaxWorkers > goal.Workload.Replicas {
		return queue.MaxWorkers
	}
	return goal.Workload.Replicas
}

// goalDeclaresTool reports whether the goal authorized this exact grant.
//
// The comparison is exact, including scope and the mutating flag. A grant that
// matched by name alone would let a read-only declaration be installed as a
// mutating capability.
func goalDeclaresTool(goal Goal, grant ToolGrant) bool {
	if goal.Workload.Runtime == nil {
		return false
	}
	for _, declared := range goal.Workload.Runtime.Tools {
		if declared == grant {
			return true
		}
	}
	return false
}

// actionGrantsMutatingTool reports whether an envelope contains any capability
// that changes state outside a4s.
func actionGrantsMutatingTool(action Action) bool {
	for _, grant := range action.Tools {
		if grant.Mutating {
			return true
		}
	}
	return false
}

// validateAgentPlacement enforces the feasibility inputs unique to an agent.
//
// Placement for an ordinary workload is a question of cpu, memory, labels, and
// image presence. An agent adds two facts that are just as hard: it cannot work
// without egress to its provider, and its budget is a resource the node commits
// the same way it commits memory.
func validateAgentPlacement(goal Goal, node Node, action Action, now time.Time) error {
	runtime := goal.Workload.Runtime
	if runtime == nil {
		// An ordinary workload must not reserve agent budget. Allowing it would
		// let any workload consume a node's agent capacity without being subject
		// to any of the ceilings that capacity exists to enforce.
		if !action.Budget.IsZero() {
			return fmt.Errorf("only agent workloads may reserve budget")
		}
		return nil
	}
	if action.Budget != runtime.Budget {
		return fmt.Errorf("allocation budget differs from goal")
	}
	// An agent placed where its provider is unreachable cannot become ready. It
	// is the same class of infeasibility as a missing image, so it is refused at
	// placement rather than discovered at probe time.
	if !node.CanReach(runtime.Provider, now) {
		return fmt.Errorf("node %q cannot reach provider %q", node.ID, runtime.Provider)
	}
	if !node.BudgetUsed.Add(action.Budget).Fits(node.BudgetCapacity) {
		return fmt.Errorf("node %q lacks agent budget capacity", node.ID)
	}
	return nil
}

// workloadDeclaresVolume reports whether the goal authorized this volume as its own. One
// that it only reads belongs to another goal, and nothing may be done to it.
func workloadDeclaresVolume(goal Goal, name string) bool {
	return slices.ContainsFunc(goal.Workload.Volumes, func(ref VolumeRef) bool {
		_, own := ref.replica(name)
		return own
	})
}

// checkReader refuses to give a workload a volume of another one that has not said that it
// may be read. A job of the short form may read what does not say anything, as it always
// could. Once a volume names its readers, nobody else is one.
func checkReader(goal Goal, world World, name string) error {
	for _, other := range world.goals {
		for _, ref := range other.Workload.Volumes {
			if _, own := ref.replica(name); !own || other.Workload.Name == goal.Workload.Name {
				continue
			}
			if slices.Contains(ref.Readers, goal.Workload.Name) ||
				len(ref.Readers) == 0 && goal.Workload.Schedule != nil {
				return nil
			}
			return fmt.Errorf("volume %q belongs to workload %q, which does not name %q among its readers",
				name, other.Workload.Name, goal.Workload.Name)
		}
	}
	if goal.Workload.Schedule != nil {
		return nil
	}
	return fmt.Errorf("no goal has volume %q, so nobody says that %q may read it", name, goal.Workload.Name)
}

// readsVolume reports whether the goal reads this volume of another one.
func readsVolume(goal Goal, name string) bool {
	return slices.ContainsFunc(goal.Workload.Volumes, func(ref VolumeRef) bool {
		return ref.Name == name && ref.Shared
	})
}
