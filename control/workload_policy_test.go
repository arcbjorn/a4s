package control

import (
	"strings"
	"testing"
)

func TestWorkloadPolicyGrantsByName(t *testing.T) {
	asks := map[string]struct {
		change func(*WorkloadSpec)
		grant  WorkloadGrant
		denied string
	}{
		"root": {func(w *WorkloadSpec) { w.Containers[0].User.UID = intPointer(0) },
			WorkloadGrant{Root: true}, "runs as root"},
		"root in a step": {func(w *WorkloadSpec) { w.Init[1].User.UID = intPointer(0) },
			WorkloadGrant{Root: true}, "runs as root"},
		"a capability": {func(w *WorkloadSpec) { w.Containers[0].AddCapabilities = []string{"NET_BIND_SERVICE"} },
			WorkloadGrant{Capabilities: []string{"NET_BIND_SERVICE"}}, "adds capability NET_BIND_SERVICE"},
		"reading a directory": {func(w *WorkloadSpec) { w.HostPaths = []HostPath{{Name: "h", Path: "/srv/app/x"}} },
			WorkloadGrant{HostPaths: []HostPathGrant{{Path: "/srv/app"}}}, `reads "/srv/app/x"`},
		"writing to one": {func(w *WorkloadSpec) { w.HostPaths = []HostPath{{Name: "h", Path: "/srv/app", Write: true}} },
			WorkloadGrant{HostPaths: []HostPathGrant{{Path: "/srv/app", Write: true}}}, `writes to "/srv/app"`},
	}
	for name, test := range asks {
		goal := groupScenario(t).Goal
		test.change(&goal.Workload)
		if err := (*WorkloadPolicy)(nil).Check(goal); err == nil || !strings.Contains(err.Error(), test.denied) {
			t.Errorf("%s without a grant: %v", name, err)
		}
		test.grant.Goal, test.grant.Workload = goal.ID, goal.Workload.Name
		if err := (&WorkloadPolicy{Grants: []WorkloadGrant{test.grant}}).Check(goal); err != nil {
			t.Errorf("%s with its grant: %v", name, err)
		}
		test.grant.Workload = "other"
		if err := (&WorkloadPolicy{Grants: []WorkloadGrant{test.grant}}).Check(goal); err == nil {
			t.Errorf("%s with the grant of another workload is allowed", name)
		}
	}
}

func TestHostPathGrantEndsAtTheDirectory(t *testing.T) {
	granted := []HostPathGrant{{Path: "/srv/app"}}
	for wanted, allowed := range map[string]bool{"/srv/app": true, "/srv/app/a": true, "/srv/application": false, "/srv": false} {
		if AllowsHostPath(granted, wanted, false) != allowed {
			t.Errorf("%s: want %t", wanted, allowed)
		}
	}
	if AllowsHostPath(granted, "/srv/app", true) {
		t.Error("a directory that may be read may be written to")
	}
}

// Whoever has a directory has everything in it.
func TestPathsAroundWhatIsReserved(t *testing.T) {
	for name, allowed := range map[string]bool{
		"/srv/data": true, "/etc": true, "/var/lib/a4s-backup": true,
		"/run": false, "/var": false, "/var/lib": false, "/var/lib/a4s": false, "/var/lib/a4s/secrets": false,
		"/run/containerd/containerd.sock": false, "/proc/1": false,
	} {
		if err := ValidateHostPath(name); (err == nil) != allowed {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestWorkloadPolicyIsChecked(t *testing.T) {
	for name, policy := range map[string]WorkloadPolicy{
		"no names":               {Grants: []WorkloadGrant{{}}},
		"one workload twice":     {Grants: []WorkloadGrant{{Goal: "a", Workload: "a"}, {Goal: "a", Workload: "a"}}},
		"a dangerous capability": {Grants: []WorkloadGrant{{Goal: "a", Workload: "a", Capabilities: []string{"SYS_ADMIN"}}}},
		"the root directory":     {Grants: []WorkloadGrant{{Goal: "a", Workload: "a", HostPaths: []HostPathGrant{{Path: "/"}}}}},
	} {
		if policy.Validate() == nil {
			t.Errorf("%s is accepted", name)
		}
	}
}

// The kernel looks again for every copy: the file can have changed since the goal was
// accepted.
func TestKernelChecksTheGrant(t *testing.T) {
	scenario := groupScenario(t)
	scenario.Goal.Workload.Containers[0].User.UID = intPointer(0)
	if err := scenario.NormalizeAndValidate(); err != nil {
		t.Fatal(err)
	}
	proposal, err := (PlacementAgent{}).Propose(scenario.Goal.Effective(), scenario.World)
	if err != nil {
		t.Fatal(err)
	}
	policy := DefaultPolicy()
	if err := (Kernel{Policy: policy}).Authorize((PlacementAgent{}).Descriptor(), scenario.Goal, scenario.World, proposal); err == nil ||
		!strings.Contains(err.Error(), "runs as root") {
		t.Fatalf("got %v", err)
	}
	policy.Workloads = &WorkloadPolicy{Grants: []WorkloadGrant{{Goal: "app", Workload: "app", Root: true}}}
	if err := (Kernel{Policy: policy}).Authorize((PlacementAgent{}).Descriptor(), scenario.Goal, scenario.World, proposal); err != nil {
		t.Fatal(err)
	}
}

// Replacing a copy destroys no data, and an operator can say so for good. Ending the
// workload is another question.
func TestReplacingWithoutAnApprovalEachTime(t *testing.T) {
	goal := groupScenario(t).Goal.Effective()
	copied := &Allocation{ID: "app-0", Workload: "app", Stateful: true}
	policy := DefaultPolicy()
	if err := checkMayDelete(goal, World{}.WithPolicy(policy), copied); err == nil {
		t.Fatal("a copy with data is deleted without an approval or a grant")
	}
	policy.Workloads = &WorkloadPolicy{Grants: []WorkloadGrant{{Goal: "app", Workload: "app", ReplaceStateful: true}}}
	if err := checkMayDelete(goal, World{}.WithPolicy(policy), copied); err != nil {
		t.Fatal(err)
	}
	if err := checkMayDelete(goal.Leaving(), World{}.WithPolicy(policy), copied); err == nil {
		t.Fatal("the end of the workload needs no approval")
	}
}
