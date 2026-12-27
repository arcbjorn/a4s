package control

import (
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

// startedCopy returns a workload with one of everything and a copy of it that
// was started from exactly that.
func startedCopy() (WorkloadSpec, *Allocation) {
	spec := WorkloadSpec{
		Name: "web", Image: spreadImage, Port: 8080, Replicas: 1,
		Resources:  Resources{CPUMillis: 100, MemoryMB: 64},
		LaunchSpec: LaunchSpec{Env: []EnvVar{{Name: "MODE", Value: "a"}}},
		Secrets:    []SecretRef{{Name: "token", Version: "1", MountPath: "/run/token"}},
		Volumes:    []VolumeRef{{Name: "data", MountPath: "/data"}},
		Runtime: &AgentRuntime{Budget: Budget{Tokens: 1000},
			Tools: []ToolGrant{{Name: "read", Scope: "repo"}, {Name: "write", Scope: "repo", Mutating: true}}},
	}
	return spec, &Allocation{
		ID: "web-0", Workload: "web", Image: spec.Image, Port: spec.Port, Resources: spec.Resources,
		Launch: spec.LaunchSpec.Fingerprint(), Phase: AllocationRunning,
		Secrets: map[string]string{"token": "1"}, Volumes: map[string]uint64{"data": 1},
		Mounts: map[string]string{secretKey("token"): "/run/token", volumeKey("data"): "/data"},
		Budget: spec.Runtime.Budget, Envelope: ToolFingerprint(spec.Runtime.Tools),
	}
}

// Every field of a workload either changes what a running copy is, or has a
// reason not to. A field added later fails here until somebody decides.
func TestEveryWorkloadChangeIsNoticed(t *testing.T) {
	noticed := map[string]func(*WorkloadSpec){
		"Name":       func(w *WorkloadSpec) { w.Name = "other" },
		"Image":      func(w *WorkloadSpec) { w.Image = strings.Replace(spreadImage, "33", "44", 1) },
		"Port":       func(w *WorkloadSpec) { w.Port = 9090 },
		"Resources":  func(w *WorkloadSpec) { w.Resources.MemoryMB++ },
		"LaunchSpec": func(w *WorkloadSpec) { w.Env = []EnvVar{{Name: "MODE", Value: "b"}} },
		"Secrets":    func(w *WorkloadSpec) { w.Secrets = []SecretRef{{Name: "token", Version: "2", MountPath: "/run/token"}} },
		"Volumes":    func(w *WorkloadSpec) { w.Volumes = nil },
		"GPU":        func(w *WorkloadSpec) { w.GPU = &GPURequest{Count: 1} },
		"Runtime": func(w *WorkloadSpec) {
			w.Runtime = &AgentRuntime{Budget: Budget{Tokens: 10}, Tools: w.Runtime.Tools}
		},
	}
	elsewhere := map[string]string{
		"Replicas":            "counted, by desiredReplicas",
		"Policy":              "compared with what each node installed, by policyEnforced",
		"Placement":           "decides where the next copy goes",
		"NodeLoss":            "decides what happens once a node is lost",
		"Schedule":            "decides when a copy is made",
		"Privileged":          "refused at admission",
		"Stateful":            "decides what the kernel allows, and is not sent to a copy",
		"Engine":              "decides how a copy is probed and backed up, and is not sent to it",
		"Attestation":         "a statement about the image, which is compared itself",
		"RollbackAttestation": "a statement about an image, which is compared itself",
		"ContainerGroup":      "compared by its digest, see TestEveryContainerChangeIsNoticed",
		"Replace":             "decides how the copies are replaced",
		"Health":              "decides when a copy is repaired, and is not sent to it",
		"StartOrder":          "decides when a copy is started for the first time",
		"Names":               "published by the name servers, and not known to a copy",
	}
	fields := reflect.TypeFor[WorkloadSpec]()
	for i := range fields.NumField() {
		name := fields.Field(i).Name
		change, compared := noticed[name]
		if _, handled := elsewhere[name]; compared == handled {
			t.Errorf("decide whether a change of %s replaces the running copies", name)
			continue
		}
		if !compared {
			continue
		}
		spec, copied := startedCopy()
		if !copied.runs(spec) {
			t.Fatal("a copy does not match the workload it was started from")
		}
		if change(&spec); copied.runs(spec) {
			t.Errorf("a change of %s is not noticed", name)
		}
	}
}

func TestAttachmentsHaveToMatch(t *testing.T) {
	tests := map[string]struct {
		change func(*WorkloadSpec, *Allocation)
		want   bool
	}{
		"secret moved": {func(w *WorkloadSpec, _ *Allocation) { w.Secrets[0].MountPath = "/etc/token" }, false},
		"secret as a variable": {func(w *WorkloadSpec, _ *Allocation) {
			w.Secrets[0].MountPath, w.Secrets[0].Env = "", []string{"TOKEN"}
		}, false},
		"secret added": {func(w *WorkloadSpec, _ *Allocation) {
			w.Secrets = append(w.Secrets, SecretRef{Name: "b", Version: "1"})
		}, false},
		"secret removed":         {func(w *WorkloadSpec, _ *Allocation) { w.Secrets = nil }, false},
		"volume moved":           {func(w *WorkloadSpec, _ *Allocation) { w.Volumes[0].MountPath = "/srv" }, false},
		"volume read-only":       {func(w *WorkloadSpec, _ *Allocation) { w.Volumes[0].ReadOnly = true }, false},
		"volume added":           {func(w *WorkloadSpec, _ *Allocation) { w.Volumes = append(w.Volumes, VolumeRef{Name: "b"}) }, false},
		"tool added":             {func(w *WorkloadSpec, _ *Allocation) { w.Runtime.Tools = w.Runtime.Tools[:1] }, false},
		"tools in another order": {func(w *WorkloadSpec, _ *Allocation) { slices.Reverse(w.Runtime.Tools) }, true},
		// History from before nodes reported it has no paths and no envelope.
		// Replacing every service because of an upgrade would be an outage.
		"paths never reported":    {func(_ *WorkloadSpec, a *Allocation) { a.Mounts = nil }, true},
		"envelope never reported": {func(_ *WorkloadSpec, a *Allocation) { a.Envelope = "" }, true},
		// Not started yet: what is missing or outdated is still brought in.
		"created without its secret": {func(_ *WorkloadSpec, a *Allocation) {
			a.Phase, a.Secrets = AllocationCreated, nil
		}, true},
		"created with an old secret": {func(_ *WorkloadSpec, a *Allocation) {
			a.Phase, a.Secrets["token"] = AllocationCreated, "0"
		}, true},
		"created with a secret nobody asks for": {func(_ *WorkloadSpec, a *Allocation) {
			a.Phase, a.Secrets["old"] = AllocationCreated, "1"
		}, false},
		"stopped without its volume": {func(_ *WorkloadSpec, a *Allocation) {
			a.Phase, a.Volumes = AllocationStopped, nil
		}, false},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			spec, copied := startedCopy()
			test.change(&spec, copied)
			if got := copied.runs(spec); got != test.want {
				t.Fatalf("runs = %t, want %t", got, test.want)
			}
		})
	}
}

// A new version of a secret reaches the running service, and is there before
// the goal is called met.
func TestSecretRotationReplacesTheCopy(t *testing.T) {
	goal := recoveryGoal(2, 0)
	goal.Workload.Secrets = []SecretRef{{Name: "token", Version: "1", MountPath: "/run/token"}}
	h := newLossHarness(t, goal, lossWorld())
	if err := h.pass(t, 2*time.Minute); err != nil {
		t.Fatal(err)
	}
	starts := h.fleet.starts
	h.goal = goal.Clone()
	h.goal.Workload.Secrets[0].Version = "2"
	if goalAchieved(h.goal, h.world()) {
		t.Fatal("a rotated secret is reported in place before anything happened")
	}
	if err := h.pass(t, 20*time.Minute); err != nil {
		t.Fatal(err)
	}
	for id, allocation := range h.world().Allocations {
		if allocation.Secrets["token"] != "2" || allocation.Phase != AllocationRunning {
			t.Errorf("%s is %s with version %q", id, allocation.Phase, allocation.Secrets["token"])
		}
	}
	if got := h.fleet.starts - starts; got != 2 {
		t.Errorf("rotating one secret started %d copies, want each of 2 once", got)
	}
}

// Replacing a copy that holds data needs an operator. Until then the service
// runs on as it is, instead of being stopped by a plan that cannot finish.
func TestStatefulUpdateWaitsForApproval(t *testing.T) {
	goal := recoveryGoal(1, 0)
	goal.Workload.Stateful = true
	goal.Workload.Volumes = []VolumeRef{{Name: "data", MountPath: "/data"}, {Name: "cache", MountPath: "/cache"}}
	h := newLossHarness(t, goal, lossWorld())
	if err := h.pass(t, 2*time.Minute); err != nil {
		t.Fatal(err)
	}
	h.goal = goal.Clone()
	h.goal.Workload.Image = strings.Replace(spreadImage, "33", "44", 1)

	proposal, err := RolloutAgent{MinAvailable: 0}.Propose(h.goal, h.world())
	if err != nil {
		t.Fatal(err)
	}
	var kinds []ActionKind
	for _, action := range proposal.Actions {
		kinds = append(kinds, action.Kind)
	}
	if want := []ActionKind{ActionStopAllocation, ActionDetachVolume, ActionDetachVolume,
		ActionDeleteAllocation}; !slices.Equal(kinds, want) {
		t.Fatalf("the copy is retired with %v, want %v", kinds, want)
	}

	if err := h.pass(t, 5*time.Minute); err == nil {
		t.Fatal("a stateful service was replaced without an approval")
	}
	h.want(t, "without an approval", "a/web-0")
	if got := h.world().Allocations["web-0"]; got.Image != spreadImage || len(got.Volumes) != 2 {
		t.Fatalf("the refused update changed the copy: %+v", got)
	}

	h.observe(t, Evidence{Kind: EvidenceApprovalGranted, Target: "destroy", Observed: map[string]string{
		"goal": goal.ID, "scope": "destroy-stateful", "issued_by": "operator:test"}})
	if err := h.pass(t, 10*time.Minute); err != nil {
		t.Fatalf("the approved update did not go through: %v", err)
	}
	got := h.world().Allocations["web-0"]
	if got.Image != h.goal.Workload.Image || len(got.Volumes) != 2 {
		t.Fatalf("after the update: %+v", got)
	}
	for name, volume := range h.world().Volumes {
		if volume.Owner != "web-0" || volume.Node != "a" {
			t.Errorf("volume %s ended up with %q on %q", name, volume.Owner, volume.Node)
		}
	}
}

func TestOwnership(t *testing.T) {
	owner := Goal{ID: "shop", Workload: WorkloadSpec{Name: "web", Volumes: []VolumeRef{{Name: "data"}}},
		Route: &RouteSpec{Host: "shop.example.com"}}
	tests := map[string]struct {
		goal Goal
		want string
	}{
		"its own new version": {owner, ""},
		"nothing in common":   {Goal{ID: "b", Workload: WorkloadSpec{Name: "api"}}, ""},
		"the workload":        {Goal{ID: "b", Workload: WorkloadSpec{Name: "web"}}, `workload "web" belongs to goal "shop"`},
		"a volume": {Goal{ID: "b", Workload: WorkloadSpec{Name: "api", Volumes: []VolumeRef{{Name: "data"}}}},
			`volume "data" belongs to goal "shop"`},
		"the host, spelled differently": {Goal{ID: "b", Workload: WorkloadSpec{Name: "api"},
			Route: &RouteSpec{Host: "Shop.Example.com."}}, `belongs to goal "shop"`},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			err := CheckOwnership(test.goal, []Goal{owner})
			if test.want == "" && err != nil || test.want != "" && (err == nil || !strings.Contains(err.Error(), test.want)) {
				t.Fatalf("got %v, want %q", err, test.want)
			}
		})
	}
}

// policyPair is two goals with a policy each, running on one node, and a third
// without.
func policyPair() (World, Goal, Goal) {
	world, _ := policyWorld()
	world.normalize()
	web := Goal{ID: "web", Workload: WorkloadSpec{Name: "web", Port: 80,
		Policy: &NetworkPolicy{Ingress: []IngressRule{{FromCIDR: "10.42.0.0/16"}}}}}
	return world, apiPolicyGoal(), web
}

// A node has one ruleset. The one computed for either goal has to hold both
// policies, or installing it would open or cut off the other workload.
func TestNodePolicyHoldsEveryGoal(t *testing.T) {
	world, api, web := policyPair()
	goals := []Goal{api, web}
	first, err := nodePolicy(api, world.WithGoals(goals), "alpha")
	if err != nil {
		t.Fatal(err)
	}
	second, err := nodePolicy(web, world.WithGoals(goals), "alpha")
	if err != nil {
		t.Fatal(err)
	}
	if first.Fingerprint() != second.Fingerprint() {
		t.Fatal("two goals on one node compute different rulesets, and would take turns installing them")
	}
	for workload, port := range map[string]int{"api": 8000, "web": 80} {
		if rules, _ := first.For(workload); len(rules.Ingress) != 1 || rules.Ingress[0].Port != port {
			t.Errorf("the policy opens %+v for %q, want port %d", rules, workload, port)
		}
	}
	// The kernel derives the same one, and refuses the ruleset of one goal alone.
	alone, err := nodePolicy(api, world, "alpha")
	if err != nil {
		t.Fatal(err)
	}
	shared := world.WithGoals(goals)
	if err := validateApplyPolicy(api, shared, applyPolicy(api, "alpha", first)); err != nil {
		t.Errorf("the shared ruleset was refused: %v", err)
	}
	if err := validateApplyPolicy(api, shared, applyPolicy(api, "alpha", alone)); err == nil {
		t.Error("a ruleset that leaves out the other goal's policy was authorized")
	}
}

// Another goal's mistake neither blocks this one nor opens the other workload.
func TestBrokenPolicyStaysItsOwnProblem(t *testing.T) {
	world, api, web := policyPair()
	web.Workload.Port = 0
	world = world.WithGoals([]Goal{api, web})
	compiled, err := nodePolicy(api, world, "alpha")
	if err != nil {
		t.Fatalf("another goal's policy blocks this one: %v", err)
	}
	if rules, policed := compiled.For("web"); !policed || len(rules.Ingress)+len(rules.Egress) != 0 {
		t.Errorf("the workload with the broken policy is not denied everything: %t %+v", policed, rules)
	}
	if _, err := (NetworkAgent{}).Propose(web, world); err == nil || !strings.Contains(err.Error(), "needs a declared port") {
		t.Errorf("the goal with the broken policy is told %v", err)
	}
}

func TestIngressWithoutAnyPortIsRefused(t *testing.T) {
	scenario := validScenario()
	scenario.Goal.Route = nil
	scenario.Goal.Workload.Port = 0
	goal := &scenario.Goal
	goal.Workload.Policy = &NetworkPolicy{Ingress: []IngressRule{{FromCIDR: "10.0.0.0/8"}}}
	if err := validateNetworkPolicy(goal); err == nil || !strings.Contains(err.Error(), "names no port") {
		t.Fatalf("a policy that can never be compiled was accepted: %v", err)
	}
	goal.Workload.Policy.Ingress[0].Port = 80
	if err := validateNetworkPolicy(goal); err != nil {
		t.Fatalf("a rule with a port was refused: %v", err)
	}
}

// A workload whose goal dropped its policy stays cut off until the node hears of
// it, and that goal asks for nothing any more. So whoever notices says it.
func TestDroppedPolicyIsTakenOffTheNodes(t *testing.T) {
	world, api, web := policyPair()
	held, err := nodePolicy(api, world.WithGoals([]Goal{api, web}), "alpha")
	if err != nil {
		t.Fatal(err)
	}
	world.Nodes["alpha"].PolicyFingerprint = held.Fingerprint()
	web.Workload.Policy = nil
	for _, left := range []int{1, 0} {
		if left == 0 {
			api.Workload.Policy = nil
		}
		world = world.WithGoals([]Goal{api, web})
		proposal, err := (NetworkAgent{}).Propose(web, world)
		// Names come first; with them in place only the policy is left.
		for err == nil && len(proposal.Actions) == 1 && proposal.Actions[0].Kind == ActionPublishZone {
			world.Nodes["alpha"].ZoneFingerprint = proposal.Actions[0].Zone.Fingerprint()
			proposal, err = (NetworkAgent{}).Propose(web, world)
		}
		if err != nil || len(proposal.Actions) != 1 || proposal.Actions[0].Kind != ActionApplyPolicy {
			t.Fatalf("%d policies left: the node is not told: %v, %+v", left, err, proposal.Actions)
		}
		update := proposal.Actions[0]
		if len(update.Policy.Workloads) != left {
			t.Fatalf("%d policies left, sent %+v", left, update.Policy.Workloads)
		}
		if err := validateApplyPolicy(web, world, update); err != nil {
			t.Fatalf("%d policies left: %v", left, err)
		}
		world.Nodes["alpha"].PolicyFingerprint = update.Policy.Fingerprint()
		if actions := outdatedPolicies(web, world); len(actions) != 0 {
			t.Fatalf("%d policies left: sent again in every round", left)
		}
	}
	// Leaving out a policy that is still declared would open its workload.
	empty := CompiledPolicy{Format: PolicyFormat, Node: "alpha", Workloads: []WorkloadRules{}}
	_, api, _ = policyPair()
	if err := validateApplyPolicy(web, world.WithGoals([]Goal{api, web}), applyPolicy(web, "alpha", empty)); err == nil {
		t.Fatal("a policy another goal declares may be left out")
	}
}

// filteredWorld is two empty nodes, and a goal with a policy and an image that
// is present on both.
func filteredWorld() (World, Goal) {
	goal := recoveryGoal(1, 0)
	goal.Workload.Port = 8080
	goal.Workload.Policy = &NetworkPolicy{Workload: goal.Workload.Name}
	return lossWorld(), goal
}

// The policy is on the node before the copy is, so there is no moment in which
// the process runs unfiltered.
func TestPolicyIsInForceBeforeTheFirstStart(t *testing.T) {
	world, goal := filteredWorld()
	executor := NewMemoryExecutor(world)
	engine := NewEngine(executor, RemediationAgent{}, RolloutAgent{}, PlacementAgent{}, NetworkAgent{})
	if err := engine.Run(goal, 10); err != nil {
		t.Fatal(err)
	}
	var order []string
	for _, event := range engine.Events {
		if event.Type == EventActionCompleted {
			order = append(order, event.Kind)
		}
	}
	policy, create := slices.Index(order, string(ActionApplyPolicy)), slices.Index(order, string(ActionCreateAllocation))
	if policy < 0 || create < policy {
		t.Fatalf("order of actions: %v", order)
	}
	if count := strings.Count(strings.Join(order, " "), string(ActionApplyPolicy)); count != 1 {
		t.Errorf("only the node that needs it is asked, and once: %d times", count)
	}
}

// The kernel holds to it whoever proposes.
func TestKernelStartsNothingUnfiltered(t *testing.T) {
	world, goal := filteredWorld()
	kernel := Kernel{Policy: DefaultPolicy()}
	open := goal
	open.Workload.Policy = nil
	plan, err := (PlacementAgent{}).Propose(open, world)
	if err != nil || len(plan.Actions) == 0 {
		t.Fatalf("no plan to try: %v", err)
	}
	if err := kernel.Authorize((PlacementAgent{}).Descriptor(), open, world, plan); err != nil {
		t.Fatal(err)
	}
	err = kernel.Authorize((PlacementAgent{}).Descriptor(), goal, world, plan)
	if err == nil || !strings.Contains(err.Error(), "does not hold the current network policy") {
		t.Fatalf("an unfiltered start: %v", err)
	}
}

// A node without a firewall is passed over. If there is no other, the goal says
// so and nothing runs, rather than running open.
func TestFilteredWorkloadAvoidsNodesWithoutAFirewall(t *testing.T) {
	world, goal := filteredWorld()
	first, waiting, err := planPlacement(goal, world)
	if err != nil || waiting == "" || len(first.Actions) != 0 {
		t.Fatalf("placement does not wait for the policy: %v %q %+v", err, waiting, first.Actions)
	}
	world.Nodes[waiting].FirewallMissing = FirewallAbsent
	_, other, err := planPlacement(goal, world)
	if err != nil || other == "" || other == waiting {
		t.Fatalf("went from %q to %q: %v", waiting, other, err)
	}
	for _, node := range world.Nodes {
		node.FirewallMissing = FirewallAbsent
	}
	_, _, err = planPlacement(goal, world)
	if unenforced := (*PolicyUnenforced)(nil); !errors.As(err, &unenforced) {
		t.Fatalf("without any firewall: %v", err)
	}
	goal.Workload.Policy = nil
	if plan, _, err := planPlacement(goal, world); err != nil || len(plan.Actions) == 0 {
		t.Fatalf("a workload without a policy needs no firewall: %v", err)
	}
}

// An update that has to stop the only copy first leaves it alone where the new one
// could not start again.
func TestUpdateKeepsACopyThatCouldNotComeBack(t *testing.T) {
	world, goal := filteredWorld()
	goal.Workload.NodeLoss = NodeLossWait
	for id := range world.Nodes {
		compiled, err := nodePolicy(goal, world, id)
		if err != nil {
			t.Fatal(err)
		}
		world.Nodes[id].PolicyFingerprint = compiled.Fingerprint()
	}
	executor := NewMemoryExecutor(world)
	if err := NewEngine(executor, PlacementAgent{}, NetworkAgent{}).Run(goal, 10); err != nil {
		t.Fatal(err)
	}
	world = executor.World()
	goal.Workload.Env = []EnvVar{{Name: "CHANGED", Value: "yes"}}
	if plan, err := (RolloutAgent{}).Propose(goal, world); err != nil || len(plan.Actions) == 0 {
		t.Fatalf("an ordinary update is not made: %v", err)
	}
	for _, node := range world.Nodes {
		node.PolicyFingerprint = Unverified
	}
	if plan, err := (RolloutAgent{}).Propose(goal, world); err != nil || len(plan.Actions) != 0 {
		t.Fatalf("stopped before the node was asked again: %v %+v", err, plan.Actions)
	}
	for _, node := range world.Nodes {
		node.FirewallMissing = FirewallAbsent
	}
	plan, err := (RolloutAgent{}).Propose(goal, world)
	if unenforced := (*PolicyUnenforced)(nil); !errors.As(err, &unenforced) || len(plan.Actions) != 0 {
		t.Fatalf("the running copy would be stopped for good: %v %+v", err, plan.Actions)
	}
}

// A node of another version can accept a policy without understanding it.
func TestPolicyAnswerHasToNameThePolicy(t *testing.T) {
	world, api, _ := policyPair()
	compiled, err := nodePolicy(api, world, "alpha")
	if err != nil {
		t.Fatal(err)
	}
	action := applyPolicy(api, "alpha", compiled)
	for name, test := range map[string]struct {
		observed map[string]string
		want     bool
	}{
		"the same":    {map[string]string{"fingerprint": compiled.Fingerprint()}, true},
		"another":     {map[string]string{"fingerprint": "of an empty script"}, false},
		"none":        {nil, false},
		"no firewall": {map[string]string{"enforced": "false"}, true},
		"rehearsal":   {map[string]string{"dry_run": "true"}, true},
	} {
		err := AdmitActionEvidence(action, Evidence{Kind: EvidencePolicyApplied, Target: "alpha", Observed: test.observed})
		if (err == nil) != test.want {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// A node that cannot enforce a policy is asked once, and the goal says why it
// is not met. The workload gets no name there, and no route.
func TestPolicyNeedsAFirewallThatEnforces(t *testing.T) {
	for name, test := range map[string]struct {
		observed map[string]string
		want     string
	}{
		"no firewall": {map[string]string{"enforced": "false"}, "has no firewall"},
		"dry run":     {map[string]string{"fingerprint": "x", "dry_run": "true"}, "only rehearses"},
	} {
		t.Run(name, func(t *testing.T) {
			world, api, _ := policyPair()
			evidence := Evidence{Kind: EvidencePolicyApplied, Target: "alpha", Observed: test.observed}
			if err := projectInto(&world, evidence); err != nil {
				t.Fatal(err)
			}
			if goalAchieved(api, world) || policyEnforced(api, world) {
				t.Fatal("a policy nobody enforces counts as installed")
			}
			proposal, err := (NetworkAgent{}).Propose(api, world)
			var unenforced *PolicyUnenforced
			if !errors.As(err, &unenforced) || !strings.Contains(err.Error(), test.want) || len(proposal.Actions) != 0 {
				t.Fatalf("got %v and %d actions, want %q", err, len(proposal.Actions), test.want)
			}
			// Another goal publishes the names, and leaves this one out.
			other := Goal{ID: "web", Workload: WorkloadSpec{Name: "web", Port: 80}}
			shared := world.WithGoals([]Goal{api, other})
			names := nodeZone(other, shared, "alpha").Records
			if len(names[ServiceName("api")]) != 0 || len(names[ServiceName("web")]) != 1 {
				t.Fatalf("names beside an unenforced policy: %v", names)
			}
			if got := shared.ServiceZone("alpha"); got.Fingerprint() != nodeZone(other, shared, "alpha").Fingerprint() {
				t.Fatal("the server and the kernel disagree about the names")
			}
			world.Nodes["alpha"].FirewallMissing, world.Nodes["alpha"].PolicyFingerprint = "", Unverified
			if names := nodeZone(other, shared, "alpha").Records; len(names[ServiceName("api")]) != 1 {
				t.Fatal("a reconnect takes the name of a filtered service away")
			}
			world.Nodes["alpha"].FirewallMissing, world.Nodes["alpha"].PolicyFingerprint = "gone", ""
			// It may have a firewall once it has connected again.
			if err := projectInto(&world, Evidence{Kind: EvidenceNodeReachable, Target: "alpha"}); err != nil {
				t.Fatal(err)
			}
			if proposal, err = (NetworkAgent{}).Propose(api, world); err != nil || len(proposal.Actions) != 1 ||
				proposal.Actions[0].Kind != ActionApplyPolicy {
				t.Fatalf("after a reconnect: %v and %+v", err, proposal.Actions)
			}
		})
	}
}

// What a node had installed is not taken for granted once it has reconnected,
// and a met goal is what notices.
func TestReconnectedNodeIsSentItsNamesAgain(t *testing.T) {
	goal := recoveryGoal(1, 0)
	goal.Workload.Port = 8080
	h := newLossHarness(t, goal, lossWorld())
	if err := h.pass(t, 2*time.Minute); err != nil {
		t.Fatal(err)
	}
	published := h.world().Nodes["a"].ZoneFingerprint
	if published == "" || published == Unverified {
		t.Fatalf("node a was never sent the names: %q", published)
	}
	starts := h.fleet.starts
	h.observe(t, Evidence{Kind: EvidenceNodeReachable, Target: "a"})
	if got := h.world().Nodes["a"].ZoneFingerprint; got != Unverified {
		t.Fatalf("after a reconnect the server still believes %q is installed", got)
	}
	if !goalAchieved(goal, h.world()) {
		t.Fatal("the service itself is not affected")
	}
	if err := h.pass(t, time.Minute); err != nil {
		t.Fatal(err)
	}
	if got := h.world().Nodes["a"].ZoneFingerprint; got != published {
		t.Fatalf("the names were not sent again: %q", got)
	}
	if h.fleet.starts != starts {
		t.Fatal("sending names again restarted a service")
	}
}

// A node without a resolver is not sent names in every round.
func TestNodeWithoutResolverIsLeftAlone(t *testing.T) {
	world, api, _ := policyPair()
	if err := projectInto(&world, Evidence{Kind: EvidenceZonePublished, Target: "alpha",
		Observed: map[string]string{"served": "false"}}); err != nil {
		t.Fatal(err)
	}
	if node := world.Nodes["alpha"]; node.ZoneFingerprint != "" || !node.ResolverMissing {
		t.Fatalf("a node that serves nothing is taken to serve names: %+v", node)
	}
	if actions := staleZones(api, world); len(actions) != 0 {
		t.Fatalf("names are sent to a node without a resolver: %+v", actions)
	}
}

// A node that can reach none of the services any more is told so. Names that
// lead nowhere are worse than names that do not exist.
func TestNodeLosesNamesItCannotReach(t *testing.T) {
	world, api, _ := policyPair()
	world.Nodes["beta"] = &Node{ID: "beta", Healthy: true, ZoneFingerprint: "from-before"}
	world.Nodes["gamma"] = &Node{ID: "gamma", Healthy: true}
	world.Nodes["alpha"].ZoneFingerprint = nodeZone(api, world, "alpha").Fingerprint()
	actions := staleZones(api, world)
	if len(actions) != 1 || actions[0].Node != "beta" || len(actions[0].Zone.Records) != 0 {
		t.Fatalf("want beta emptied, got %+v", actions)
	}
	if err := validatePublishZone(api, world, actions[0]); err != nil {
		t.Fatalf("the empty zone was refused: %v", err)
	}
	world.Nodes["beta"].ZoneFingerprint = actions[0].Zone.Fingerprint()
	if actions := staleZones(api, world); len(actions) != 0 {
		t.Fatalf("sent again in every round: %+v", actions)
	}
}
