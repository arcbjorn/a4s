package control

import (
	"crypto/sha256"
	"encoding/base32"
	"errors"
	"fmt"
	"slices"
	"strings"
)

// Which copy is meant.
//
// The id of an allocation is the name of a slot. Its backoff, its place in the spread and
// what a lost node still runs are all kept under it, so the copy that replaces another one
// has the same. That is on purpose, and it leaves nothing to say "this one" with: a stop
// that arrives late would end the successor. Every copy therefore has a uid as well.

// uidLength is how many characters of the hash are kept, which is 130 bits.
const uidLength = 26

// AllocationUID names the copy that is made for a slot from a plan at one revision.
//
// It is computed and not drawn, so that asking for the same copy again, because the answer
// was lost, is asking for the same uid. The epoch is part of it because a restored history
// counts its revisions from where the backup ended, and would use the same ones again.
func AllocationUID(epoch, goalID, allocationID string, revision uint64) string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("%q %q %q %d", epoch, goalID, allocationID, revision)))
	text := base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(sum[:])
	return "al-" + strings.ToLower(text[:uidLength])
}

// Identify returns an authorized plan with the uid of the copy in every action that is
// about one. The engine calls it once the kernel has authorized the plan and before the
// first action is sent.
//
// An agent does not name copies: it proposes something for a slot, against a world that it
// was shown. What is in that slot in this world is a fact and no proposal, so it is filled
// in here.
func (k Kernel) Identify(goal Goal, world World, proposal Proposal) Proposal {
	proposal.Actions = slices.Clone(proposal.Actions)
	made := make(map[string]string)
	for i, action := range proposal.Actions {
		switch {
		case action.Kind == ActionCreateAllocation:
			action.UID = AllocationUID(world.Epoch, goal.ID, action.Target, proposal.BasedOnRevision)
			made[action.Target] = action.UID
		case action.Kind == ActionReclaimAllocation || action.Kind == ActionRemoveAbandoned:
			if left := world.Abandoned[CopyKey(action.Node, action.Target)]; left != nil {
				action.UID = left.UID
			}
		case allocationScoped[action.Kind]:
			if uid, planned := made[action.Target]; planned {
				action.UID = uid
			} else if allocation := world.Allocations[action.Target]; allocation != nil {
				action.UID = allocation.UID
			}
		}
		proposal.Actions[i] = action
	}
	return proposal
}

// dropReplaced notices that a node answers about another copy than the one history has in a
// slot, and takes that one out of the world. It reports whether it did.
//
// This is what a server finds that was started again from an older backup: since then the
// copy was replaced, and nothing says so but the node. The node has one copy in a slot, and
// signs for which one that is, so the other one is certainly gone. If it stayed in the
// world, everything about it would be refused, its removal too, and the goal would be stuck
// for good. Placement then asks for a copy of its own, and the node takes over the one that
// runs if it is the same thing.
func (e *Engine) dropReplaced(goal Goal, world World, check Check, evidence Evidence) (bool, error) {
	allocation := world.Allocations[check.Target]
	uid := evidence.Observed["uid"]
	if allocation == nil || check.Kind == CheckRouteReachable || evidence.Target != check.Target ||
		uid == "" || allocation.UID == "" || uid == allocation.UID || evidence.Observed["node"] != allocation.Node {
		return false, nil
	}
	found := Evidence{
		Kind: EvidenceAllocationSuperseded, Target: allocation.ID, Source: evidence.Source, ObservedAt: evidence.ObservedAt,
		Observed: map[string]string{"node": allocation.Node, "gone": allocation.UID, "uid": uid},
	}
	projectErr, recordErr := e.accept(Event{
		Type: EventObservationRecorded, Actor: "prober", GoalID: goal.ID, Target: allocation.ID, Kind: found.Kind,
		Message: fmt.Sprintf("node %q has copy %s there, so %s is gone", allocation.Node, uid, allocation.UID), Evidence: &found,
	})
	return true, errors.Join(projectErr, recordErr)
}

// checkCopy refuses an action that names another copy than the one there is.
func checkCopy(action Action, allocation *Allocation) error {
	if action.UID != "" && allocation.UID != "" && action.UID != allocation.UID {
		return fmt.Errorf("action %q is about copy %s of %q, which copy %s has replaced",
			action.ID, action.UID, action.Target, allocation.UID)
	}
	return nil
}
