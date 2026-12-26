package node

import (
	"crypto/sha256"
	"encoding/hex"
	"testing"

	"github.com/arcbjorn/a4s/control"
)

// These were computed by the build from before actions named copies and containers. The
// ledger of a node compares the digest of an action that is sent again with the one it
// stored. If they differed for the same work, a retry across an upgrade would be refused.
const (
	workBefore = "f6bb27d2857b2a4842ce7fa9624e09fd24d809739e745f305a97fe213ed2dcd4"
	bareBefore = "a5e6c73567b1fe4b36a74661bcc218a47144a041eb02e89575ec5bc20f428ab9"
)

var kindsBefore = []control.ActionKind{
	"pull_image", "create_allocation", "attach_network", "mount_secret", "create_volume", "attach_volume", "detach_volume",
	"snapshot_volume", "restore_snapshot", "backup_snapshot", "quiesce_volume", "transfer_volume", "adopt_volume",
	"prune_snapshots", "collect_images", "verify_backup", "database_backup", "start_allocation", "stop_allocation",
	"delete_allocation", "publish_route", "remove_route", "apply_policy", "publish_zone", "grant_tools", "drain_allocation",
	"cordon_node", "uncordon_node", "abandon_allocation", "reclaim_allocation", "remove_abandoned", "probe_readiness", "lookup_image",
}

func TestWorkFromBeforeKeepsItsDigest(t *testing.T) {
	sum := sha256.New()
	for _, kind := range kindsBefore {
		digest, err := WorkDigest(ActionEnvelope{
			NodeID: "base", GoalID: "web-public", ProposalID: "placement-agent-r1", IdempotencyKey: "placement-agent-r1/do-web-0",
			Action: control.Action{
				ID: "do-web-0", Kind: kind, Target: "web-0", Workload: "web", Node: "base",
				Image:   "registry.example/web@sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc",
				Replica: 1, Resources: control.Resources{CPUMillis: 100, MemoryMB: 128}, Port: 8080, Exposure: "public",
				Launch:   &control.LaunchSpec{Command: []string{"/bin/web"}, Env: []control.EnvVar{{Name: "MODE", Value: "a"}}, User: "101:101"},
				Volume:   &control.VolumeRef{Name: "web-data", MountPath: "/data", ReadOnly: true, Checksum: "abc"},
				Snapshot: "s1", Engine: "postgres", Retain: 2, DryRun: true, Protected: []string{"i"},
				Secret: &control.SecretRef{Name: "token", Version: "v1", MountPath: "/run/token"},
				Tools:  []control.ToolGrant{{Name: "search", Scope: "web"}}, Budget: control.Budget{Tokens: 5}, Reason: "because",
				Probe: &control.ProbeTarget{Allocation: "web-0", Kind: "http", Port: 8080, Path: "/", Node: "base"}, DependsOn: []string{"a"},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		sum.Write([]byte(digest))
	}
	if got := hex.EncodeToString(sum.Sum(nil)); got != workBefore {
		t.Errorf("the actions of an earlier build have the digest %s now, not %s", got, workBefore)
	}
	bare, err := WorkDigest(ActionEnvelope{NodeID: "base", GoalID: "web-public", ProposalID: "p", IdempotencyKey: "p/a",
		Action: control.Action{ID: "a", Kind: "start_allocation", Target: "web-0"}})
	if err != nil {
		t.Fatal(err)
	}
	if bare != bareBefore {
		t.Errorf("an action with nothing but a target has the digest %s now, not %s", bare, bareBefore)
	}
}
