package node

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/arcbjorn/a4s/control"
)

// filterFixture is a firewall whose rules go into a map instead of a kernel.
type filterFixture struct {
	*Firewall
	allocations []FilteredAllocation
	scripts     map[string]string
	writes      int
	fail        map[string]error
}

func newFilterFixture(t *testing.T, config FirewallConfig) *filterFixture {
	t.Helper()
	f := &filterFixture{scripts: map[string]string{}, fail: map[string]error{}}
	// It stands in for nft: the script arrives on stdin, inside the namespace.
	out := filepath.Join(t.TempDir(), "script")
	config.Command = filepath.Join(t.TempDir(), "nft")
	if err := os.WriteFile(config.Command, []byte("#!/bin/sh\ncat > "+out+"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	config.Allocations = func() []FilteredAllocation { return f.allocations }
	f.Firewall = NewFirewall(config)
	f.source = func(string) (string, error) { return "10.42.0.1", nil }
	f.enter = func(namespace string, run func() error) error {
		if err := f.fail[namespace]; err != nil {
			return err
		}
		if err := run(); err != nil {
			return err
		}
		script, err := os.ReadFile(out)
		f.scripts[namespace], f.writes = string(script), f.writes+1
		return err
	}
	return f
}

func webAndAPI() []FilteredAllocation {
	return []FilteredAllocation{
		{ID: "api-0", Workload: "api", Address: "10.42.0.5", Namespace: "/ns/api-0"},
		{ID: "web-0", Workload: "web", Address: "10.42.0.9", Namespace: "/ns/web-0"},
	}
}

func apiPolicy() *control.CompiledPolicy {
	return &control.CompiledPolicy{Format: control.PolicyFormat, Node: "alpha",
		Workloads: []control.WorkloadRules{{Workload: "api",
			Ingress: []control.Opening{{Workload: "web", Port: 8000}}}}}
}

func applyAction(policy *control.CompiledPolicy) control.Action {
	return control.Action{Kind: control.ActionApplyPolicy, Target: "alpha", Node: "alpha", Policy: policy}
}

const webMayCall = "ip saddr { 10.42.0.9 } tcp dport 8000 accept"

func TestPolicyIsInstalledWhereTheWorkloadRuns(t *testing.T) {
	f := newFilterFixture(t, FirewallConfig{})
	f.allocations = webAndAPI()
	evidence, err := f.Execute(context.Background(), applyAction(apiPolicy()))
	if err != nil {
		t.Fatal(err)
	}
	if evidence.Observed["fingerprint"] != apiPolicy().Fingerprint() || evidence.Observed["filtered"] != "1" {
		t.Fatalf("reported %v", evidence.Observed)
	}
	if script := f.scripts["/ns/api-0"]; !strings.Contains(script, webMayCall) || strings.Count(script, "policy drop") != 2 {
		t.Fatalf("api got:\n%s", script)
	}
	if script := f.scripts["/ns/web-0"]; script != unfilteredScript {
		t.Fatalf("a workload without a policy got:\n%s", script)
	}
	writes := f.writes
	if _, err := f.Execute(context.Background(), applyAction(apiPolicy())); err != nil || f.writes != writes {
		t.Fatalf("the same policy was installed again: %v", err)
	}
	// Dropping the policy opens the workload again.
	empty := &control.CompiledPolicy{Format: control.PolicyFormat, Node: "alpha"}
	if _, err := f.Execute(context.Background(), applyAction(empty)); err != nil || f.scripts["/ns/api-0"] != unfilteredScript {
		t.Fatalf("after the policy was dropped: %v\n%s", err, f.scripts["/ns/api-0"])
	}
}

// The internet on every port does not include this host, but for its websites. Whoever names a
// port or this address means it.
func TestTheInternetIsNotThisHost(t *testing.T) {
	own := []netip.Addr{netip.MustParseAddr("198.51.100.7"), netip.MustParseAddr("203.0.113.7")}
	for _, each := range []struct {
		opening control.Opening
		want    []string
	}{
		{control.Opening{CIDR: "0.0.0.0/0", Except: []string{"10.0.0.0/8"}}, []string{"ip daddr { 198.51.100.7, 203.0.113.7 } tcp dport { 80, 443 } accept",
			"ip daddr 0.0.0.0/0 ip daddr != { 10.0.0.0/8, 198.51.100.7, 203.0.113.7 } accept"}},
		{control.Opening{CIDR: "10.42.0.0/24"}, []string{"ip daddr 10.42.0.0/24 ip daddr != { 10.42.0.1 } accept"}},
		{control.Opening{CIDR: "10.42.0.1/32", Port: 6443}, []string{"ip daddr 10.42.0.1/32 tcp dport 6443 accept"}},
		{control.Opening{CIDR: "203.0.113.0/24"}, []string{"ip daddr 203.0.113.0/24 ip daddr != { 203.0.113.7 } accept"}},
		{control.Opening{CIDR: "192.0.2.0/24"}, []string{"ip daddr 192.0.2.0/24 accept"}},
		{control.Opening{CIDR: "203.0.113.7/32"}, []string{"ip daddr 203.0.113.7/32 accept"}},
		{control.Opening{CIDR: "0.0.0.0/0", Port: 443}, []string{"ip daddr 0.0.0.0/0 tcp dport 443 accept"}},
	} {
		script, err := RenderRules(control.WorkloadRules{Workload: "api", Egress: []control.Opening{each.opening}}, RulePeers{Host: "10.42.0.1", Own: own})
		if err != nil {
			t.Fatal(err)
		}
		for _, line := range each.want {
			if !strings.Contains(script, "\t\t"+line+"\n") {
				t.Errorf("%+v: missing %q in\n%s", each.opening, line, script)
			}
		}
	}
	for _, address := range publicAddresses() {
		if address.IsPrivate() || address.IsLoopback() || !address.Is4() {
			t.Errorf("%s is no public address", address)
		}
	}
}

// Everything that may be missing here would open or cut off a workload quietly.
func TestRenderedRules(t *testing.T) {
	rules := control.WorkloadRules{Workload: "api",
		Ingress: []control.Opening{{Workload: "web", Port: 8000}, {Workload: "ghost", Port: 8000}, {CIDR: "192.0.2.0/24", Port: 9000}},
		Egress: []control.Opening{{Workload: "db"}, {CIDR: "10.0.0.0/8", Port: 5432},
			{CIDR: "0.0.0.0/0", Except: []string{"10.0.0.0/8", "169.254.0.0/16"}, Port: 443}}}
	script, err := RenderRules(rules, RulePeers{Host: "10.42.0.1", Resolvers: []string{"10.42.0.1", "fd00::1", "9.9.9.9"},
		Addresses: map[string][]string{"web": {"10.42.0.9", "10.42.0.7", "10.42.0.9"}, "db": {"10.42.0.4"}}})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"type filter hook input priority 0; policy drop;", "type filter hook output priority 0; policy drop;",
		`iifname "lo" accept`, `oifname "lo" accept`,
		"ip saddr 10.42.0.1 accept\n",
		"ip saddr { 10.42.0.7, 10.42.0.9 } tcp dport 8000 accept",
		"ip saddr 192.0.2.0/24 tcp dport 9000 accept",
		"ip daddr { 10.42.0.1, 9.9.9.9 } udp dport 53 accept",
		"ip daddr { 10.42.0.4 } accept",
		"ip daddr 10.0.0.0/8 tcp dport 5432 accept",
		"ip daddr 0.0.0.0/0 ip daddr != { 10.0.0.0/8, 169.254.0.0/16 } tcp dport 443 accept",
	} {
		if !strings.Contains(script, want) {
			t.Errorf("missing %q", want)
		}
	}
	// ghost has no copy here. An empty peer must not turn into everybody.
	if got := strings.Count(script, "dport 8000"); got != 1 {
		t.Errorf("%d rules open port 8000", got)
	}
	if t.Failed() {
		t.Log(script)
	}
	if _, err := RenderRules(rules, RulePeers{Host: "nowhere"}); err == nil {
		t.Error("rules without the address of the node would fail every probe")
	}
}

// A replica that is started gets its rules, and its callee learns the address,
// before the process exists.
func TestNewCopyIsKnownBeforeItStarts(t *testing.T) {
	f := newFilterFixture(t, FirewallConfig{})
	f.allocations = webAndAPI()[:1]
	if _, err := f.Execute(context.Background(), applyAction(apiPolicy())); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(f.scripts["/ns/api-0"], "8000") {
		t.Fatal("open for a workload without a copy")
	}
	f.allocations = webAndAPI()
	if err := f.Protect(context.Background(), DesiredAllocation{ID: "web-0", Workload: "web"}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(f.scripts["/ns/api-0"], webMayCall) {
		t.Fatal("web started, and api does not know its address")
	}
	// Its address goes to somebody else. The old trust must be gone first.
	f.allocations = []FilteredAllocation{f.allocations[0],
		{ID: "other-0", Workload: "other", Address: "10.42.0.9", Namespace: "/ns/other-0"}}
	f.fail["/ns/api-0"] = errors.New("nft is broken")
	other := DesiredAllocation{ID: "other-0", Workload: "other"}
	if err := f.Protect(context.Background(), other); err == nil {
		t.Fatal("started at an address that api still trusts")
	}
	delete(f.fail, "/ns/api-0")
	if err := f.Protect(context.Background(), other); err != nil || strings.Contains(f.scripts["/ns/api-0"], "10.42.0.9") {
		t.Fatalf("api still trusts the address: %v", err)
	}
}

// After a reboot a namespace is new and empty, under the name it had.
func TestStartFiltersANewNamespaceAgain(t *testing.T) {
	f := newFilterFixture(t, FirewallConfig{})
	f.allocations = webAndAPI()
	if _, err := f.Execute(context.Background(), applyAction(apiPolicy())); err != nil {
		t.Fatal(err)
	}
	delete(f.scripts, "/ns/api-0")
	api := DesiredAllocation{ID: "api-0", Workload: "api"}
	if err := f.Protect(context.Background(), api); err != nil || !strings.Contains(f.scripts["/ns/api-0"], webMayCall) {
		t.Fatalf("started without rules: %v", err)
	}
	f.allocations[0].Namespace = ""
	if err := f.Protect(context.Background(), api); err == nil {
		t.Fatal("started without a namespace to filter")
	}
}

// The server is not needed to come back filtered.
// The node was stopped after the network was made and before its address was written
// down. That copy waits for its address, and the policy of all others must not wait for it.
func TestUnfinishedNetworkHoldsNobodyUp(t *testing.T) {
	f := newFilterFixture(t, FirewallConfig{})
	f.allocations = webAndAPI()
	f.allocations = append(f.allocations, FilteredAllocation{ID: "api-1", Workload: "api", Namespace: "/ns/api-1"})
	if _, err := f.Execute(context.Background(), applyAction(apiPolicy())); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(f.scripts["/ns/api-0"], webMayCall) || f.scripts["/ns/api-1"] != "" {
		t.Fatalf("got %q", f.scripts)
	}
	unfinished := DesiredAllocation{ID: "api-1", Workload: "api"}
	if err := f.Protect(context.Background(), unfinished); err == nil || !strings.Contains(err.Error(), "no network to filter") {
		t.Fatalf("starts unfiltered: %v", err)
	}
	f.allocations[len(f.allocations)-1].Address = "10.42.0.9"
	if err := f.Protect(context.Background(), unfinished); err != nil || !strings.Contains(f.scripts["/ns/api-1"], webMayCall) {
		t.Fatalf("not filtered with its address: %v", err)
	}
}

func TestPolicySurvivesARestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "policy.json")
	before := newFilterFixture(t, FirewallConfig{StatePath: path})
	if err := before.Restore("alpha"); err != nil {
		t.Fatalf("a new node: %v", err)
	}
	if _, err := before.Execute(context.Background(), applyAction(apiPolicy())); err != nil {
		t.Fatal(err)
	}
	after := newFilterFixture(t, FirewallConfig{StatePath: path})
	after.allocations = webAndAPI()
	if err := after.Restore("alpha"); err != nil || after.Policed() != 1 {
		t.Fatalf("restored %d workloads: %v", after.Policed(), err)
	}
	if err := after.Sync(context.Background()); err != nil || !strings.Contains(after.scripts["/ns/api-0"], webMayCall) {
		t.Fatalf("what kept running is not filtered: %v", err)
	}

	// One that cannot be read may have named any workload.
	if err := os.WriteFile(path, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	damaged := newFilterFixture(t, FirewallConfig{StatePath: path})
	damaged.allocations = webAndAPI()
	if err := damaged.Restore("alpha"); err == nil {
		t.Fatal("a damaged policy was restored")
	}
	web := DesiredAllocation{ID: "web-0", Workload: "web"}
	if err := damaged.Protect(context.Background(), web); err == nil {
		t.Fatal("started although nobody knows what to filter")
	}
	if _, err := damaged.Execute(context.Background(), applyAction(apiPolicy())); err != nil {
		t.Fatal(err)
	}
	if err := damaged.Protect(context.Background(), web); err != nil {
		t.Fatalf("after the server sent it again: %v", err)
	}
	if err := newFilterFixture(t, FirewallConfig{StatePath: path}).Restore("beta"); err == nil {
		t.Fatal("took up the policy of another node")
	}
}

// Without nft nothing can be filtered. The node says so, and does not start on
// its own what it was told to filter.
func TestNodeWithoutNft(t *testing.T) {
	f := newFilterFixture(t, FirewallConfig{Absent: true})
	f.allocations = webAndAPI()
	evidence, err := f.Execute(context.Background(), applyAction(apiPolicy()))
	if err != nil || evidence.Observed["enforced"] != "false" || evidence.Observed["fingerprint"] != "" {
		t.Fatalf("answered %v, %v", evidence.Observed, err)
	}
	if err := f.Protect(context.Background(), DesiredAllocation{ID: "api-0", Workload: "api"}); err == nil {
		t.Error("the filtered workload was started open")
	}
	if err := f.Protect(context.Background(), DesiredAllocation{ID: "web-0", Workload: "web"}); err != nil {
		t.Errorf("a workload without a policy: %v", err)
	}
	if f.writes != 0 {
		t.Error("nft was called")
	}
}

func TestRehearsalInstallsNothing(t *testing.T) {
	f := newFilterFixture(t, FirewallConfig{DryRun: true})
	f.allocations = webAndAPI()
	for range 2 {
		evidence, err := f.Execute(context.Background(), applyAction(apiPolicy()))
		if err != nil || evidence.Observed["dry_run"] != "true" {
			t.Fatalf("answered %v, %v", evidence.Observed, err)
		}
	}
	if err := f.Protect(context.Background(), DesiredAllocation{ID: "api-0", Workload: "api"}); err != nil || f.writes != 0 {
		t.Fatalf("%v, %d writes", err, f.writes)
	}
}

// A policy that is not in force everywhere is not confirmed, the rest of the
// node is still brought up to date, and the next attempt finishes the work.
func TestPartialFailureIsReportedAndRepaired(t *testing.T) {
	f := newFilterFixture(t, FirewallConfig{})
	f.allocations = append(webAndAPI(), FilteredAllocation{
		ID: "api-1", Workload: "api", Address: "10.42.0.6", Namespace: "/ns/api-1"})
	f.fail["/ns/api-0"] = errors.New("busy")
	if _, err := f.Execute(context.Background(), applyAction(apiPolicy())); err == nil || !strings.Contains(err.Error(), `"api-0": busy`) {
		t.Fatalf("got %v", err)
	}
	if !strings.Contains(f.scripts["/ns/api-1"], webMayCall) {
		t.Fatal("one broken namespace left another open")
	}
	delete(f.fail, "/ns/api-0")
	if err := f.Sync(context.Background()); err != nil || !strings.Contains(f.scripts["/ns/api-0"], webMayCall) {
		t.Fatalf("not repaired: %v", err)
	}
}

func TestNftErrorIsPassedOn(t *testing.T) {
	f := newFilterFixture(t, FirewallConfig{})
	f.allocations = webAndAPI()
	if err := os.WriteFile(f.config.Command, []byte("#!/bin/sh\necho 'syntax error, unexpected junk' >&2\nexit 1\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := f.Execute(context.Background(), applyAction(apiPolicy())); err == nil || !strings.Contains(err.Error(), "unexpected junk") {
		t.Fatalf("got %v", err)
	}
}

func TestFirewallRefusesWhatItCannotRead(t *testing.T) {
	f := newFilterFixture(t, FirewallConfig{})
	foreign, old := apiPolicy(), apiPolicy()
	foreign.Node, old.Format = "beta", 0
	for name, policy := range map[string]*control.CompiledPolicy{"none": nil, "another node's": foreign, "another version": old} {
		if _, err := f.Execute(context.Background(), applyAction(policy)); err == nil {
			t.Errorf("accepted a policy: %s", name)
		}
	}
}

// Whatever starts a container goes through here: the server's first start, a
// job, and the node bringing it back by itself.
func TestNothingStartsUnfiltered(t *testing.T) {
	n := newLaunchNode(t)
	f := newFilterFixture(t, FirewallConfig{})
	n.runtime.Firewall = f.Firewall
	if _, err := f.Execute(context.Background(), applyAction(&control.CompiledPolicy{Format: control.PolicyFormat,
		Node: "alpha", Workloads: []control.WorkloadRules{{Workload: "web"}}})); err != nil {
		t.Fatal(err)
	}
	f.allocations = []FilteredAllocation{{ID: "web-0", Workload: "web", Address: "10.42.0.2", Namespace: "/ns/web-0"}}
	f.fail["/ns/web-0"] = fmt.Errorf("cannot enter")
	entry := DesiredAllocation{ID: "web-0", Workload: "web", Image: testImage, Address: "10.42.0.2", Running: true}
	if _, err := n.runtime.Launch(context.Background(), entry); err == nil || !strings.Contains(err.Error(), "cannot enter") {
		t.Fatalf("got %v", err)
	}
	if state, _ := n.backend.Inspect(context.Background(), "web-0"); state.Running {
		t.Fatal("the process runs without its rules")
	}
	delete(f.fail, "/ns/web-0")
	if _, err := n.runtime.Launch(context.Background(), entry); err != nil {
		t.Fatal(err)
	}
	if f.scripts["/ns/web-0"] == "" {
		t.Fatal("started without rules")
	}
}
