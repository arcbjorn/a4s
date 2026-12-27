package control

import (
	"fmt"
	"slices"
)

// Evidence admission.
//
// Evidence is the only input that advances the world, so its source decides
// what it may say. A node answering an action reports what that action did to
// the target it named; a prober reports the measurement it was asked for.
// Neither may report anything else. An executor able to answer a pull with an
// approval, or a prober able to answer a readiness check with a cordon, would
// turn one compromised node into cluster authority, because the signature on
// its report proves only who said it, not that it was theirs to say.
//
// Operator decisions and diagnoses therefore never appear in these tables.
// They reach the log only through the server's signature-verified paths.

// evidenceRule is what one action kind may report and about which target.
type evidenceRule struct {
	kinds  []string
	target func(Action) string
}

func actionTarget(action Action) string { return action.Target }
func nodeTarget(action Action) string   { return action.Node }
func imageTarget(action Action) string  { return action.Image }

func volumeTarget(action Action) string {
	if action.Volume == nil {
		return ""
	}
	return action.Volume.Name
}

func allocationRule(kinds ...string) evidenceRule {
	return evidenceRule{kinds: kinds, target: actionTarget}
}

func volumeRule(kind string) evidenceRule {
	return evidenceRule{kinds: []string{kind}, target: volumeTarget}
}

func nodeRule(kind string) evidenceRule {
	return evidenceRule{kinds: []string{kind}, target: nodeTarget}
}

// actionEvidence is default-deny: an action kind without an entry admits no
// evidence at all. A new action added without a rule therefore fails loudly
// the first time it runs, rather than trusting whatever its executor returns.
var actionEvidence = map[ActionKind]evidenceRule{
	ActionPullImage:        {kinds: []string{EvidenceImagePresent}, target: imageTarget},
	ActionCreateAllocation: allocationRule(EvidenceAllocationCreated),
	ActionAttachNetwork:    allocationRule(EvidenceNetworkAttached),
	ActionMountSecret:      allocationRule(EvidenceSecretMounted),
	ActionStartAllocation:  allocationRule(EvidenceAllocationRunning),
	ActionStopAllocation:   allocationRule(EvidenceAllocationStopped),
	ActionDeleteAllocation: allocationRule(EvidenceAllocationDeleted),

	ActionRestartAllocation: allocationRule(EvidenceAllocationRestarted),

	ActionGrantTools: allocationRule(EvidenceToolsGranted),
	// A drain either completes or reports the instance still finishing its
	// task; both are honest answers to the same request.
	ActionDrainAllocation: allocationRule(EvidenceAllocationDrained, EvidenceAgentDraining),
	ActionPublishRoute:    allocationRule(EvidenceRoutePublished),
	ActionRemoveRoute:     allocationRule(EvidenceRouteRemoved),
	ActionCordonNode:      allocationRule(EvidenceNodeCordoned),
	ActionUncordonNode:    allocationRule(EvidenceNodeUncordoned),

	ActionAbandonAllocation: allocationRule(EvidenceAllocationAbandoned),
	ActionReclaimAllocation: allocationRule(EvidenceAllocationReclaimed),
	ActionRemoveAbandoned:   allocationRule(EvidenceAbandonedRemoved),

	ActionBeginInit: allocationRule(EvidenceInitIntended),
	ActionStartInit: allocationRule(EvidenceInitStarted),

	ActionCreateVolume:    volumeRule(EvidenceVolumeCreated),
	ActionAttachVolume:    volumeRule(EvidenceVolumeAttached),
	ActionDetachVolume:    volumeRule(EvidenceVolumeDetached),
	ActionSnapshotVolume:  volumeRule(EvidenceVolumeSnapshotted),
	ActionRestoreSnapshot: volumeRule(EvidenceVolumeRestored),
	ActionBackupSnapshot:  volumeRule(EvidenceVolumeBackedUp),
	ActionQuiesceVolume:   volumeRule(EvidenceVolumeQuiesced),
	ActionTransferVolume:  volumeRule(EvidenceVolumeTransferred),
	ActionAdoptVolume:     volumeRule(EvidenceVolumeAdopted),
	ActionPruneSnapshots:  volumeRule(EvidenceSnapshotsPruned),
	ActionVerifyBackup:    volumeRule(EvidenceBackupVerified),
	ActionDatabaseBackup:  volumeRule(EvidenceDatabaseBackedUp),

	ActionApplyPolicy:   nodeRule(EvidencePolicyApplied),
	ActionPublishZone:   nodeRule(EvidenceZonePublished),
	ActionCollectImages: nodeRule(EvidenceImagesCollected),
}

// AdmitActionEvidence reports whether evidence is an acceptable answer to an
// executed action: a kind that action produces, about the target it named.
func AdmitActionEvidence(action Action, evidence Evidence) error {
	rule, ok := actionEvidence[action.Kind]
	if !ok {
		return fmt.Errorf("action kind %q admits no evidence", action.Kind)
	}
	if !slices.Contains(rule.kinds, evidence.Kind) {
		return fmt.Errorf("%s may not be answered with %q evidence", action.Kind, evidence.Kind)
	}
	if want := rule.target(action); evidence.Target != want {
		return fmt.Errorf("%q evidence names %q, but the %s action targeted %q",
			evidence.Kind, evidence.Target, action.Kind, want)
	}
	// The id of a copy passes to the one that replaces it. An answer about another copy
	// than the one that was meant is about something that is gone.
	if uid := evidence.Observed["uid"]; uid != "" && action.UID != "" && uid != action.UID {
		return fmt.Errorf("%s evidence is about copy %s of %q, not %s", action.Kind, uid, action.Target, action.UID)
	}
	switch action.Kind {
	case ActionBeginInit, ActionStartInit:
		if action.Init == nil || evidence.Observed["step"] != action.Init.Step ||
			evidence.Observed["attempt"] != fmt.Sprint(action.Init.Attempt) {
			return fmt.Errorf("%s evidence is about another attempt than the one that was asked for", action.Kind)
		}
	case ActionCreateAllocation:
		if evidence.Observed["digest"] != action.Digest {
			return fmt.Errorf("%s evidence reports a copy of something else than was asked for; "+
				"node %q may run another version of a4s", action.Kind, action.Node)
		}
		// A node that kept nothing about the run would treat the copy as a
		// service, and start a finished job again.
		want := map[string]string{}
		observeJobTerms(want, action.Job)
		for _, key := range []string{"slot", "completions", "retries", "deadline"} {
			if evidence.Observed[key] != want[key] {
				return fmt.Errorf("%s evidence reports %s %q, not %q", action.Kind, key, evidence.Observed[key], want[key])
			}
		}
		// One that knows nothing about GPUs would start the copy without.
		if got := splitLines(evidence.Observed["devices"]); !slices.Equal(got, action.Devices) {
			return fmt.Errorf("%s evidence reports GPUs %q, not %q; node %q may run another version of a4s",
				action.Kind, got, action.Devices, action.Node)
		}
	case ActionAttachVolume:
		if shared := action.Volume != nil && action.Volume.Shared; (evidence.Observed["shared"] == "true") != shared {
			return fmt.Errorf("%s evidence does not say whether the volume is only read, as was asked", action.Kind)
		}
	case ActionApplyPolicy:
		// A node of another version may accept a policy without understanding it.
		// One that says it enforces nothing has answered, and is not enforcing.
		if evidence.Observed["enforced"] == "false" || isDryRun(evidence) || action.Policy == nil {
			return nil
		}
		if got, want := evidence.Observed["fingerprint"], action.Policy.Fingerprint(); got != want {
			return fmt.Errorf("node %q enforces another policy than the one it was sent; "+
				"it may run another version of a4s", action.Node)
		}
	case ActionPublishZone:
		if evidence.Observed["served"] == "false" || action.Zone == nil {
			return nil
		}
		if got, want := evidence.Observed["fingerprint"], action.Zone.Fingerprint(); got != want {
			return fmt.Errorf("node %q serves other names than the ones it was sent; "+
				"it may run another version of a4s", action.Node)
		}
	case ActionAbandonAllocation, ActionReclaimAllocation, ActionRemoveAbandoned:
		// The replacement shares the allocation id, so which node is meant is
		// what tells the two copies apart.
		if evidence.Observed["node"] != action.Node {
			return fmt.Errorf("%s evidence is about node %q, not %q",
				action.Kind, evidence.Observed["node"], action.Node)
		}
	case ActionRestoreSnapshot, ActionBackupSnapshot, ActionVerifyBackup, ActionTransferVolume, ActionAdoptVolume:
		if action.Volume == nil || action.Snapshot == "" || evidence.Observed["snapshot"] != action.Snapshot {
			return fmt.Errorf("%s evidence must identify the requested snapshot", action.Kind)
		}
		// A failed verification can report an unreadable copy without a checksum.
		if action.Kind == ActionVerifyBackup && evidence.Observed["verified"] == "false" {
			return nil
		}
		if action.Volume.Checksum == "" || evidence.Observed["checksum"] != action.Volume.Checksum {
			return fmt.Errorf("%s evidence must match the authorized checksum", action.Kind)
		}
	}
	return nil
}

// probeEvidence is what a prober may report for each check kind. Probes
// measure; none of these kinds carries authority.
var probeEvidence = map[string][]string{
	CheckAllocationReady:   {EvidenceAllocationReady},
	CheckAgentReady:        {EvidenceAgentReady},
	CheckJobStarted:        {EvidenceJobObserved},
	CheckRouteReachable:    {EvidenceRouteReachable},
	CheckAllocationDrained: {EvidenceAllocationDrained, EvidenceAgentDraining},
	CheckInitStep:          {EvidenceInitObserved},
}

// admitProbe is AdmitProbeEvidence for a measurement taken on a node.
func admitProbe(world World, check Check, evidence Evidence) error {
	if err := AdmitProbeEvidence(check, evidence); err != nil {
		return err
	}
	// Two nodes can hold a copy under one id while a lost node's replica is
	// being replaced. Only the one the world counts may vouch for it.
	node := evidence.Observed["node"]
	if route := world.Routes[evidence.Target]; check.Kind == CheckRouteReachable {
		if route == nil || node != "" && node != route.Node {
			return fmt.Errorf("route %q was measured on node %q, which does not serve it", evidence.Target, node)
		}
		return nil
	}
	allocation := world.Allocations[evidence.Target]
	if allocation != nil && node != "" && node != allocation.Node {
		return fmt.Errorf("measured on node %q, but it runs on node %q", node, allocation.Node)
	}
	if uid := evidence.Observed["uid"]; allocation != nil && uid != "" && allocation.UID != "" && uid != allocation.UID {
		return fmt.Errorf("measured on copy %s, but the one that counts is %s", uid, allocation.UID)
	}
	return nil
}

// AdmitProbeEvidence reports whether evidence is an acceptable answer to a
// check: the measurement that check asked for, about the target it named.
func AdmitProbeEvidence(check Check, evidence Evidence) error {
	kinds, ok := probeEvidence[check.Kind]
	if !ok {
		return fmt.Errorf("check kind %q admits no probe evidence", check.Kind)
	}
	if !slices.Contains(kinds, evidence.Kind) {
		return fmt.Errorf("a %s check may not be answered with %q evidence", check.Kind, evidence.Kind)
	}
	if evidence.Target != check.Target {
		return fmt.Errorf("%q evidence names %q, but the check targeted %q",
			evidence.Kind, evidence.Target, check.Target)
	}
	return nil
}
