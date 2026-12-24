package control

import (
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

func policyWorld() (World, map[string]int) {
	now := time.Now().UTC()
	world := World{
		Revision:   3,
		ObservedAt: now,
		Nodes: map[string]*Node{
			"alpha": {ID: "alpha", Healthy: true},
		},
		Allocations: map[string]*Allocation{
			"api-0": {
				ID: "api-0", Workload: "api", Node: "alpha", Address: "10.42.0.5",
				Phase: AllocationRunning, Ready: true, ReadyExpiresAt: now.Add(time.Minute),
			},
			"web-0": {
				ID: "web-0", Workload: "web", Node: "alpha", Address: "10.42.0.9",
				Phase: AllocationRunning, Ready: true, ReadyExpiresAt: now.Add(time.Minute),
			},
		},
	}
	return world, map[string]int{"api": 8000, "web": 80}
}

func compileOne(t *testing.T, policy NetworkPolicy) WorkloadRules {
	t.Helper()
	world, ports := policyWorld()
	compiled, err := CompilePolicies(world, ports, []NetworkPolicy{policy}, "alpha")
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	if err := compiled.Validate(); err != nil {
		t.Fatalf("the node would refuse what the kernel compiled: %v", err)
	}
	rules, known := compiled.For(policy.Workload)
	if !known {
		t.Fatalf("nothing was compiled for %q", policy.Workload)
	}
	return rules
}

// A policy without rules is an entry without openings, which the node denies
// everything. Leaving the workload out would leave it open instead.
func TestEmptyPolicyIsStillAnEntry(t *testing.T) {
	if rules := compileOne(t, NetworkPolicy{Workload: "api"}); len(rules.Ingress)+len(rules.Egress) != 0 {
		t.Fatalf("an empty policy opens %+v", rules)
	}
}

// A workload is named and not resolved. Only the node knows which addresses its
// copies have, and the same address on another node belongs to somebody else.
func TestPolicyNamesWorkloadsAndNoAddresses(t *testing.T) {
	policy := NetworkPolicy{Workload: "api",
		Ingress: []IngressRule{{FromWorkload: "web", Port: 8000}},
		Egress:  []EgressRule{{ToWorkload: "db"}}}
	rules := compileOne(t, policy)
	if want := []Opening{{Workload: "web", Port: 8000}}; !reflect.DeepEqual(rules.Ingress, want) {
		t.Errorf("ingress %+v, want %+v", rules.Ingress, want)
	}
	if want := []Opening{{Workload: "db"}}; !reflect.DeepEqual(rules.Egress, want) {
		t.Errorf("egress %+v, want %+v", rules.Egress, want)
	}
	// So where copies run is no reason to send anything again.
	world, ports := policyWorld()
	before, _ := CompilePolicies(world, ports, []NetworkPolicy{policy}, "alpha")
	world.Allocations["web-0"].Node, world.Allocations["api-0"].Address = "beta", "10.42.0.77"
	after, _ := CompilePolicies(world, ports, []NetworkPolicy{policy}, "alpha")
	if before.Fingerprint() != after.Fingerprint() {
		t.Error("moving a copy changes the policy of a node")
	}
}

// "Anywhere" is the internet. The machines beside this one, the tailnet, and the
// provider's metadata service have to be asked for by name.
func TestWideEgressLeavesTheInsideOut(t *testing.T) {
	for cidr, want := range map[string][]string{
		"0.0.0.0/0":          {"10.0.0.0/8", "100.64.0.0/10", "169.254.0.0/16", "172.16.0.0/12", "192.168.0.0/16"},
		"10.0.0.0/7":         {"10.0.0.0/8"},
		"10.0.0.0/8":         nil,
		"10.1.2.0/24":        nil,
		"169.254.169.254/32": nil,
		"100.64.0.0/10":      nil,
		"203.0.113.0/24":     nil,
	} {
		rules := compileOne(t, NetworkPolicy{Workload: "api", Egress: []EgressRule{{ToCIDR: cidr, Port: 443}}})
		if got := rules.Egress[0]; got.CIDR != cidr || !slices.Equal(got.Except, want) {
			t.Errorf("%s: got %+v, want everything but %v", cidr, got, want)
		}
	}
	// Bits below the mask mean nothing and would only make two spellings differ.
	rules := compileOne(t, NetworkPolicy{Workload: "api", Egress: []EgressRule{{ToCIDR: "10.1.2.3/24"}}})
	if rules.Egress[0].CIDR != "10.1.2.0/24" {
		t.Errorf("not canonical: %+v", rules.Egress[0])
	}
}

// The node renders these values as root. It checks them although they are signed.
func TestNodeRefusesAMalformedPolicy(t *testing.T) {
	in := func(o Opening) CompiledPolicy {
		return CompiledPolicy{Format: PolicyFormat, Node: "alpha",
			Workloads: []WorkloadRules{{Workload: "api", Ingress: []Opening{o}}}}
	}
	if err := in(Opening{Workload: "web", Port: 80}).Validate(); err != nil {
		t.Fatal(err)
	}
	for name, policy := range map[string]CompiledPolicy{
		"another format":    {Node: "alpha"},
		"no name":           {Format: PolicyFormat, Workloads: []WorkloadRules{{}}},
		"named twice":       {Format: PolicyFormat, Workloads: []WorkloadRules{{Workload: "a"}, {Workload: "a"}}},
		"no peer":           in(Opening{Port: 80}),
		"two peers":         in(Opening{Workload: "web", CIDR: "10.0.0.0/8", Port: 80}),
		"no port":           in(Opening{Workload: "web"}),
		"port out of range": in(Opening{Workload: "web", Port: 70000}),
		"a statement":       in(Opening{CIDR: "10.0.0.0/8 accept\nflush ruleset\n#", Port: 80}),
		"in an exception":   in(Opening{CIDR: "0.0.0.0/0", Except: []string{"} accept #"}, Port: 80}),
		"exception alone":   in(Opening{Workload: "web", Except: []string{"10.0.0.0/8"}, Port: 80}),
	} {
		if err := policy.Validate(); err == nil {
			t.Errorf("%s: accepted %+v", name, policy)
		}
	}
}

func TestEgressRequiresPortForEntireNonPrivatePrefix(t *testing.T) {
	for _, cidr := range []string{"0.0.0.0/0", "203.0.113.1/32", "10.1.2.3/7", "172.16.0.0/11", "192.168.0.0/15"} {
		p := NetworkPolicy{Workload: "api", Egress: []EgressRule{{ToCIDR: cidr}}}
		if err := p.Validate(); err == nil {
			t.Errorf("allowed unrestricted egress to %s", cidr)
		}
		p.Egress[0].Port = 443
		if err := p.Validate(); err != nil {
			t.Errorf("refused bounded egress to %s: %v", cidr, err)
		}
	}
	for _, cidr := range []string{"10.0.0.0/8", "172.16.0.0/12", "192.168.12.0/24"} {
		p := NetworkPolicy{Workload: "api", Egress: []EgressRule{{ToCIDR: cidr}}}
		if err := p.Validate(); err != nil {
			t.Errorf("refused private egress to %s: %v", cidr, err)
		}
	}
}

func TestIngressDefaultsToDeclaredPort(t *testing.T) {
	world, ports := policyWorld()
	policies := []NetworkPolicy{{Workload: "api", Ingress: []IngressRule{{FromCIDR: "10.0.0.0/8"}}}}
	got, err := CompilePolicies(world, ports, policies, "alpha")
	if err != nil || got.Workloads[0].Ingress[0].Port != 8000 {
		t.Fatalf("expected only the declared port: %v, %v", got, err)
	}
	delete(ports, "api")
	if _, err := CompilePolicies(world, ports, policies, "alpha"); err == nil {
		t.Fatal("allowed ingress without a declared or explicit port")
	}
}

// A malformed CIDR must be refused at compile time. Passing it through would
// have the node refuse the policy of every workload.
func TestPolicyRefusesMalformedCIDR(t *testing.T) {
	world, ports := policyWorld()
	_, err := CompilePolicies(world, ports, []NetworkPolicy{{
		Workload: "api",
		Ingress:  []IngressRule{{FromCIDR: "not-a-cidr", Port: 80}},
	}}, "alpha")
	if err == nil {
		t.Fatal("expected a malformed CIDR to be refused")
	}
}

func TestPolicyValidationRefusesAmbiguousRules(t *testing.T) {
	for _, policy := range []NetworkPolicy{
		{Workload: "api", Ingress: []IngressRule{{}}},
		{Workload: "api", Ingress: []IngressRule{{FromWorkload: "web", FromCIDR: "10.0.0.0/8"}}},
		{Workload: "api", Egress: []EgressRule{{}}},
		{Workload: "api", Egress: []EgressRule{{ToWorkload: "db", ToCIDR: "10.0.0.0/8"}}},
		{Workload: "api", Ingress: []IngressRule{{FromWorkload: "web", Port: 70000}}},
		{Workload: ""},
	} {
		if err := policy.Validate(); err == nil {
			t.Fatalf("accepted an invalid policy: %+v", policy)
		}
	}
}

// Compilation must be deterministic, or every reconciliation would look like a
// change and reinstall the ruleset.
func TestCompilationIsDeterministic(t *testing.T) {
	world, ports := policyWorld()
	policies := []NetworkPolicy{{
		Workload: "api",
		Ingress:  []IngressRule{{FromWorkload: "web", Port: 8000}},
		Egress:   []EgressRule{{ToCIDR: "10.0.0.0/8", Port: 5432}},
	}}

	first, err := CompilePolicies(world, ports, policies, "alpha")
	if err != nil {
		t.Fatal(err)
	}
	for range 20 {
		next, err := CompilePolicies(world, ports, policies, "alpha")
		if err != nil {
			t.Fatal(err)
		}
		if next.Fingerprint() != first.Fingerprint() {
			t.Fatalf("compilation is not deterministic:\n%+v\nvs\n%+v", first, next)
		}
	}
}

// A changed policy must produce a different fingerprint, or a node would never
// be told to reinstall.
func TestFingerprintChangesWithPolicy(t *testing.T) {
	world, ports := policyWorld()
	first, _ := CompilePolicies(world, ports, []NetworkPolicy{{
		Workload: "api", Ingress: []IngressRule{{FromWorkload: "web", Port: 8000}},
	}}, "alpha")
	second, _ := CompilePolicies(world, ports, []NetworkPolicy{{
		Workload: "api", Ingress: []IngressRule{{FromWorkload: "web", Port: 9000}},
	}}, "alpha")

	if first.Fingerprint() == second.Fingerprint() {
		t.Fatal("a changed policy produced the same fingerprint")
	}
}

// A policy goes to the node it was compiled for.
func TestApplyPolicyRefusesForeignPolicy(t *testing.T) {
	world, _ := policyWorld()
	world.Nodes["beta"] = &Node{ID: "beta", Healthy: true}
	compiled, err := nodePolicy(apiPolicyGoal(), world, "beta")
	if err != nil {
		t.Fatal(err)
	}
	err = validateApplyPolicy(apiPolicyGoal(), world, applyPolicy(apiPolicyGoal(), "alpha", compiled))
	if err == nil || !strings.Contains(err.Error(), `compiled for node "beta"`) {
		t.Fatalf("a policy for another node: %v", err)
	}
}

func TestApplyPolicyRequiresACompiledPolicy(t *testing.T) {
	world, _ := policyWorld()
	if err := validateApplyPolicy(Goal{ID: "g"}, world, Action{
		ID: "apply", Kind: ActionApplyPolicy, Node: "alpha",
	}); err == nil {
		t.Fatal("expected an action with no policy to be refused")
	}
}

// Only the network agent may install firewall rules.
func TestOnlyNetworkAgentMayApplyPolicy(t *testing.T) {
	policy := DefaultPolicy()
	if !policy.Grants["network-agent"][ActionApplyPolicy] {
		t.Fatal("network agent cannot apply policy")
	}
	for _, agent := range []string{"placement-agent", "rollout-agent", "storage-agent"} {
		if policy.Grants[agent][ActionApplyPolicy] {
			t.Fatalf("%s must not be granted firewall control", agent)
		}
	}
}
