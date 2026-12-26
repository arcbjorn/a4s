package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestExampleGoalsWithContainers(t *testing.T) {
	for _, name := range []string{"containers.json", "postgres.json"} {
		mustRun(t, "validate", "--file", example(name))
		mustRun(t, "simulate", "--file", example(name))
	}
}

func TestPolicyFiles(t *testing.T) {
	policy, err := loadWorkloadPolicy(example("workload-policy.json"))
	if err != nil || len(policy.Grants) != 3 {
		t.Fatalf("%+v, %v", policy, err)
	}
	if policy, err := loadWorkloadPolicy(""); policy != nil || err != nil {
		t.Fatalf("no file: %+v, %v", policy, err)
	}
	dir := t.TempDir()
	for name, content := range map[string]string{
		"misspelled": `{"grants":[{"goal":"a","workload":"a","roott":true}]}`,
		"cut off":    `{"grants":[`,
		"two":        `{"grants":[]} {"grants":[]}`,
		"dangerous":  `{"grants":[{"goal":"a","workload":"a","capabilities":["SYS_ADMIN"]}]}`,
	} {
		path := writeFile(t, filepath.Join(dir, "policy.json"), content)
		if _, err := loadWorkloadPolicy(path); err == nil {
			t.Errorf("a file that is %s was read", name)
		}
	}
	path := writeFile(t, filepath.Join(dir, "ceiling.json"), `{"root":true,"host_paths":[{"path":"/etc"}]}`)
	if ceiling, err := loadCeiling(path); err != nil || !ceiling.Root || len(ceiling.HostPaths) != 1 {
		t.Fatalf("%+v, %v", ceiling, err)
	}
	path = writeFile(t, filepath.Join(dir, "ceiling.json"), `{"host_paths":[{"path":"/var/lib/a4s"}]}`)
	if _, err := loadCeiling(path); err == nil {
		t.Fatal("a node offers its own files to containers")
	}
}

// A dry run judges by what the server would: its grants, and the approvals in its log, which
// are for one version of the goal.
func TestPlanKnowsWhatTheServerKnows(t *testing.T) {
	dir := t.TempDir()
	raw, err := os.ReadFile(example("containers.json"))
	if err != nil {
		t.Fatal(err)
	}
	asking := strings.Replace(string(raw), `"args": ["api"],`, `"args": ["api"], "add_capabilities": ["NET_BIND_SERVICE"],`, 1)
	goal := writeFile(t, filepath.Join(dir, "goal.json"), asking)
	if stdout := mustRun(t, "plan", "--file", goal); !strings.Contains(stdout, "is not granted") {
		t.Fatalf("without the grant: %s", stdout)
	}
	policy := writeFile(t, filepath.Join(dir, "policy.json"),
		`{"grants":[{"goal":"app","workload":"app","capabilities":["NET_BIND_SERVICE"]}]}`)
	if stdout := mustRun(t, "plan", "--file", goal, "--workload-policy", policy); strings.Contains(stdout, "is not granted") {
		t.Fatalf("with it: %s", stdout)
	}
	mustRun(t, "simulate", "--file", goal, "--workload-policy", policy)
}

// Another content under a version that is in use would reach a copy at its next start, and
// nothing would say so.
func TestSealedVersionIsNotReplaced(t *testing.T) {
	dir := t.TempDir()
	key := generatedKey(t, "node")
	material := writeFile(t, filepath.Join(dir, "material"), "one")
	args := []string{"seal", "--secret", "db", "--version", "v1", "--node", "base", "--node-key", key + ".pub", "--in", material, "--out", dir}
	mustRun(t, args...)
	writeFile(t, material, "two")
	if _, _, err := runCLI(t, args...); err == nil || !strings.Contains(err.Error(), "sealed already") {
		t.Fatalf("got %v", err)
	}
}
