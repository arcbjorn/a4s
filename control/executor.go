package control

import (
	"context"
	"fmt"
	"slices"
	"strings"
)

// Executor mutates the data plane and reports what it observed. It is not the
// source of truth for world state: the engine advances the world by projecting
// returned evidence, never by trusting an executor's internal view.
type Executor interface {
	Execute(Action) (Evidence, error)
}

// WorldSource supplies the materialized world projection. In the spike it is
// backed by in-memory projection of evidence; the server will rebuild it from
// the durable event log.
type WorldSource interface {
	World() World
}

// BoundExecutor is implemented by executors that issue capabilities on behalf
// of an authorized proposal. The engine tells such an executor which
// authorization the following actions belong to, so the capability it issues
// carries that provenance and cannot be reused for unrelated work.
type BoundExecutor interface {
	Bind(goalID, proposalID string, revision uint64, leaseID string)
}

// ContextExecutor is implemented by executors that can give up an action which takes
// too long, if it is one that leaves nothing half done. The others are finished whatever
// the context says.
type ContextExecutor interface {
	ExecuteContext(context.Context, Action) (Evidence, error)
}

// NotSent says that an action never left for its node. It is tried again like one that
// failed, and says nothing about whether the node could carry it out.
type NotSent struct{ Reason error }

func (e *NotSent) Error() string { return e.Reason.Error() }
func (e *NotSent) Unwrap() error { return e.Reason }

// ReachabilityChecker is implemented by executors that know, before sending
// anything, whether an action's node can be reached.
type ReachabilityChecker interface {
	Reachable(Action) error
}

// MemoryExecutor is the deterministic data plane used by the spike. The real
// node executor maps the same typed actions to containerd, CNI, volumes, and a
// gateway without changing the agent/kernel contract.
//
// It deliberately reports only what a real executor could observe. Readiness in
// particular is not asserted here: the executor reports allocation.running, and
// a separate probe must produce allocation.ready evidence.
type MemoryExecutor struct {
	world World
	// JobExit decides how a simulated copy of a job ends: whether it has, and with
	// which exit code. Without one every job succeeds as soon as it is looked at.
	JobExit func(Allocation) (finished bool, code int)
	// InitExit decides the same for an attempt at an init step.
	InitExit func(Allocation, InitAttempt) (state InitPhase, code int)
}

func NewMemoryExecutor(world World) *MemoryExecutor {
	world.normalize()
	return &MemoryExecutor{world: cloneWorld(world)}
}

func (e *MemoryExecutor) World() World {
	return cloneWorld(e.world)
}

// observeJob reports how far a simulated copy of a job has got.
func (e *MemoryExecutor) observeJob(allocation *Allocation) (bool, map[string]string, error) {
	finished, code := true, 0
	if e.JobExit != nil {
		finished, code = e.JobExit(*allocation)
	}
	observed := map[string]string{"observer": "memory-executor"}
	if finished {
		observed["exit_code"] = fmt.Sprint(code)
	}
	return finished, observed, nil
}

// ObserveReadiness implements ReadinessObserver for the in-memory data plane.
// It reports readiness only for an allocation the simulated world shows as
// running, which mirrors what a real process probe can determine.
func (e *MemoryExecutor) ObserveReadiness(target ProbeTarget) (bool, map[string]string, error) {
	if target.Kind == ProbeRoute {
		return e.observeRoute(target)
	}
	allocation, ok := e.world.Allocations[target.Allocation]
	if !ok {
		return false, nil, fmt.Errorf("allocation %q does not exist", target.Allocation)
	}
	// A probe against a node the control plane cannot reach does not come back
	// saying yes. Reporting readiness for a workload on an unreachable node
	// would make the simulation claim something no real measurement could, and
	// would hide every failure that begins with a node going away.
	node, known := e.world.Nodes[allocation.Node]
	reachable := known && node.Healthy
	if target.Kind == ProbeInit {
		if !reachable || target.Init == nil {
			return false, nil, fmt.Errorf("node %q does not say how the step is doing", allocation.Node)
		}
		state, code := InitSucceeded, 0
		if e.InitExit != nil {
			state, code = e.InitExit(*allocation, *target.Init)
		}
		observed := map[string]string{"observer": "memory-executor", "state": string(state), "exit_code": fmt.Sprint(code)}
		ObserveInit(observed, *target.Init)
		return state != InitRunning, observed, nil
	}
	if target.Kind == ProbeJob {
		if !reachable {
			return false, nil, fmt.Errorf("node %q is not answering", allocation.Node)
		}
		return e.observeJob(allocation)
	}
	return reachable && allocation.Phase == AllocationRunning, map[string]string{
		"phase":    string(allocation.Phase),
		"observer": "memory-executor",
	}, nil
}

// observeRoute answers for the simulated gateway, which reaches a workload as
// long as a copy of it runs where the gateway's node can connect to.
func (e *MemoryExecutor) observeRoute(target ProbeTarget) (bool, map[string]string, error) {
	route, node := e.world.Routes[target.Host], e.world.Nodes[target.Node]
	if route == nil || node == nil || !node.Healthy {
		return false, nil, fmt.Errorf("no gateway to ask for host %q", target.Host)
	}
	for _, allocation := range e.world.Allocations {
		if allocation.Workload == route.Workload && e.world.carries(route.Node, allocation.Node) &&
			allocation.Phase == AllocationRunning {
			return true, map[string]string{"node": route.Node, "fingerprint": route.Fingerprint}, nil
		}
	}
	return false, map[string]string{"node": route.Node, "fingerprint": route.Fingerprint,
		"problem": "no copy is running"}, nil
}

// Project advances the executor's view of the world from evidence. The engine
// owns this call; the executor never advances the world from its own actions.
func (e *MemoryExecutor) Project(evidence Evidence) error {
	next, err := Project(e.world, evidence)
	if err != nil {
		return err
	}
	e.world = next
	return nil
}

func (e *MemoryExecutor) Execute(action Action) (Evidence, error) {
	switch action.Kind {
	case ActionBeginInit:
		return LocalEvidence(action)

	case ActionStartInit:
		if _, ok := e.world.Allocations[action.Target]; !ok || action.Init == nil {
			return Evidence{}, fmt.Errorf("allocation %q does not exist, or no step was named", action.Target)
		}
		observed := map[string]string{}
		ObserveInit(observed, *action.Init)
		return Evidence{Kind: EvidenceInitStarted, Target: action.Target, Observed: observed}, nil

	case ActionPullImage:
		if _, ok := e.world.Nodes[action.Node]; !ok {
			return Evidence{}, fmt.Errorf("node %q does not exist", action.Node)
		}
		return Evidence{
			Kind: EvidenceImagePresent, Target: action.Image,
			Observed: map[string]string{"node": action.Node, "image": action.Image},
		}, nil

	case ActionCreateAllocation:
		if _, ok := e.world.Nodes[action.Node]; !ok {
			return Evidence{}, fmt.Errorf("node %q does not exist", action.Node)
		}
		observed := map[string]string{
			"node": action.Node, "workload": action.Workload,
			"image": action.Image, "replica": fmt.Sprint(action.Replica),
			"cpu_millis": fmt.Sprint(action.Resources.CPUMillis),
			"memory_mb":  fmt.Sprint(action.Resources.MemoryMB),
		}
		ObserveLaunch(observed, action)
		if !action.Budget.IsZero() {
			observed["tokens"] = fmt.Sprint(action.Budget.Tokens)
			observed["cost_millis"] = fmt.Sprint(action.Budget.CostMillis)
			observed["wall_seconds"] = fmt.Sprint(action.Budget.WallSeconds)
			observed["tool_calls"] = fmt.Sprint(action.Budget.ToolCalls)
		}
		return Evidence{
			Kind: EvidenceAllocationCreated, Target: action.Target,
			Observed: observed,
		}, nil

	case ActionCreateVolume:
		if action.Volume == nil {
			return Evidence{}, fmt.Errorf("create volume requires a volume reference")
		}
		if _, ok := e.world.Nodes[action.Node]; !ok {
			return Evidence{}, fmt.Errorf("node %q does not exist", action.Node)
		}
		return Evidence{
			Kind: EvidenceVolumeCreated, Target: action.Volume.Name,
			Observed: map[string]string{"node": action.Node},
		}, nil

	case ActionAttachVolume:
		if action.Volume == nil {
			return Evidence{}, fmt.Errorf("attach volume requires a volume reference")
		}
		if _, ok := e.world.Allocations[action.Target]; !ok {
			return Evidence{}, fmt.Errorf("allocation %q does not exist", action.Target)
		}
		observed := map[string]string{"allocation": action.Target}
		ObserveVolume(observed, *action.Volume)
		return Evidence{Kind: EvidenceVolumeAttached, Target: action.Volume.Name, Observed: observed}, nil

	case ActionCordonNode, ActionUncordonNode:
		// Cordoning changes no host state, so there is nothing for a data-plane
		// executor to do. It is still an action rather than a control-plane
		// side effect, because it is a decision that must be proposed,
		// authorized, and recorded like any other.
		if _, ok := e.world.Nodes[action.Target]; !ok {
			return Evidence{}, fmt.Errorf("node %q does not exist", action.Target)
		}
		return LocalEvidence(action)

	case ActionAbandonAllocation:
		if _, ok := e.world.Allocations[action.Target]; !ok {
			return Evidence{}, fmt.Errorf("allocation %q does not exist", action.Target)
		}
		return LocalEvidence(action)

	case ActionReclaimAllocation:
		if _, ok := e.world.Abandoned[CopyKey(action.Node, action.Target)]; !ok {
			return Evidence{}, fmt.Errorf("node %q holds no abandoned copy of %q", action.Node, action.Target)
		}
		return LocalEvidence(action)

	case ActionRemoveAbandoned:
		return Evidence{
			Kind: EvidenceAbandonedRemoved, Target: action.Target,
			Observed: map[string]string{"node": action.Node},
		}, nil

	case ActionDetachVolume:
		if action.Volume == nil {
			return Evidence{}, fmt.Errorf("detach volume requires a volume reference")
		}
		return Evidence{
			Kind: EvidenceVolumeDetached, Target: action.Volume.Name,
			Observed: map[string]string{"allocation": action.Target},
		}, nil

	case ActionSnapshotVolume:
		if action.Volume == nil {
			return Evidence{}, fmt.Errorf("snapshot volume requires a volume reference")
		}
		return Evidence{
			Kind: EvidenceVolumeSnapshotted, Target: action.Volume.Name,
			Observed: map[string]string{
				"snapshot": action.Volume.Name + "-simulated",
				"checksum": "simulated",
			},
		}, nil

	case ActionQuiesceVolume:
		if action.Volume == nil {
			return Evidence{}, fmt.Errorf("quiesce volume requires a volume reference")
		}
		return Evidence{
			Kind: EvidenceVolumeQuiesced, Target: action.Volume.Name,
			Observed: map[string]string{"to": action.Node},
		}, nil

	case ActionTransferVolume:
		if action.Volume == nil {
			return Evidence{}, fmt.Errorf("transfer volume requires a volume reference")
		}
		volume, ok := e.world.Volumes[action.Volume.Name]
		if !ok || volume.Handoff == nil {
			return Evidence{}, fmt.Errorf("volume %q has no handoff in progress", action.Volume.Name)
		}
		return Evidence{
			Kind: EvidenceVolumeTransferred, Target: action.Volume.Name,
			Observed: map[string]string{
				"node": action.Node, "snapshot": volume.Handoff.Snapshot, "checksum": volume.Handoff.Checksum,
			},
		}, nil

	case ActionAdoptVolume:
		if action.Volume == nil {
			return Evidence{}, fmt.Errorf("adopt volume requires a volume reference")
		}
		return Evidence{
			Kind: EvidenceVolumeAdopted, Target: action.Volume.Name,
			Observed: map[string]string{"node": action.Node, "snapshot": action.Snapshot, "checksum": action.Volume.Checksum},
		}, nil

	case ActionDatabaseBackup:
		if action.Volume == nil || action.Snapshot == "" {
			return Evidence{}, fmt.Errorf("database backup requires a volume reference and label")
		}
		return Evidence{
			Kind: EvidenceDatabaseBackedUp, Target: action.Volume.Name,
			Observed: map[string]string{"label": action.Snapshot, "checksum": "simulated"},
		}, nil

	case ActionVerifyBackup:
		if action.Volume == nil || action.Snapshot == "" {
			return Evidence{}, fmt.Errorf("verify backup requires a volume reference and snapshot id")
		}
		if _, ok := e.world.Volumes[action.Volume.Name]; !ok {
			return Evidence{}, fmt.Errorf("volume %q does not exist", action.Volume.Name)
		}
		// The in-memory data plane has no bytes to restore, so it reports the
		// snapshot as verified to exercise the control path.
		return Evidence{
			Kind: EvidenceBackupVerified, Target: action.Volume.Name,
			Observed: map[string]string{"snapshot": action.Snapshot, "checksum": action.Volume.Checksum, "verified": "true"},
		}, nil

	case ActionApplyPolicy:
		if action.Policy == nil {
			return Evidence{}, fmt.Errorf("apply policy requires a compiled policy")
		}
		return Evidence{
			Kind: EvidencePolicyApplied, Target: action.Node,
			Observed: map[string]string{
				"fingerprint": action.Policy.Fingerprint(),
				"workloads":   fmt.Sprint(len(action.Policy.Workloads)),
			},
		}, nil

	case ActionPublishZone:
		if action.Zone == nil {
			return Evidence{}, fmt.Errorf("publish zone requires a zone")
		}
		return Evidence{
			Kind: EvidenceZonePublished, Target: action.Node,
			Observed: map[string]string{
				"names":       fmt.Sprint(len(action.Zone.Records)),
				"fingerprint": action.Zone.Fingerprint(),
			},
		}, nil

	case ActionCollectImages:
		// The in-memory data plane holds no content store, so it reports a
		// collection that reclaimed nothing. The protected set still travels
		// with the evidence, which is what a real node would honour.
		return Evidence{
			Kind: EvidenceImagesCollected, Target: action.Node,
			Observed: map[string]string{
				"reclaimed": "",
				"protected": strings.Join(e.world.ProtectedImages(), "\n"),
				"dry_run":   fmt.Sprintf("%t", action.DryRun),
			},
		}, nil

	case ActionPruneSnapshots:
		if action.Volume == nil {
			return Evidence{}, fmt.Errorf("prune snapshots requires a volume reference")
		}
		volume, ok := e.world.Volumes[action.Volume.Name]
		if !ok {
			return Evidence{}, fmt.Errorf("volume %q does not exist", action.Volume.Name)
		}
		removable := prunableSnapshots(volume, action.Retain)
		observed := map[string]string{
			"removed":  strings.Join(removable, "\n"),
			"retained": fmt.Sprintf("%d", len(volume.SnapshotOrder)-len(removable)),
			"dry_run":  fmt.Sprintf("%t", action.DryRun),
		}
		if action.DryRun {
			// A dry run reports the plan and changes nothing, which is what the
			// roadmap requires before a real prune.
			observed["removed"] = strings.Join(removable, "\n")
			return Evidence{Kind: EvidenceSnapshotsPruned, Target: action.Volume.Name, Observed: observed}, nil
		}
		return Evidence{Kind: EvidenceSnapshotsPruned, Target: action.Volume.Name, Observed: observed}, nil

	case ActionBackupSnapshot:
		if action.Volume == nil || action.Snapshot == "" {
			return Evidence{}, fmt.Errorf("backup snapshot requires a volume reference and snapshot id")
		}
		return Evidence{
			Kind: EvidenceVolumeBackedUp, Target: action.Volume.Name,
			Observed: map[string]string{
				"snapshot": action.Snapshot, "checksum": action.Volume.Checksum, "location": "simulated",
			},
		}, nil

	case ActionRestoreSnapshot:
		if action.Volume == nil || action.Snapshot == "" {
			return Evidence{}, fmt.Errorf("restore snapshot requires a volume reference and snapshot id")
		}
		return Evidence{
			Kind: EvidenceVolumeRestored, Target: action.Volume.Name,
			Observed: map[string]string{"snapshot": action.Snapshot, "checksum": action.Volume.Checksum},
		}, nil

	case ActionMountSecret:
		if _, ok := e.world.Allocations[action.Target]; !ok {
			return Evidence{}, fmt.Errorf("allocation %q does not exist", action.Target)
		}
		if action.Secret == nil {
			return Evidence{}, fmt.Errorf("mount secret requires a secret reference")
		}
		// Evidence reports the version and where it landed, never the material.
		return Evidence{
			Kind: EvidenceSecretMounted, Target: action.Target,
			Observed: map[string]string{
				"secret":     action.Secret.Name,
				"version":    action.Secret.Version,
				"mounted_at": secretMount(*action.Secret),
			},
		}, nil

	case ActionAttachNetwork:
		allocation, ok := e.world.Allocations[action.Target]
		if !ok {
			return Evidence{}, fmt.Errorf("allocation %q does not exist", action.Target)
		}
		// The in-memory data plane hands out distinct addresses so replicas do
		// not appear to share one, exactly as a real IPAM would.
		return Evidence{
			Kind: EvidenceNetworkAttached, Target: action.Target,
			Observed: map[string]string{
				"node":    allocation.Node,
				"address": fmt.Sprintf("10.42.%d.%d", allocation.Replica/256+1, allocation.Replica%256+2),
			},
		}, nil

	case ActionStartAllocation:
		allocation, ok := e.world.Allocations[action.Target]
		if !ok {
			return Evidence{}, fmt.Errorf("allocation %q does not exist", action.Target)
		}
		return Evidence{
			Kind: EvidenceAllocationRunning, Target: action.Target,
			Observed: map[string]string{"node": allocation.Node, "phase": string(AllocationRunning)},
		}, nil

	case ActionStopAllocation:
		if _, ok := e.world.Allocations[action.Target]; !ok {
			return Evidence{}, fmt.Errorf("allocation %q does not exist", action.Target)
		}
		return Evidence{
			Kind: EvidenceAllocationStopped, Target: action.Target,
			Observed: map[string]string{"phase": string(AllocationStopped)},
		}, nil

	case ActionRestartAllocation:
		if _, ok := e.world.Allocations[action.Target]; !ok {
			return Evidence{}, fmt.Errorf("allocation %q does not exist", action.Target)
		}
		return Evidence{Kind: EvidenceAllocationRestarted, Target: action.Target}, nil

	case ActionDeleteAllocation:
		if _, ok := e.world.Allocations[action.Target]; !ok {
			return Evidence{}, fmt.Errorf("allocation %q does not exist", action.Target)
		}
		return Evidence{
			Kind: EvidenceAllocationDeleted, Target: action.Target,
			Observed: map[string]string{"deleted": "true"},
		}, nil

	case ActionGrantTools:
		if _, ok := e.world.Allocations[action.Target]; !ok {
			return Evidence{}, fmt.Errorf("allocation %q does not exist", action.Target)
		}
		// The evidence reports how many capabilities were installed, not which.
		// The authoritative envelope is the one the kernel authorized in the
		// action; echoing names back would invite trusting the node's copy.
		return Evidence{
			Kind: EvidenceToolsGranted, Target: action.Target,
			Observed: map[string]string{
				"count": fmt.Sprint(len(action.Tools)), "envelope": ToolFingerprint(action.Tools),
			},
		}, nil

	case ActionDrainAllocation:
		if _, ok := e.world.Allocations[action.Target]; !ok {
			return Evidence{}, fmt.Errorf("allocation %q does not exist", action.Target)
		}
		// The in-memory executor has no real agent to wait for, so the drain
		// completes immediately. A real node reports draining first and drained
		// only once the instance releases its task.
		return Evidence{
			Kind: EvidenceAllocationDrained, Target: action.Target,
			Observed: map[string]string{"drained": "true"},
		}, nil

	case ActionPublishRoute:
		observed := map[string]string{
			"workload": action.Workload, "exposure": action.Exposure,
			"port": fmt.Sprint(action.Port), "node": action.Node,
		}
		ObserveRoute(observed, *action.Route)
		return Evidence{Kind: EvidenceRoutePublished, Target: action.Target, Observed: observed}, nil

	case ActionRemoveRoute:
		return Evidence{
			Kind: EvidenceRouteRemoved, Target: action.Target,
			Observed: map[string]string{"node": action.Node},
		}, nil

	default:
		return Evidence{}, fmt.Errorf("unsupported action %q", action.Kind)
	}
}

// simulateAction advances a cloned world during kernel authorization. It models
// the intended effect of an action so the whole plan can be checked before the
// first mutation. It is not an execution path and never touches a host.
func simulateAction(world *World, action Action) error {
	switch action.Kind {
	case ActionPullImage:
		node, ok := world.Nodes[action.Node]
		if !ok {
			return fmt.Errorf("node %q does not exist", action.Node)
		}
		node.Images[action.Image] = true

	case ActionCreateAllocation:
		node, ok := world.Nodes[action.Node]
		if !ok {
			return fmt.Errorf("node %q does not exist", action.Node)
		}
		world.Allocations[action.Target] = &Allocation{
			ID: action.Target, Workload: action.Workload, Replica: action.Replica,
			Node: action.Node, Image: action.Image, Resources: action.Resources,
			Port: action.Port, Phase: AllocationCreated, Budget: action.Budget,
			CreatedAt: world.Now(), UID: action.UID, Digest: action.Digest,
			GPU: action.GPU.clone(), Devices: slices.Clone(action.Devices),
		}
		if action.Launch != nil {
			world.Allocations[action.Target].Launch = action.Launch.Fingerprint()
		}
		if action.Job != nil {
			copyCreated(world, world.Allocations[action.Target], *action.Job, world.Now())
		}
		node.Used = node.Used.Add(action.Resources)
		node.BudgetUsed = node.BudgetUsed.Add(action.Budget)

	case ActionCreateVolume:
		if action.Volume == nil {
			return fmt.Errorf("create volume requires a volume reference")
		}
		if _, exists := world.Volumes[action.Volume.Name]; !exists {
			world.Volumes[action.Volume.Name] = &Volume{
				Name: action.Volume.Name, Node: action.Node,
			}
		}

	case ActionAttachVolume:
		if action.Volume == nil {
			return fmt.Errorf("attach volume requires a volume reference")
		}
		volume, ok := world.Volumes[action.Volume.Name]
		if !ok {
			return fmt.Errorf("volume %q does not exist", action.Volume.Name)
		}
		allocation, ok := world.Allocations[action.Target]
		if !ok {
			return fmt.Errorf("allocation %q does not exist", action.Target)
		}
		if action.Volume.Shared {
			allocation.mounted(volumeKey(action.Volume.Name), volumeMount(*action.Volume))
			break
		}
		if volume.Owner != action.Target {
			volume.Owner = action.Target
			volume.Generation++
		}
		volume.held(allocation.Workload)
		// Detach releases the writer lease. The allocation remains stateful
		// until deletion, even if a later goal drops its volume declaration.
		allocation.Stateful = true
		if allocation.Volumes == nil {
			allocation.Volumes = make(map[string]uint64)
		}
		allocation.Volumes[action.Volume.Name] = volume.Generation
		allocation.mounted(volumeKey(action.Volume.Name), volumeMount(*action.Volume))

	case ActionCordonNode:
		node, ok := world.Nodes[action.Target]
		if !ok {
			return fmt.Errorf("node %q does not exist", action.Target)
		}
		node.cordon(action.Reason, true)

	case ActionUncordonNode:
		node, ok := world.Nodes[action.Target]
		if !ok {
			return fmt.Errorf("node %q does not exist", action.Target)
		}
		node.uncordon(true)

	case ActionDetachVolume:
		if action.Volume == nil {
			return fmt.Errorf("detach volume requires a volume reference")
		}
		if volume, ok := world.Volumes[action.Volume.Name]; ok {
			if allocation, ok := world.Allocations[volume.Owner]; ok {
				delete(allocation.Volumes, action.Volume.Name)
				allocation.mounted(volumeKey(action.Volume.Name), "")
			}
			volume.Owner = ""
			volume.Generation++
		}

	case ActionSnapshotVolume:
		if action.Volume == nil {
			return fmt.Errorf("snapshot volume requires a volume reference")
		}
		if volume, ok := world.Volumes[action.Volume.Name]; ok {
			if volume.Snapshots == nil {
				volume.Snapshots = make(map[string]string)
			}
			volume.Snapshots["simulated"] = "simulated"
			volume.LastSnapshot = "simulated"
		}

	case ActionQuiesceVolume:
		if action.Volume == nil {
			return fmt.Errorf("quiesce volume requires a volume reference")
		}
		if volume, ok := world.Volumes[action.Volume.Name]; ok {
			volume.Handoff = &VolumeHandoff{
				From: volume.Node, To: action.Node, Phase: HandoffQuiesced,
			}
		}

	case ActionTransferVolume:
		if action.Volume == nil {
			return fmt.Errorf("transfer volume requires a volume reference")
		}
		if volume, ok := world.Volumes[action.Volume.Name]; ok && volume.Handoff != nil {
			volume.Handoff.Phase = HandoffTransferred
		}

	case ActionAdoptVolume:
		if action.Volume == nil {
			return fmt.Errorf("adopt volume requires a volume reference")
		}
		if volume, ok := world.Volumes[action.Volume.Name]; ok && volume.Handoff != nil {
			volume.Node = volume.Handoff.To
			volume.Generation++
			volume.Handoff = nil
		}

	case ActionDatabaseBackup:
		if action.Volume == nil || action.Snapshot == "" {
			return fmt.Errorf("database backup requires a volume reference and label")
		}
		if volume, ok := world.Volumes[action.Volume.Name]; ok {
			if volume.Snapshots == nil {
				volume.Snapshots = make(map[string]string)
			}
			if _, exists := volume.Snapshots[action.Snapshot]; !exists {
				volume.SnapshotOrder = append(volume.SnapshotOrder, action.Snapshot)
			}
			volume.Snapshots[action.Snapshot] = "simulated"
			volume.LastSnapshot = action.Snapshot
		}

	case ActionVerifyBackup:
		if action.Volume == nil || action.Snapshot == "" {
			return fmt.Errorf("verify backup requires a volume reference and snapshot id")
		}
		// Verification never mutates the volume, so simulation does nothing.

	case ActionApplyPolicy:
		// Installing rules changes what the host enforces, not what the world
		// holds, so there is nothing to simulate.

	case ActionPublishZone:
		// Publishing names changes what a resolver answers, not what the world
		// holds, so there is nothing to simulate.

	case ActionCollectImages:
		// Collecting reclaims storage the world does not reference. It changes
		// no allocation, route, or volume state, so there is nothing to
		// simulate: the node reports what it found through evidence.

	case ActionPruneSnapshots:
		if action.Volume == nil {
			return fmt.Errorf("prune snapshots requires a volume reference")
		}
		if volume, ok := world.Volumes[action.Volume.Name]; ok && !action.DryRun {
			for _, id := range prunableSnapshots(volume, action.Retain) {
				delete(volume.Snapshots, id)
				delete(volume.Backups, id)
				volume.SnapshotOrder = removeString(volume.SnapshotOrder, id)
			}
		}

	case ActionBackupSnapshot:
		if action.Volume == nil || action.Snapshot == "" {
			return fmt.Errorf("backup snapshot requires a volume reference and snapshot id")
		}
		if volume, ok := world.Volumes[action.Volume.Name]; ok {
			if volume.Backups == nil {
				volume.Backups = make(map[string]string)
			}
			volume.Backups[action.Snapshot] = "simulated"
		}

	case ActionRestoreSnapshot:
		if action.Volume == nil || action.Snapshot == "" {
			return fmt.Errorf("restore snapshot requires a volume reference and snapshot id")
		}
		if volume, ok := world.Volumes[action.Volume.Name]; ok {
			volume.RestoredFrom = action.Snapshot
		}

	case ActionMountSecret:
		allocation, ok := world.Allocations[action.Target]
		if !ok {
			return fmt.Errorf("allocation %q does not exist", action.Target)
		}
		if action.Secret == nil {
			return fmt.Errorf("mount secret requires a secret reference")
		}
		if allocation.Secrets == nil {
			allocation.Secrets = make(map[string]string)
		}
		allocation.Secrets[action.Secret.Name] = action.Secret.Version
		allocation.mounted(secretKey(action.Secret.Name), secretMount(*action.Secret))

	case ActionAttachNetwork:
		allocation, ok := world.Allocations[action.Target]
		if !ok {
			return fmt.Errorf("allocation %q does not exist", action.Target)
		}
		// Simulation only needs to know an address exists, not which one. The
		// real address comes from CNI and arrives as evidence.
		allocation.Address = "simulated"

	case ActionStartAllocation:
		allocation, ok := world.Allocations[action.Target]
		if !ok {
			return fmt.Errorf("allocation %q does not exist", action.Target)
		}
		// Simulation assumes the optimistic outcome so that dependent actions
		// in the same proposal can be checked. Real readiness still requires
		// probe evidence before the goal is considered achieved.
		allocation.Phase = AllocationRunning
		allocation.Ready = allocation.Slot.IsZero()

	case ActionStopAllocation:
		allocation, ok := world.Allocations[action.Target]
		if !ok {
			return fmt.Errorf("allocation %q does not exist", action.Target)
		}
		allocation.Phase = AllocationStopped
		allocation.Ready = false

	case ActionRestartAllocation:
		allocation, ok := world.Allocations[action.Target]
		if !ok {
			return fmt.Errorf("allocation %q does not exist", action.Target)
		}
		allocation.Ready = false

	case ActionDeleteAllocation:
		allocation, ok := world.Allocations[action.Target]
		if !ok {
			return fmt.Errorf("allocation %q does not exist", action.Target)
		}
		if node, ok := world.Nodes[allocation.Node]; ok {
			node.Used = node.Used.Subtract(allocation.Resources)
			node.BudgetUsed = node.BudgetUsed.Subtract(allocation.Budget)
		}
		delete(world.Allocations, action.Target)

	case ActionGrantTools:
		allocation, ok := world.Allocations[action.Target]
		if !ok {
			return fmt.Errorf("allocation %q does not exist", action.Target)
		}
		allocation.Tools = append([]ToolGrant(nil), action.Tools...)
		allocation.Envelope = ToolFingerprint(action.Tools)

	case ActionDrainAllocation:
		allocation, ok := world.Allocations[action.Target]
		if !ok {
			return fmt.Errorf("allocation %q does not exist", action.Target)
		}
		// A request to drain does not prove a task was released.
		allocation.Draining = true

	case ActionPublishRoute:
		publishRoute(world, Route{
			Host: action.Target, Workload: action.Workload,
			Port: action.Port, Exposure: action.Exposure, Node: action.Node,
			Fingerprint: action.Route.Fingerprint(), Rules: RulesFingerprint(action.Route.Block),
			Login: LoginFingerprint(action.Route.Login), Aliases: slices.Clone(action.Route.Aliases),
		})

	case ActionRemoveRoute:
		removeRoute(world, action.Target, action.Node)

	case ActionBeginInit, ActionStartInit:
		// How a step ends is not assumed. Whatever comes after it needs a plan of its
		// own, made from what was measured.
		if action.Kind == ActionStartInit {
			return nil
		}
		evidence, err := LocalEvidence(action)
		if err != nil {
			return err
		}
		evidence.ObservedAt = world.Now()
		return projectInit(world, evidence)

	case ActionAbandonAllocation:
		return abandonAllocation(world, action.Node, action.Target, world.Now())

	case ActionReclaimAllocation:
		return reclaimAllocation(world, action.Node, action.Target)

	case ActionRemoveAbandoned:
		removeAbandoned(world, action.Node, action.Target)

	default:
		return fmt.Errorf("unsupported action %q", action.Kind)
	}
	return nil
}
