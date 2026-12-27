package control

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

// Evidence kinds are the only vocabulary that advances the world projection.
// An executor cannot mutate observed state directly; it can only report
// evidence, which the projection independently interprets.
const (
	EvidenceImagePresent      = "image.present"
	EvidenceAllocationCreated = "allocation.created"
	EvidenceSecretMounted     = "secret.mounted"
	EvidenceVolumeCreated     = "volume.created"
	EvidenceVolumeAttached    = "volume.attached"
	EvidenceVolumeDetached    = "volume.detached"
	EvidenceVolumeSnapshotted = "volume.snapshotted"
	EvidenceVolumeRestored    = "volume.restored"
	EvidenceVolumeBackedUp    = "volume.backed_up"
	EvidenceVolumeQuiesced    = "volume.quiesced"
	EvidenceVolumeTransferred = "volume.transferred"
	EvidenceVolumeAdopted     = "volume.adopted"
	EvidenceSnapshotsPruned   = "volume.snapshots_pruned"
	EvidenceBackupVerified    = "volume.backup_verified"
	EvidenceDatabaseBackedUp  = "database.backed_up"
	EvidenceNetworkAttached   = "network.attached"
	EvidenceNetworkDetached   = "network.detached"
	EvidenceAllocationRunning = "allocation.running"
	EvidenceAllocationReady   = "allocation.ready"
	// EvidenceNodeCordoned and EvidenceNodeUncordoned record a node leaving and
	// returning to service. They are facts about scheduling intent rather than
	// about the node's health, which is measured separately and independently.
	EvidenceNodeCordoned   = "node.cordoned"
	EvidenceNodeUncordoned = "node.uncordoned"
	// What became of a replica whose node was lost. The first two are decisions
	// settled in the control plane; only the removal comes from a node.
	EvidenceAllocationAbandoned = "allocation.abandoned"
	EvidenceAllocationReclaimed = "allocation.reclaimed"
	EvidenceAbandonedRemoved    = "abandoned.removed"
	// EvidenceNodeReachable and EvidenceNodeUnreachable record whether the
	// control plane can currently talk to a node.
	//
	// This is the control plane reporting a fact about its own transport, which
	// it observes directly, rather than an executor asserting that its work
	// succeeded. The distinction matters: the rule executors may not assert
	// state exists because an executor has an interest in its own actions
	// having worked. Nothing has an interest in a connection being up.
	//
	// Unreachable means only that: do not place new work here. It is
	// deliberately not read as "the workloads there have stopped". A partitioned
	// node keeps running what it was told to run, which is the property that
	// makes losing the control plane survivable, and treating silence as death
	// is how a partition becomes two copies of a workload.
	EvidenceNodeReachable     = "node.reachable"
	EvidenceNodeUnreachable   = "node.unreachable"
	EvidenceAllocationStopped = "allocation.stopped"
	EvidenceAllocationDeleted = "allocation.deleted"
	EvidenceAllocationFailed  = "allocation.failed"
	// EvidenceAllocationRestarted answers a restart. Whether the copy serves now is
	// for a measurement to say.
	EvidenceAllocationRestarted = "allocation.restarted"
	// EvidenceImageFound is what a registry has for a goal that follows it. It says
	// nothing about the world, and nothing here takes it in.
	EvidenceImageFound = "image.found"
	// EvidenceJobObserved is a measurement of a copy of a job: still running, or
	// finished and how.
	EvidenceJobObserved = "job.observed"
	// EvidenceRoutePublished says a gateway accepted a route, and
	// EvidenceRouteReachable that a request through it was answered. Until the
	// two were told apart, a gateway reported the second for the first.
	EvidenceRoutePublished    = "route.published"
	EvidenceRouteReachable    = "route.reachable"
	EvidenceRouteRemoved      = "route.removed"
	EvidenceToolsGranted      = "agent.tools_granted"
	EvidenceAgentReady        = "agent.ready"
	EvidenceAgentSpent        = "agent.spent"
	EvidenceAgentDraining     = "agent.draining"
	EvidenceAllocationDrained = "allocation.drained"
	EvidenceQueueObserved     = "queue.observed"
	EvidenceProviderReachable = "provider.reachable"
	// EvidencePolicyApplied records that a node enforces a compiled policy.
	EvidencePolicyApplied = "policy.applied"
	// EvidenceZonePublished records that a node's resolver accepted a zone. It
	// observes the resolver, not the workloads, so it changes no allocation.
	EvidenceZonePublished = "zone.published"
	// EvidenceImagesCollected records what a garbage collection reclaimed, or
	// in dry-run mode what it would reclaim. It observes storage rather than
	// workloads, so it changes no allocation state.
	EvidenceImagesCollected = "images.collected"
	// EvidenceApprovalGranted records a verified operator decision. It is the
	// only evidence kind that grants authority rather than observing a fact,
	// which is why it is produced solely by signature verification.
	EvidenceApprovalGranted = "approval.granted"
	// EvidenceApprovalRevoked withdraws a grant before its expiry.
	EvidenceApprovalRevoked = "approval.revoked"
	// EvidenceDiagnosisRecorded attributes an explanation to what produced it.
	// It changes no world state: a diagnosis is a reading of history, not a
	// fact about infrastructure, and a model must not be able to move the world
	// by explaining it.
	EvidenceDiagnosisRecorded = "diagnosis.recorded"
	// EvidenceGoalStatus is a summary of how a goal is, see GoalStatus.
	EvidenceGoalStatus = "goal.status"
	// EvidenceInitIntended says that an attempt at an init step is about to be made. It is
	// the control plane's own. The other two come from the node.
	EvidenceInitIntended = "init.intended"
	EvidenceInitStarted  = "init.started"
	EvidenceInitObserved = "init.observed"
	// EvidenceAllocationSuperseded says that a node has another copy in a slot than the
	// one that history has there, which is therefore gone. See Engine.dropReplaced.
	EvidenceAllocationSuperseded = "allocation.superseded"
)

// Project applies one piece of evidence to the world and returns the updated
// copy. It is pure: the input world is never mutated, and applying the same
// evidence twice yields the same result. That idempotency is what makes crash
// recovery and action replay safe, because a replayed action produces the same
// evidence and therefore the same projected state.
//
// Project is deliberately the only path from observation to world state. The
// kernel simulates with simulateAction, executors mutate hosts, probes observe,
// and the resulting evidence is projected here.
func Project(world World, evidence Evidence) (World, error) {
	next := cloneWorld(world)
	if err := projectInto(&next, evidence); err != nil {
		return World{}, err
	}
	// Evidence that observes nothing must not advance the revision. Every
	// proposal is bound to an exact revision, so bumping it here would let a
	// read-only artifact such as a diagnosis invalidate in-flight plans and
	// stall reconciliation without any fact about the world having changed.
	if observesNothing(evidence.Kind) {
		return next, nil
	}
	next.Revision = world.Revision + 1
	// Advance the snapshot's evaluation time so freshness checks compare
	// against when the world was last observed, not an arbitrary clock read.
	if !evidence.ObservedAt.IsZero() && evidence.ObservedAt.After(next.ObservedAt) {
		next.ObservedAt = evidence.ObservedAt
	}
	return next, nil
}

// observesNothing reports evidence kinds that are recorded purely for audit.
//
// The set is deliberately explicit rather than inferred: a kind is exempt from
// advancing the revision only when someone decided it observes no fact about
// infrastructure, which is a judgement, not a property of the payload.
func observesNothing(kind string) bool {
	return kind == EvidenceDiagnosisRecorded || kind == EvidenceGoalStatus
}

// unknownNodeError reports evidence about a node the world does not hold.
type unknownNodeError struct{ kind, node string }

func (e *unknownNodeError) Error() string {
	return fmt.Sprintf("evidence %q names unknown node %q", e.kind, e.node)
}

func projectInto(world *World, evidence Evidence) error {
	switch evidence.Kind {
	case EvidenceImagePresent:
		node, ok := world.Nodes[evidence.Observed["node"]]
		if !ok {
			return &unknownNodeError{evidence.Kind, evidence.Observed["node"]}
		}
		image := evidence.Observed["image"]
		if image == "" {
			return fmt.Errorf("evidence %q must observe an image", evidence.Kind)
		}
		node.Images[image] = true

	case EvidenceAllocationCreated:
		node, ok := world.Nodes[evidence.Observed["node"]]
		if !ok {
			return &unknownNodeError{evidence.Kind, evidence.Observed["node"]}
		}
		if evidence.Target == "" {
			return fmt.Errorf("evidence %q must name an allocation", evidence.Kind)
		}
		// Re-projecting creation evidence must not double-count capacity.
		// Idempotency here is what protects the projection from a replayed
		// action after a node crashed between mutation and result recording.
		if _, exists := world.Allocations[evidence.Target]; exists {
			return nil
		}
		resources, err := observedResources(evidence)
		if err != nil {
			return err
		}
		terms, err := observedJobTerms(evidence)
		if err != nil {
			return err
		}
		budget := observedBudget(evidence)
		allocation := &Allocation{
			ID: evidence.Target, Workload: evidence.Observed["workload"],
			Replica: observedInt(evidence, "replica"), Node: node.ID,
			Image: evidence.Observed["image"], Resources: resources,
			Port: observedInt(evidence, "port"), Launch: evidence.Observed["launch"],
			Phase: AllocationCreated, Budget: budget, CreatedAt: evidence.ObservedAt,
			UID: evidence.Observed["uid"], Digest: evidence.Observed["digest"],
			Images: splitLines(evidence.Observed["images"]),
		}
		allocation.GPU, allocation.Devices = observedGPUs(evidence)
		if repair := world.Repairs[evidence.Target]; repair != nil && repair.Version != versionOf(allocation) {
			delete(world.Repairs, evidence.Target)
		}
		world.Allocations[evidence.Target] = allocation
		if !terms.Slot.IsZero() {
			copyCreated(world, allocation, terms, evidence.ObservedAt)
		}
		node.Used = node.Used.Add(resources)
		node.BudgetUsed = node.BudgetUsed.Add(budget)

	case EvidenceVolumeCreated:
		if evidence.Target == "" {
			return fmt.Errorf("evidence %q must name a volume", evidence.Kind)
		}
		node := evidence.Observed["node"]
		if _, ok := world.Nodes[node]; !ok {
			return &unknownNodeError{evidence.Kind, node}
		}
		// Re-creating an existing volume must not reset its ownership or
		// generation, which would unfence a writer that has been superseded.
		if _, exists := world.Volumes[evidence.Target]; exists {
			return nil
		}
		world.Volumes[evidence.Target] = &Volume{
			Name: evidence.Target, Node: node, SizeMB: observedInt(evidence, "size_mb"),
		}

	case EvidenceVolumeAttached:
		volume, ok := world.Volumes[evidence.Target]
		if !ok {
			return fmt.Errorf("evidence %q names unknown volume %q", evidence.Kind, evidence.Target)
		}
		owner := evidence.Observed["allocation"]
		if owner == "" {
			return fmt.Errorf("evidence %q must observe an allocation", evidence.Kind)
		}
		allocation, ok := world.Allocations[owner]
		if !ok {
			return fmt.Errorf("evidence %q names unknown allocation %q", evidence.Kind, owner)
		}
		if evidence.Observed["shared"] == "true" {
			// It reads what somebody else holds, or nobody at the moment.
			allocation.mounted(volumeKey(evidence.Target), evidence.Observed["mounted_at"])
			return nil
		}
		// Attaching to the current owner is an idempotent repeat. Attaching to
		// a different one while the volume is still held would create a second
		// writer, which is the failure this whole subsystem exists to prevent.
		if volume.Owner != "" && volume.Owner != owner {
			return fmt.Errorf("volume %q is owned by allocation %q", evidence.Target, volume.Owner)
		}
		if volume.Owner != owner {
			volume.Owner = owner
			volume.Generation++
		}
		volume.held(allocation.Workload)
		// Detach releases the writer lease. The allocation remains stateful
		// until deletion, even if a later goal drops its volume declaration.
		allocation.Stateful = true
		if allocation.Volumes == nil {
			allocation.Volumes = make(map[string]uint64)
		}
		allocation.Volumes[evidence.Target] = volume.Generation
		allocation.mounted(volumeKey(evidence.Target), evidence.Observed["mounted_at"])

	case EvidenceVolumeDetached:
		volume, ok := world.Volumes[evidence.Target]
		if !ok || volume.Owner == "" {
			// Detaching an absent volume is the expected result of a replayed
			// teardown.
			return nil
		}
		owner := evidence.Observed["allocation"]
		// Only the current owner may release. A stale detach from a fenced
		// writer must not free a volume the new owner is already using.
		if volume.Owner != "" && owner != "" && volume.Owner != owner {
			return nil
		}
		if allocation, ok := world.Allocations[volume.Owner]; ok {
			delete(allocation.Volumes, evidence.Target)
			allocation.mounted(volumeKey(evidence.Target), "")
		}
		volume.Owner = ""
		// The generation advances on release as well, so a writer that was
		// detached while unreachable cannot resume against the same generation.
		volume.Generation++

	case EvidenceVolumeSnapshotted:
		volume, ok := world.Volumes[evidence.Target]
		if !ok {
			return fmt.Errorf("evidence %q names unknown volume %q", evidence.Kind, evidence.Target)
		}
		snapshot := evidence.Observed["snapshot"]
		checksum := evidence.Observed["checksum"]
		if snapshot == "" || checksum == "" {
			// A snapshot without a checksum cannot be verified at restore time,
			// which makes it a guess rather than a backup.
			return fmt.Errorf("evidence %q must observe a snapshot id and checksum", evidence.Kind)
		}
		if volume.Snapshots == nil {
			volume.Snapshots = make(map[string]string)
		}
		if existing, taken := volume.Snapshots[snapshot]; taken {
			if existing != checksum {
				// Two different contents under one snapshot id means one of them
				// is not what the operator thinks it is.
				return fmt.Errorf("snapshot %q of volume %q already exists with a different checksum",
					snapshot, evidence.Target)
			}
		} else {
			volume.SnapshotOrder = append(volume.SnapshotOrder, snapshot)
		}
		volume.Snapshots[snapshot] = checksum
		volume.LastSnapshot = snapshot
		// A snapshot taken during a quiesced handoff is the one being moved.
		if volume.Handoff != nil && volume.Handoff.Phase == HandoffQuiesced {
			volume.Handoff.Phase = HandoffSnapshotted
			volume.Handoff.Snapshot = snapshot
			volume.Handoff.Checksum = checksum
		}

	case EvidenceVolumeBackedUp:
		volume, ok := world.Volumes[evidence.Target]
		if !ok {
			return fmt.Errorf("evidence %q names unknown volume %q", evidence.Kind, evidence.Target)
		}
		snapshot := evidence.Observed["snapshot"]
		location := evidence.Observed["location"]
		checksum := evidence.Observed["checksum"]
		if snapshot == "" || location == "" {
			return fmt.Errorf("evidence %q must observe a snapshot id and location", evidence.Kind)
		}
		// A backup of content that does not match the snapshot it claims to be
		// would restore something other than what was verified.
		if recorded, known := volume.Snapshots[snapshot]; !known {
			return fmt.Errorf("volume %q has no snapshot %q to back up", evidence.Target, snapshot)
		} else if checksum != "" && checksum != recorded {
			return fmt.Errorf("backup of snapshot %q does not match its recorded checksum", snapshot)
		}
		if volume.Backups == nil {
			volume.Backups = make(map[string]string)
		}
		volume.Backups[snapshot] = location

	case EvidenceVolumeQuiesced:
		volume, ok := world.Volumes[evidence.Target]
		if !ok {
			return fmt.Errorf("evidence %q names unknown volume %q", evidence.Kind, evidence.Target)
		}
		target := evidence.Observed["to"]
		if target == "" {
			return fmt.Errorf("evidence %q must observe a target node", evidence.Kind)
		}
		if _, known := world.Nodes[target]; !known {
			return &unknownNodeError{evidence.Kind, target}
		}
		// Quiescence means no writer holds the volume. Recording it while an
		// allocation still owns it would let a move begin under a live process.
		if volume.Owner != "" {
			return fmt.Errorf("volume %q cannot be quiesced while allocation %q holds it",
				evidence.Target, volume.Owner)
		}
		volume.Handoff = &VolumeHandoff{
			From: volume.Node, To: target, Phase: HandoffQuiesced,
		}

	case EvidenceVolumeTransferred:
		volume, ok := world.Volumes[evidence.Target]
		if !ok {
			return fmt.Errorf("evidence %q names unknown volume %q", evidence.Kind, evidence.Target)
		}
		if volume.Handoff == nil {
			return fmt.Errorf("volume %q has no handoff in progress", evidence.Target)
		}
		// Transfer is only meaningful once a verified snapshot exists to move.
		if volume.Handoff.Phase != HandoffSnapshotted {
			return fmt.Errorf("volume %q must be snapshotted before transfer, not %q",
				evidence.Target, volume.Handoff.Phase)
		}
		checksum := evidence.Observed["checksum"]
		if checksum == "" {
			return fmt.Errorf("evidence %q must observe a checksum", evidence.Kind)
		}
		// The target must reproduce the checksum of the snapshot it received.
		// Anything else means it does not hold the data it claims to.
		if checksum != volume.Handoff.Checksum {
			return fmt.Errorf("transfer of volume %q does not match the snapshot checksum", evidence.Target)
		}
		volume.Handoff.Phase = HandoffTransferred

	case EvidenceVolumeAdopted:
		volume, ok := world.Volumes[evidence.Target]
		if !ok {
			return fmt.Errorf("evidence %q names unknown volume %q", evidence.Kind, evidence.Target)
		}
		if volume.Handoff == nil {
			return fmt.Errorf("volume %q has no handoff in progress", evidence.Target)
		}
		// Ownership moves only after the target has proven it holds the data.
		// Adopting earlier would point the cluster at a node that may hold
		// nothing.
		if volume.Handoff.Phase != HandoffTransferred {
			return fmt.Errorf("volume %q must be transferred before adoption, not %q",
				evidence.Target, volume.Handoff.Phase)
		}
		if evidence.Observed["node"] != volume.Handoff.To {
			return fmt.Errorf("volume %q was adopted by %q, not the handoff target %q",
				evidence.Target, evidence.Observed["node"], volume.Handoff.To)
		}
		// The volume now lives on the target. Its generation advances so any
		// writer still holding the old node's view is fenced.
		volume.Node = volume.Handoff.To
		volume.Generation++
		volume.Handoff.Phase = HandoffAdopted
		volume.Handoff = nil

	case EvidencePolicyApplied:
		node, ok := world.Nodes[evidence.Target]
		if !ok {
			return &unknownNodeError{evidence.Kind, evidence.Target}
		}
		// A node that has no firewall, or only rehearses one, was sent the rules
		// and enforces nothing. Taking its answer for an installed policy would
		// call an open service filtered. What it says instead is kept, so that
		// it is not sent the same rules in every round.
		switch {
		case isDryRun(evidence):
			node.FirewallMissing = FirewallRehearses
			return nil
		case evidence.Observed["enforced"] == "false":
			node.FirewallMissing = FirewallAbsent
			return nil
		}
		// Recording the applied fingerprint is what lets the next round tell a
		// node already enforcing the current policy from one that is not.
		node.FirewallMissing = ""
		node.PolicyFingerprint = evidence.Observed["fingerprint"]

	case EvidenceZonePublished:
		node, ok := world.Nodes[evidence.Target]
		if !ok {
			return &unknownNodeError{evidence.Kind, evidence.Target}
		}
		// A node may serve no names at all. That is allowed, and it is not the
		// same as serving these.
		if node.ResolverMissing = evidence.Observed["served"] == "false"; node.ResolverMissing {
			node.ZoneFingerprint = ""
			return nil
		}
		// Recording what the resolver accepted is what lets the next round tell
		// an already-current node from one that still needs the update.
		node.ZoneFingerprint = evidence.Observed["fingerprint"]
		// Publishing names records that a resolver accepted the zone. The names
		// themselves are derived from the directory on demand rather than stored,
		// so there is nothing here to keep in sync with what is serving.

	case EvidenceImagesCollected:
		node, ok := world.Nodes[evidence.Target]
		if !ok {
			return &unknownNodeError{evidence.Kind, evidence.Target}
		}
		// A dry run lists what it would reclaim and reclaims nothing. Treating
		// that list as removed would make the world forget images still on
		// disk and pull them again for no reason.
		if isDryRun(evidence) {
			break
		}
		// A reclaimed image is no longer present on the node, so anything that
		// needs it must pull again. Recording that is what keeps the world from
		// believing an image is cached when its bytes are gone.
		for _, image := range splitLines(evidence.Observed["reclaimed"]) {
			delete(node.Images, image)
		}

	case EvidenceSnapshotsPruned:
		volume, ok := world.Volumes[evidence.Target]
		if !ok {
			return fmt.Errorf("evidence %q names unknown volume %q", evidence.Kind, evidence.Target)
		}
		// A dry run reports what it would remove. Projecting that as removal
		// would make every listed snapshot unrestorable while its bytes are
		// still on disk, which is the opposite of what a rehearsal is for.
		if isDryRun(evidence) {
			break
		}
		// The removed ids are reported as a newline-separated list. Dropping
		// them from the world is what makes a pruned snapshot unrestorable, so
		// no one can name a snapshot whose bytes are gone.
		for _, id := range splitLines(evidence.Observed["removed"]) {
			delete(volume.Snapshots, id)
			delete(volume.Backups, id)
			volume.SnapshotOrder = removeString(volume.SnapshotOrder, id)
		}
		if _, ok := volume.Snapshots[volume.LastSnapshot]; !ok {
			// The most recent surviving snapshot becomes last-known.
			volume.LastSnapshot = ""
			if len(volume.SnapshotOrder) > 0 {
				volume.LastSnapshot = volume.SnapshotOrder[len(volume.SnapshotOrder)-1]
			}
		}

	case EvidenceDatabaseBackedUp:
		volume, ok := world.Volumes[evidence.Target]
		if !ok {
			return fmt.Errorf("evidence %q names unknown volume %q", evidence.Kind, evidence.Target)
		}
		label := evidence.Observed["label"]
		checksum := evidence.Observed["checksum"]
		if label == "" || checksum == "" {
			return fmt.Errorf("evidence %q must observe a backup label and checksum", evidence.Kind)
		}
		// A database backup is a consistent snapshot the engine produced, so it
		// is a first-class snapshot the same way a filesystem one is. It becomes
		// a recovery point and can be verified and pruned like any other.
		if volume.Snapshots == nil {
			volume.Snapshots = make(map[string]string)
		}
		if _, exists := volume.Snapshots[label]; !exists {
			volume.SnapshotOrder = append(volume.SnapshotOrder, label)
		}
		volume.Snapshots[label] = checksum
		volume.LastSnapshot = label

	case EvidenceBackupVerified:
		volume, ok := world.Volumes[evidence.Target]
		if !ok {
			return fmt.Errorf("evidence %q names unknown volume %q", evidence.Kind, evidence.Target)
		}
		snapshot := evidence.Observed["snapshot"]
		if snapshot == "" {
			return fmt.Errorf("evidence %q must observe a snapshot id", evidence.Kind)
		}
		// A failed verification records nothing as verified. Recording a time
		// on failure would tell an operator a broken backup is recoverable.
		if evidence.Observed["verified"] != "true" {
			return nil
		}
		if _, known := volume.Snapshots[snapshot]; !known {
			return fmt.Errorf("verification names unknown snapshot %q of volume %q", snapshot, evidence.Target)
		}
		// Older simulations omitted the checksum. They can still be replayed,
		// but cannot establish a verified recovery point.
		checksum := evidence.Observed["checksum"]
		if checksum == "" {
			return nil
		}
		if checksum != volume.Snapshots[snapshot] {
			return fmt.Errorf("verification of snapshot %q does not match the recorded checksum", snapshot)
		}
		volume.VerifiedSnapshot = snapshot
		if !evidence.ObservedAt.IsZero() {
			volume.VerifiedAt = evidence.ObservedAt
		}

	case EvidenceVolumeRestored:
		volume, ok := world.Volumes[evidence.Target]
		if !ok {
			return fmt.Errorf("evidence %q names unknown volume %q", evidence.Kind, evidence.Target)
		}
		snapshot := evidence.Observed["snapshot"]
		if snapshot == "" {
			return fmt.Errorf("evidence %q must observe a snapshot id", evidence.Kind)
		}
		if _, known := volume.Snapshots[snapshot]; !known {
			return fmt.Errorf("volume %q was restored from unknown snapshot %q", evidence.Target, snapshot)
		}
		volume.RestoredFrom = snapshot

	case EvidenceSecretMounted:
		allocation, ok := world.Allocations[evidence.Target]
		if !ok {
			return fmt.Errorf("evidence %q names unknown allocation %q", evidence.Kind, evidence.Target)
		}
		name := evidence.Observed["secret"]
		version := evidence.Observed["version"]
		if name == "" || version == "" {
			return fmt.Errorf("evidence %q must observe a secret name and version", evidence.Kind)
		}
		if allocation.Secrets == nil {
			allocation.Secrets = make(map[string]string)
		}
		// Only the version is recorded. The projection is serialized into the
		// durable log, so anything stored here is stored forever.
		allocation.Secrets[name] = version
		allocation.mounted(secretKey(name), evidence.Observed["mounted_at"])

	case EvidenceNetworkAttached:
		allocation, ok := world.Allocations[evidence.Target]
		if !ok {
			return fmt.Errorf("evidence %q names unknown allocation %q", evidence.Kind, evidence.Target)
		}
		address := evidence.Observed["address"]
		if address == "" {
			return fmt.Errorf("evidence %q must observe an address", evidence.Kind)
		}
		// The address is rendered into other nodes' firewall rules and service
		// zones, so it must be exactly an address. A node reporting text with a
		// newline in it would otherwise be writing nft statements of its own.
		canonical, err := canonicalIPv4(address)
		if err != nil {
			return fmt.Errorf("evidence %q: %w", evidence.Kind, err)
		}
		allocation.Address = canonical

	case EvidenceNetworkDetached:
		allocation, ok := world.Allocations[evidence.Target]
		if !ok {
			// Detaching a network from an allocation that is already gone is
			// the expected result of a replayed teardown.
			return nil
		}
		allocation.Address = ""

	case EvidenceAllocationRunning:
		allocation, ok := world.Allocations[evidence.Target]
		if !ok {
			return fmt.Errorf("evidence %q names unknown allocation %q", evidence.Kind, evidence.Target)
		}
		// Running is not ready. Readiness requires separate probe evidence so
		// that an executor cannot declare its own work successful.
		allocation.Phase = AllocationRunning
		if allocation.StartedAt.IsZero() {
			allocation.StartedAt = evidence.ObservedAt
		}

	case EvidenceAllocationRestarted:
		allocation, ok := world.Allocations[evidence.Target]
		if !ok {
			return fmt.Errorf("evidence %q names unknown allocation %q", evidence.Kind, evidence.Target)
		}
		restarted(world, allocation, evidence.ObservedAt)

	case EvidenceAllocationReady:
		allocation, ok := world.Allocations[evidence.Target]
		if !ok {
			return fmt.Errorf("evidence %q names unknown allocation %q", evidence.Kind, evidence.Target)
		}
		if allocation.Phase != AllocationRunning {
			return fmt.Errorf("allocation %q cannot be ready in phase %q", evidence.Target, allocation.Phase)
		}
		applyReadiness(world, allocation, evidence)

	case EvidenceJobObserved:
		allocation, ok := world.Allocations[evidence.Target]
		if !ok {
			return fmt.Errorf("evidence %q names unknown allocation %q", evidence.Kind, evidence.Target)
		}
		return projectJob(world, allocation, evidence)

	case EvidenceNodeCordoned:
		node, ok := world.Nodes[evidence.Target]
		if !ok {
			return &unknownNodeError{evidence.Kind, evidence.Target}
		}
		// Only a cordon that says it was automatic is. One that does not may
		// be an operator's, or from before the difference was recorded, when
		// every cordon stood until an operator lifted it.
		node.cordon(evidence.Observed["reason"], evidence.Observed["automatic"] == "true")

	case EvidenceNodeUncordoned:
		node, ok := world.Nodes[evidence.Target]
		if !ok {
			return &unknownNodeError{evidence.Kind, evidence.Target}
		}
		node.uncordon(evidence.Observed["automatic"] == "true")

	case EvidenceNodeReachable, EvidenceNodeUnreachable:
		node, ok := world.Nodes[evidence.Target]
		if !ok {
			return &unknownNodeError{evidence.Kind, evidence.Target}
		}
		// Only health changes. A cordon is a separate decision and must survive
		// a node going away and coming back, or a machine an operator took out
		// of service would return to the scheduler the moment it reconnected.
		if evidence.Kind == EvidenceNodeReachable {
			node.Healthy = true
			node.UnhealthySince = time.Time{}
			if identity := evidence.Observed["identity"]; identity != "" {
				node.Identity = identity
			}
			node.forgetInstalled()
			// The machine may have been off, and its supervisor is starting everything
			// now. How long something did not serve before that says nothing any more.
			for _, allocation := range world.Allocations {
				if allocation.Node == node.ID && !allocation.UnreadySince.IsZero() {
					allocation.StartedAt = evidence.ObservedAt
				}
			}
			break
		}
		// The first observation of an outage is the one that dates it. A repeat
		// must not restart the clock that decides when the node has failed.
		if node.Healthy || node.UnhealthySince.IsZero() {
			node.UnhealthySince = evidence.ObservedAt
		}
		node.Healthy = false

	case EvidenceAllocationStopped:
		allocation, ok := world.Allocations[evidence.Target]
		if !ok {
			return fmt.Errorf("evidence %q names unknown allocation %q", evidence.Kind, evidence.Target)
		}
		// Recorded before the phase changes, because the ledger asks whether
		// this took away capacity that was live. Replaying a stop onto an
		// already-stopped allocation therefore charges nothing.
		recordDisruption(world, allocation, evidence.Kind, evidence.ObservedAt)
		// A stopped allocation is never ready. Clearing readiness here keeps a
		// stale ready flag from satisfying a goal or authorizing a route.
		allocation.Phase = AllocationStopped
		allocation.Ready = false
		allocation.ReadySince = time.Time{}

	case EvidenceAllocationAbandoned:
		// Not charged as a disruption. The capacity was lost with the node, and
		// spending the budget on recording that would slow the repair.
		return abandonAllocation(world, evidence.Observed["node"], evidence.Target, evidence.ObservedAt)

	case EvidenceAllocationReclaimed:
		return reclaimAllocation(world, evidence.Observed["node"], evidence.Target)

	case EvidenceAbandonedRemoved:
		removeAbandoned(world, evidence.Observed["node"], evidence.Target)

	case EvidenceAllocationFailed:
		allocation, ok := world.Allocations[evidence.Target]
		if !ok {
			return fmt.Errorf("evidence %q names unknown allocation %q", evidence.Kind, evidence.Target)
		}
		allocation.Phase = AllocationStopped
		allocation.Ready = false
		allocation.ReadySince = time.Time{}
		allocation.ExitCode = observedInt(evidence, "exit_code")
		allocation.Restarts = observedInt(evidence, "restarts")
		// A failure is not counted as a disruption: the capacity was lost by
		// the workload itself, not spent by the control plane, and charging it
		// to the budget would stop the cluster from repairing what broke.
		recordFailure(world, evidence.Target, evidence.ObservedAt)

	case EvidenceAllocationSuperseded:
		allocation, ok := world.Allocations[evidence.Target]
		if !ok || allocation.UID == "" || allocation.UID != evidence.Observed["gone"] {
			return nil
		}
		// Nothing was taken away by this, so it is not charged as a disruption.
		if node, ok := world.Nodes[allocation.Node]; ok {
			node.Used = node.Used.Subtract(allocation.Resources)
			node.BudgetUsed = node.BudgetUsed.Subtract(allocation.Budget)
		}
		// Whether a job got as far as finishing is not known any more, so it is up to its
		// retries, as when its node is lost.
		if !allocation.Slot.IsZero() && allocation.Phase != AllocationStopped {
			copyEnded(world, allocation, "another copy is in its place on the node", evidence.ObservedAt)
		}
		delete(world.Allocations, evidence.Target)

	case EvidenceAllocationDeleted:
		allocation, ok := world.Allocations[evidence.Target]
		if !ok {
			// Deleting an already-absent allocation is the expected result of a
			// replayed delete, so the projection stays idempotent.
			return nil
		}
		if node, ok := world.Nodes[allocation.Node]; ok {
			node.Used = node.Used.Subtract(allocation.Resources)
			// The agent budget reserved at creation is released with the
			// allocation, exactly as simulation releases it. Otherwise a node's
			// agent capacity drains a little with every deleted agent.
			node.BudgetUsed = node.BudgetUsed.Subtract(allocation.Budget)
		}
		recordDisruption(world, allocation, evidence.Kind, evidence.ObservedAt)
		// Replacing a copy that restarts did not help is the last repair there is.
		if repairSteps(*world, allocation) == MaxRestartsInPlace && !allocation.UnreadySince.IsZero() {
			recordRepair(world, allocation, evidence.ObservedAt)
		}
		delete(world.Allocations, evidence.Target)

	case EvidenceRoutePublished, EvidenceRouteReachable:
		if evidence.Target == "" {
			return fmt.Errorf("evidence %q must name a route host", evidence.Kind)
		}
		if _, measured := evidence.Observed["reachable"]; measured {
			return measureRoute(world, evidence)
		}
		// In history from before the two were told apart, a published route is
		// called reachable. It has no fingerprint, so it is published again.
		host, path := splitRouteKey(evidence.Target)
		publishRoute(world, Route{
			Host: host, Path: path, Workload: evidence.Observed["workload"],
			Port: observedInt(evidence, "port"), Exposure: evidence.Observed["exposure"],
			Node: evidence.Observed["node"], Fingerprint: evidence.Observed["fingerprint"],
			Rules: evidence.Observed["rules"], Login: evidence.Observed["login"],
			Aliases: splitAliases(evidence.Observed["aliases"]),
		})

	case EvidenceRouteRemoved:
		removeRoute(world, evidence.Target, evidence.Observed["node"])

	case EvidenceToolsGranted:
		allocation, ok := world.Allocations[evidence.Target]
		if !ok {
			return fmt.Errorf("evidence %q names unknown allocation %q", evidence.Kind, evidence.Target)
		}
		if allocation.Phase != AllocationCreated {
			return fmt.Errorf("allocation %q cannot receive tools in phase %q",
				evidence.Target, allocation.Phase)
		}
		// The world records that an envelope was installed and how large it was.
		// The grants themselves come from the authorized action, not from what
		// the node reports back, so a compromised node cannot widen its own
		// envelope by describing a larger one in evidence.
		// The count is node-supplied and sizes an allocation, so it is bounded
		// before use: a negative value would panic the projection and a huge
		// one would exhaust memory, on every replay of the log that holds it.
		count := observedInt(evidence, "count")
		if count < 0 || count > maxToolGrants {
			return fmt.Errorf("evidence %q reports %d tools, outside 0-%d",
				evidence.Kind, count, maxToolGrants)
		}
		allocation.Tools = make([]ToolGrant, 0, count)
		for i := 0; i < count; i++ {
			allocation.Tools = append(allocation.Tools, ToolGrant{})
		}
		// Only ever compared with the envelope the goal declares. A node that
		// reports another one is asked to replace the copy, and gains nothing.
		allocation.Envelope = evidence.Observed["envelope"]

	case EvidenceAgentReady:
		allocation, ok := world.Allocations[evidence.Target]
		if !ok {
			return fmt.Errorf("evidence %q names unknown allocation %q", evidence.Kind, evidence.Target)
		}
		if allocation.Phase != AllocationRunning {
			return fmt.Errorf("allocation %q cannot be ready in phase %q", evidence.Target, allocation.Phase)
		}
		// Agent readiness means provider reachable and budget remaining. Both
		// are observed by the node runtime; neither is the agent's own claim.
		applyReadiness(world, allocation, evidence)

	case EvidenceAgentSpent:
		allocation, ok := world.Allocations[evidence.Target]
		if !ok {
			return fmt.Errorf("evidence %q names unknown allocation %q", evidence.Kind, evidence.Target)
		}
		// Spend only ever increases, in every dimension independently. A lower
		// reading is a stale or replayed observation, and accepting any part of
		// it would let an exhausted agent look affordable again: a stale tool
		// call count alone is enough to un-exhaust an agent whose token spend
		// still reads current.
		allocation.Spent = maxBudget(allocation.Spent, observedBudget(evidence))
		// An agent that hit its ceiling is no longer ready. It cannot do work,
		// and leaving it ready would let it satisfy a goal it cannot serve.
		if allocation.Exhausted() {
			allocation.Ready = false
		}

	case EvidenceAgentDraining:
		allocation, ok := world.Allocations[evidence.Target]
		if !ok {
			return fmt.Errorf("evidence %q names unknown allocation %q", evidence.Kind, evidence.Target)
		}
		allocation.Draining = true
		// A draining agent stops accepting new work but is still serving what it
		// holds, so readiness is unchanged here. Only the drained observation
		// reports that it finished.
		if task, reported := evidence.Observed["task"]; reported {
			allocation.Task = task
		}

	case EvidenceAllocationDrained:
		allocation, ok := world.Allocations[evidence.Target]
		if !ok {
			return fmt.Errorf("evidence %q names unknown allocation %q", evidence.Kind, evidence.Target)
		}
		// Drained means the instance released its task. This is what makes the
		// following stop non-destructive, so it is recorded only from the node's
		// observation of an empty task slot.
		allocation.Draining = true
		allocation.Task = ""
		allocation.Ready = false
		allocation.ReadySince = time.Time{}
		recordDisruption(world, allocation, evidence.Kind, evidence.ObservedAt)

	case EvidenceProviderReachable:
		node, ok := world.Nodes[evidence.Observed["node"]]
		if !ok {
			return &unknownNodeError{evidence.Kind, evidence.Observed["node"]}
		}
		provider := evidence.Target
		if provider == "" {
			return fmt.Errorf("evidence %q must name a provider", evidence.Kind)
		}
		if node.Providers == nil {
			node.Providers = make(map[string]ProviderReach)
		}
		// A measurement older than the one already recorded is a reordered or
		// replayed report. Accepting it would let a stale success overwrite a
		// fresh failure, which is the direction that places agents onto a node
		// that has since lost its egress.
		if existing, seen := node.Providers[provider]; seen &&
			!existing.ObservedAt.IsZero() && evidence.ObservedAt.Before(existing.ObservedAt) {
			return nil
		}
		node.Providers[provider] = ProviderReach{
			Reachable:  evidence.Observed["reachable"] == "true",
			ObservedAt: evidence.ObservedAt,
			ExpiresAt:  evidence.ExpiresAt,
			Detail:     evidence.Observed["detail"],
		}

	case EvidenceApprovalGranted:
		if evidence.Target == "" {
			return fmt.Errorf("evidence %q must name an approval", evidence.Kind)
		}
		goalID := evidence.Observed["goal"]
		scope := evidence.Observed["scope"]
		if goalID == "" || scope == "" {
			return fmt.Errorf("evidence %q must name a goal and scope", evidence.Kind)
		}
		// The scope is re-checked here rather than trusted from the event. A log
		// is replayed on every start, and a scope the kernel does not gate on
		// would materialize an approval that authorizes nothing while appearing
		// in the world as though it did.
		if _, known := ApprovalScopes[scope]; !known {
			return fmt.Errorf("evidence %q names ungated scope %q", evidence.Kind, scope)
		}
		if world.Approvals == nil {
			world.Approvals = make(map[string]*Approval)
		}
		workload := evidence.Observed["rollback_workload"]
		if scope == "rollback" && workload != "" {
			target, subject := evidence.Observed["rollback"], evidence.Observed["subject"]
			if !digestPattern.MatchString(subject) || !digestPattern.MatchString(target) ||
				subject == target || world.KnownGood[workload] != target {
				return fmt.Errorf("rollback must name distinct pinned images and the known-good target for %q", workload)
			}
		}
		if scope == ScopeInitStep {
			if err := decideInit(world, evidence.Observed["init_workload"], evidence.Observed["subject"], evidence.Observed["decision"]); err != nil {
				return err
			}
		}
		world.Approvals[evidence.Target] = &Approval{
			ID: evidence.Target, GoalID: goalID, Scope: scope,
			IssuedBy: evidence.Observed["issued_by"], Granted: true,
			IssuedAt: evidence.ObservedAt, ExpiresAt: evidence.ExpiresAt,
			Revision: uint64(observedInt(evidence, "revision")),
			Reason:   evidence.Observed["reason"],
			// A rollback grant carries the two versions it was issued about, so
			// a restarted server resumes the same compensation rather than
			// re-deriving it from a world that has since moved.
			Subject:          evidence.Observed["subject"],
			Rollback:         evidence.Observed["rollback"],
			rollbackWorkload: workload,
			Generation:       observedUint(evidence, "generation"),
			unbound:          evidence.Observed["generation"] == "",
			Decision:         evidence.Observed["decision"],
		}

	case EvidenceApprovalRevoked:
		approval, ok := world.Approvals[evidence.Target]
		if !ok {
			// Revoking an absent approval is the expected result of a replayed
			// revocation, so the projection stays idempotent.
			return nil
		}
		// The record is kept rather than deleted. An operator reviewing what
		// happened needs to see that a grant existed and was withdrawn, not an
		// absence that looks like it was never issued.
		approval.Granted = false
		if evidence.ObservedAt.After(approval.RevokedAt) {
			approval.RevokedAt = evidence.ObservedAt
		}

	case EvidenceDiagnosisRecorded:
		// Deliberately projects nothing. A diagnosis explains recorded history;
		// it observes no new fact about the world. Letting it write state would
		// hand a model-influenced artifact a path into the projection that the
		// kernel authorizes actions against, which is exactly the authority a
		// model must never have. The event is kept for audit and ignored here.
		return nil

	case EvidenceGoalStatus:
		return projectGoalStatus(world, evidence)

	case EvidenceInitIntended, EvidenceInitStarted, EvidenceInitObserved:
		return projectInit(world, evidence)

	case EvidenceQueueObserved:
		if evidence.Target == "" {
			return fmt.Errorf("evidence %q must name a queue", evidence.Kind)
		}
		queue, ok := world.Queues[evidence.Target]
		if !ok {
			return fmt.Errorf("evidence %q names unknown queue %q", evidence.Kind, evidence.Target)
		}
		// Depth is a measured fact with a time, because scaling on a stale depth
		// would keep adding workers for work that has already drained.
		queue.Depth = observedInt(evidence, "depth")
		queue.InFlight = observedInt(evidence, "in_flight")
		queue.ObservedAt = evidence.ObservedAt

	default:
		return fmt.Errorf("unknown evidence kind %q", evidence.Kind)
	}
	return nil
}

func observedResources(evidence Evidence) (Resources, error) {
	resources := Resources{
		CPUMillis: observedInt(evidence, "cpu_millis"),
		MemoryMB:  observedInt(evidence, "memory_mb"),
	}
	if resources.CPUMillis < 1 || resources.MemoryMB < 1 {
		return Resources{}, fmt.Errorf("evidence %q must observe positive resources", evidence.Kind)
	}
	return resources, nil
}

// observedBudget reads budget fields from evidence.
//
// Unlike observedResources, a zero budget is not an error: ordinary workloads
// carry none, and their creation evidence has no budget fields at all.
func observedBudget(evidence Evidence) Budget {
	return Budget{
		Tokens:      observedInt(evidence, "tokens"),
		CostMillis:  observedInt(evidence, "cost_millis"),
		WallSeconds: observedInt(evidence, "wall_seconds"),
		ToolCalls:   observedInt(evidence, "tool_calls"),
	}
}

// applyReadiness records a readiness observation on an allocation.
//
// Container readiness and agent readiness both land here. They differ in what
// the node measures, not in what readiness means to the world, and keeping one
// implementation is what stops the two from drifting apart.
//
// ReadySince is restarted when a copy is found not to serve, so a consumer asking
// how long an allocation has been healthy gets the length of the current run and
// not the sum of several interrupted ones.
//
// A time in which nobody looked is no part of it either, but it does not take back
// what was measured before: any slow action keeps the next look waiting, for
// another service too, and a canary on a busy cluster would start over for ever.
// So ReadySince moves on by the length of the gap. One as long as it takes to give a
// node up says nothing about the run any more.
func applyReadiness(world *World, allocation *Allocation, evidence Evidence) {
	ready := evidence.Observed["ready"] == "true"
	// An observation that had already expired by the time this one was made leaves a
	// gap, which is exactly what must not be counted as health.
	var gap time.Duration
	if !allocation.ReadyExpiresAt.IsZero() {
		gap = max(0, evidence.ObservedAt.Sub(allocation.ReadyExpiresAt))
	}
	if ready {
		allocation.Served, allocation.Problem = true, ""
		if process := evidence.Observed["pid"]; process != "" {
			allocation.Process = process
		}
		allocation.UnreadySince, allocation.UnreadySeen = time.Time{}, time.Time{}
	} else {
		allocation.measuredUnready(world, evidence)
	}
	switch {
	case !ready:
		allocation.ReadySince = time.Time{}
	case !allocation.Ready || allocation.ReadySince.IsZero() || gap >= NodeFailureGrace:
		allocation.ReadySince = evidence.ObservedAt
	default:
		allocation.ReadySince = allocation.ReadySince.Add(gap)
	}

	allocation.Ready = ready
	// Carrying the expiry into the world lets the verifier reject a goal whose
	// readiness is merely remembered rather than currently observed.
	allocation.ReadyExpiresAt = evidence.ExpiresAt
	if ready {
		// Observed healthy, so the failure history stops counting. Clearing on
		// recovery rather than decaying on a timer is what makes the backoff
		// measure consecutive failures: a target that recovers starts from
		// zero and one that keeps flapping keeps escalating.
		clearBackoff(world, allocation.ID)
		// An image that has been observed serving becomes the version a failed
		// rollout may return to. Recording it here, from evidence, means a
		// rollback target is always one this cluster saw working.
		if world.KnownGood == nil {
			world.KnownGood = make(map[string]string)
		}
		world.KnownGood[allocation.Workload] = allocation.Image
	}
}

func observedInt(evidence Evidence, key string) int {
	value := 0
	if _, err := fmt.Sscanf(evidence.Observed[key], "%d", &value); err != nil {
		return 0
	}
	return value
}

func observedUint(evidence Evidence, key string) uint64 {
	value, err := strconv.ParseUint(evidence.Observed[key], 10, 64)
	if err != nil {
		return 0
	}
	return value
}

// splitLines splits a newline-separated observed value into non-empty entries.
func splitLines(value string) []string {
	if value == "" {
		return nil
	}
	var out []string
	for _, line := range strings.Split(value, "\n") {
		if line != "" {
			out = append(out, line)
		}
	}
	return out
}

// removeString returns values with the first occurrence of target removed.
func removeString(values []string, target string) []string {
	for i, v := range values {
		if v == target {
			return append(values[:i], values[i+1:]...)
		}
	}
	return values
}

// prunableSnapshots returns the snapshots that may be removed while keeping
// `retain` recent ones and every protected snapshot.
//
// Protection is the whole safety of pruning. A snapshot is never removed if it
// is the last-known recovery point, has been shipped off-host (the backup is
// the only copy that survives host loss, and its record must not dangle), or is
// among the most recent `retain`. Everything else is churn an operator does not
// need to keep.
func prunableSnapshots(volume *Volume, retain int) []string {
	if retain < 1 {
		retain = 1
	}
	protected := make(map[string]bool)
	if volume.LastSnapshot != "" {
		protected[volume.LastSnapshot] = true
	}
	for id := range volume.Backups {
		protected[id] = true
	}
	// Keep the most recent `retain`, counting from the end of the order.
	kept := 0
	for i := len(volume.SnapshotOrder) - 1; i >= 0 && kept < retain; i-- {
		protected[volume.SnapshotOrder[i]] = true
		kept++
	}

	var removable []string
	for _, id := range volume.SnapshotOrder {
		if !protected[id] {
			removable = append(removable, id)
		}
	}
	return removable
}

// isDryRun reports evidence describing a rehearsal rather than a change.
func isDryRun(evidence Evidence) bool {
	return evidence.Observed["dry_run"] == "true"
}

// maxBudget takes the larger reading in each dimension.
func maxBudget(a, b Budget) Budget {
	return Budget{
		Tokens:      max(a.Tokens, b.Tokens),
		CostMillis:  max(a.CostMillis, b.CostMillis),
		WallSeconds: max(a.WallSeconds, b.WallSeconds),
		ToolCalls:   max(a.ToolCalls, b.ToolCalls),
	}
}
