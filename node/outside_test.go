package node

import (
	"context"
	"net/netip"
	"os"
	"path/filepath"
	"testing"

	"github.com/arcbjorn/a4s/control"
)

// Names are a way out as well: whoever may reach nothing in the world learns nothing about it.
func TestALockedInWorkloadLearnsNoNamesOfTheWorld(t *testing.T) {
	state := filepath.Join(t.TempDir(), "policy.json")
	f := newFilterFixture(t, FirewallConfig{StatePath: state})
	ask := func(address string) bool { return f.AsksOutside(netip.MustParseAddr(address)) }
	if !ask("10.42.0.5") {
		t.Error("without any policy everybody may ask")
	}
	f.allocations = []FilteredAllocation{
		{ID: "agent-0", Workload: "agent", Address: "10.42.0.5", Namespace: "/ns/agent-0"},
		{ID: "bot-0", Workload: "bot", Address: "10.42.0.6", Namespace: "/ns/bot-0"},
		{ID: "old-0", Workload: "old", Address: "10.42.0.7", Namespace: "/ns/old-0"},
	}
	policy := func(agent ...control.Opening) *control.CompiledPolicy {
		return &control.CompiledPolicy{Format: control.PolicyFormat, Node: "alpha", Workloads: []control.WorkloadRules{
			{Workload: "agent", Egress: append(agent, control.Opening{Workload: "model", Port: 8080})},
			{Workload: "bot", Egress: []control.Opening{{CIDR: "0.0.0.0/0", Port: 443}}},
		}}
	}
	if _, err := f.Execute(context.Background(), applyAction(policy())); err != nil {
		t.Fatal(err)
	}
	expect := func(when string, wants map[string]bool) {
		t.Helper()
		for address, want := range wants {
			if ask(address) != want {
				t.Errorf("%s: %s may ask is %t", when, address, !want)
			}
		}
	}
	locked := map[string]bool{
		"10.42.0.5": false, "::ffff:10.42.0.5": false, "10.42.0.6": true, "::ffff:10.42.0.6": true,
		"10.42.0.7": true,  // it has no policy
		"10.42.0.9": false, // nobody knows it
	}
	expect("locked in", locked)

	// It gets a copy more, which has to be known before its process starts.
	f.allocations = append(f.allocations, FilteredAllocation{ID: "agent-1", Workload: "agent", Address: "10.42.0.9", Namespace: "/ns/agent-1"},
		FilteredAllocation{ID: "bot-1", Workload: "bot", Address: "10.42.0.10", Namespace: "/ns/bot-1"})
	if err := f.Protect(context.Background(), DesiredAllocation{ID: "bot-1", Workload: "bot"}); err != nil {
		t.Fatal(err)
	}
	expect("with more copies", map[string]bool{"10.42.0.9": false, "10.42.0.10": true})

	// The node agent is started again, and nothing has been looked at yet.
	again := newFilterFixture(t, FirewallConfig{StatePath: state})
	again.allocations = f.allocations
	if err := again.Restore("alpha"); err != nil {
		t.Fatal(err)
	}
	f = again
	expect("after a restart", locked)

	if _, err := f.Execute(context.Background(), applyAction(policy(control.Opening{CIDR: "0.0.0.0/0", Port: 443}))); err != nil {
		t.Fatal(err)
	}
	expect("let out", map[string]bool{"10.42.0.5": true, "10.42.0.9": true})

	// Nobody can tell any more who may.
	if err := os.WriteFile(state, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	damaged := newFilterFixture(t, FirewallConfig{StatePath: state})
	damaged.allocations = f.allocations
	if err := damaged.Restore("alpha"); err == nil {
		t.Fatal("a damaged policy was taken")
	}
	f = damaged
	expect("with a damaged policy", map[string]bool{"10.42.0.5": false, "10.42.0.6": false})
}
