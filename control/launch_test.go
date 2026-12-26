package control

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
)

func launchGoal() Goal {
	scenario := validScenario()
	goal := scenario.Goal
	goal.Workload.LaunchSpec = LaunchSpec{
		Command: []string{"/bin/app"}, Args: []string{"serve", ""},
		Env:   []EnvVar{{Name: "LOG_LEVEL", Value: "info"}},
		Files: []ConfigFile{{Path: "/etc/app/app.yaml", Content: "port: 8080\n"}},
	}
	return goal
}

// The four fields sit directly on the workload, and anything misspelled there
// is still refused rather than dropped.
func TestLaunchFieldsSitOnTheWorkload(t *testing.T) {
	document := `{"name":"app","command":["/bin/app"],"args":["serve"],
		"env":[{"name":"LOG_LEVEL","value":"info"}],
		"files":[{"path":"/etc/app.yaml","content":"x"}]}`
	var workload WorkloadSpec
	if err := json.Unmarshal([]byte(document), &workload); err != nil {
		t.Fatal(err)
	}
	want := LaunchSpec{
		Command: []string{"/bin/app"}, Args: []string{"serve"},
		Env:   []EnvVar{{Name: "LOG_LEVEL", Value: "info"}},
		Files: []ConfigFile{{Path: "/etc/app.yaml", Content: "x"}},
	}
	if !workload.LaunchSpec.Equal(want) {
		t.Fatalf("decoded %+v", workload.LaunchSpec)
	}
	// A workload that sets none of them must read as it did before they existed,
	// or every goal already in history would look changed.
	raw, err := json.Marshal(WorkloadSpec{Name: "app"})
	if err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{"command", "args", "env", "files", "user", "launch"} {
		if strings.Contains(string(raw), `"`+field+`"`) {
			t.Errorf("a workload without launch settings still writes %q: %s", field, raw)
		}
	}
}

func TestValidateLaunch(t *testing.T) {
	env := func(name, value string) LaunchSpec {
		return LaunchSpec{Env: []EnvVar{{Name: name, Value: value}}}
	}
	file := func(path, content string) LaunchSpec {
		return LaunchSpec{Files: []ConfigFile{{Path: path, Content: content}}}
	}
	many := make([]EnvVar, maxLaunchEntries+1)
	for i := range many {
		many[i] = EnvVar{Name: fmt.Sprintf("V%d", i)}
	}
	for _, test := range []struct {
		name   string
		spec   LaunchSpec
		denied string
	}{
		{"nothing", LaunchSpec{}, ""},
		{"an empty argument", LaunchSpec{Args: []string{""}}, ""},
		{"a described credential", env("TOKEN_TTL", "5m"), ""},
		{"a path to a credential", env("DB_PASSWORD_FILE", "/run/db"), ""},
		{"a public key", env("ANALYTICS_KEY", "pk_1"), ""},
		{"a cleared credential", env("API_TOKEN", ""), ""},
		{"a url without a password", env("API_URL", "https://user@api.example:8443/a:b@c"), ""},
		{"a url with a port", env("API_URL", "http://api.example:80/x"), ""},

		{"a user", LaunchSpec{User: "999"}, ""},
		{"a user and a group", LaunchSpec{User: "10001:0"}, ""},

		{"an empty command", LaunchSpec{Command: []string{""}}, "name a program"},
		{"a user by name", LaunchSpec{User: "postgres"}, "user id"},
		{"a group by name", LaunchSpec{User: "999:postgres"}, "user id"},
		{"a user with a leading zero", LaunchSpec{User: "010"}, "user id"},
		{"a user that is no user", LaunchSpec{User: "4294967295"}, "user id"},
		{"a NUL in an argument", LaunchSpec{Args: []string{"a\x00b"}}, "NUL"},
		{"an env name with a dash", env("LOG-LEVEL", "x"), "letters, digits"},
		{"an env name with an equals sign", env("A=B", "x"), "letters, digits"},
		{"an empty env name", env("", "x"), "letters, digits"},
		{"a repeated env name", LaunchSpec{Env: []EnvVar{{Name: "A"}, {Name: "A"}}}, "set twice"},
		{"too many variables", LaunchSpec{Env: many}, "more than"},
		{"a password", env("DB_PASSWORD", "x"), "looks like a credential"},
		{"a lower-case token", env("github_token", "x"), "looks like a credential"},
		{"a bare secret", env("SECRET", "x"), "looks like a credential"},
		{"a database url", env("DATABASE_URL", "postgres://app:hunter2@db/app"), "URL with a password"},
		{"a url in an argument", LaunchSpec{Args: []string{"--db=postgres://:hunter2@db"}}, "URL with a password"},
		{"a private key in a file", file("/etc/k", "-----BEGIN EC PRIVATE KEY-----"), "private key"},
		{"a relative file", file("etc/app.yaml", ""), "absolute and clean"},
		{"a file that climbs", file("/etc/../app.yaml", ""), "absolute and clean"},
		{"the root", file("/", ""), "absolute and clean"},
		{"a kernel path", file("/proc/sys/x", ""), "reserved"},
		{"the resolver", file("/etc/resolv.conf", ""), "written by the node"},
		{"too much", file("/etc/a", strings.Repeat("a", maxLaunchBytes)), "together"},
	} {
		err := validateLaunch(test.spec)
		switch {
		case test.denied == "" && err != nil:
			t.Errorf("%s: refused: %v", test.name, err)
		case test.denied != "" && (err == nil || !strings.Contains(err.Error(), test.denied)):
			t.Errorf("%s: want a denial about %q, got %v", test.name, test.denied, err)
		case err != nil && strings.Contains(err.Error(), "hunter2"):
			t.Errorf("%s: the denial repeats the credential: %v", test.name, err)
		}
	}
}

func TestMountPathsAreUniqueAcrossKinds(t *testing.T) {
	workload := WorkloadSpec{
		Volumes:    []VolumeRef{{Name: "data", MountPath: "/data"}},
		Secrets:    []SecretRef{{Name: "token", Version: "v1", MountPath: "/run/token"}},
		LaunchSpec: LaunchSpec{Files: []ConfigFile{{Path: "/data/app.yaml"}}},
	}
	if err := validateMountPaths(workload); err != nil {
		t.Fatalf("a file inside a volume was refused: %v", err)
	}
	for _, path := range []string{"/data", "/run/token"} {
		workload.Files[0].Path = path
		if err := validateMountPaths(workload); err == nil {
			t.Errorf("a file at %q hid another mount", path)
		}
	}
	workload.Files = nil
	workload.Secrets[0].MountPath = "/data/"
	if err := validateMountPaths(workload); err == nil {
		t.Error("a secret hid a volume")
	}
}

// The goal reaches the node exactly as accepted, and the world remembers which
// settings an allocation was created with.
func TestPlacementCarriesLaunchAndPort(t *testing.T) {
	goal, world := launchGoal(), validScenario().World
	world.normalize()
	proposal, err := PlacementAgent{}.Propose(goal, world)
	if err != nil {
		t.Fatal(err)
	}
	kernel := Kernel{Policy: DefaultPolicy()}
	if err := kernel.Authorize(PlacementAgent{}.Descriptor(), goal, world, proposal); err != nil {
		t.Fatal(err)
	}
	executor := NewMemoryExecutor(world)
	created := false
	for _, action := range proposal.Actions {
		if action.Kind == ActionCreateAllocation {
			created = true
			if action.Port != goal.Workload.Port || action.Launch == nil ||
				!action.Launch.Equal(goal.Workload.LaunchSpec) {
				t.Fatalf("the create action lost the launch settings: %+v", action)
			}
			// Editing the goal afterwards must not reach an action.
			goal.Workload.Env[0].Value = "debug"
			if action.Launch.Env[0].Value != "info" {
				t.Fatal("the action shares memory with the goal")
			}
			goal.Workload.Env[0].Value = "info"
		}
		evidence, err := executor.Execute(action)
		if err != nil {
			t.Fatal(err)
		}
		if err := executor.Project(evidence); err != nil {
			t.Fatal(err)
		}
	}
	if !created {
		t.Fatal("nothing was created")
	}
	for id, allocation := range executor.World().Allocations {
		if allocation.Launch != goal.Workload.LaunchSpec.Fingerprint() || allocation.Port != goal.Workload.Port {
			t.Errorf("%s recorded port %d and launch %q", id, allocation.Port, allocation.Launch)
		}
	}
}

func TestKernelRefusesAlteredLaunchOrPort(t *testing.T) {
	goal, world := launchGoal(), validScenario().World
	world.normalize()
	proposal, err := PlacementAgent{}.Propose(goal, world)
	if err != nil {
		t.Fatal(err)
	}
	for name, alter := range map[string]func(*Action){
		"no launch":         func(a *Action) { a.Launch = nil },
		"another command":   func(a *Action) { a.Launch.Command = []string{"/bin/sh"} },
		"another argument":  func(a *Action) { a.Launch.Args = append(a.Launch.Args, "--debug") },
		"an added variable": func(a *Action) { a.Launch.Env = append(a.Launch.Env, EnvVar{Name: "LD_PRELOAD", Value: "/x"}) },
		"a changed file":    func(a *Action) { a.Launch.Files[0].Content = "port: 1\n" },
		"another port":      func(a *Action) { a.Port++ },
		"no port":           func(a *Action) { a.Port = 0 },
	} {
		altered := proposal
		altered.Actions = append([]Action(nil), proposal.Actions...)
		for i := range altered.Actions {
			if altered.Actions[i].Kind != ActionCreateAllocation {
				continue
			}
			launch := altered.Actions[i].Launch.Clone()
			altered.Actions[i].Launch = &launch
			alter(&altered.Actions[i])
		}
		err := (Kernel{Policy: DefaultPolicy()}).Authorize(PlacementAgent{}.Descriptor(), goal, world, altered)
		if err == nil || !strings.Contains(err.Error(), "goal") {
			t.Errorf("%s: want a refusal, got %v", name, err)
		}
	}
	// A goal that changes nothing about its image accepts no launch settings.
	plain := validScenario().Goal
	proposal.GoalID = plain.ID
	if err := (Kernel{Policy: DefaultPolicy()}).Authorize(PlacementAgent{}.Descriptor(), plain, world, proposal); err == nil {
		t.Error("launch settings the goal never named were authorized")
	}
}

// A changed setting is a change of the workload: what runs with the old one no
// longer satisfies the goal and is replaced like an old image is.
func TestChangedLaunchIsDrift(t *testing.T) {
	for name, change := range map[string]func(*Goal){
		"env":     func(g *Goal) { g.Workload.Env = []EnvVar{{Name: "LOG_LEVEL", Value: "debug"}} },
		"command": func(g *Goal) { g.Workload.Command = nil },
		"files":   func(g *Goal) { g.Workload.Files = nil },
		"port":    func(g *Goal) { g.Workload.Port++; g.Route = nil },
	} {
		goal, world := launchGoal(), validScenario().World
		goal.Workload.Replicas, goal.Route, goal.Constraints = 1, nil, Constraints{}
		world.normalize()
		executor := NewMemoryExecutor(world)
		engine := NewEngine(executor, RolloutAgent{}, PlacementAgent{})
		if err := engine.Run(goal, 10); err != nil {
			t.Fatal(err)
		}
		if drifted := driftedAllocations(goal, executor.World()); len(drifted) != 0 {
			t.Fatalf("%s: a fresh allocation already counts as drifted: %+v", name, drifted[0])
		}
		change(&goal)
		if goalAchieved(goal, executor.World()) {
			t.Errorf("%s: the old allocation satisfies the changed goal", name)
		}
		if err := engine.Run(goal, 10); err != nil {
			t.Errorf("%s: the change was never applied: %v", name, err)
			continue
		}
		for id, allocation := range executor.World().Allocations {
			if !allocation.runs(goal.Workload) {
				t.Errorf("%s: %s still runs the old settings", name, id)
			}
		}
	}
}

func TestLaunchCloneAndFingerprint(t *testing.T) {
	spec := launchGoal().Workload.LaunchSpec
	clone := spec.Clone()
	if !reflect.DeepEqual(spec, clone) || spec.Fingerprint() != clone.Fingerprint() {
		t.Fatal("a clone differs from its original")
	}
	clone.Args[0] = "migrate"
	if spec.Args[0] == "migrate" || spec.Fingerprint() == clone.Fingerprint() {
		t.Fatal("a clone shares memory, or its change left the fingerprint alone")
	}
	if (LaunchSpec{Env: []EnvVar{}}).Fingerprint() != "" {
		t.Fatal("an empty list counts as a setting")
	}
	who := LaunchSpec{User: "999"}
	if who.IsZero() || who.Equal(LaunchSpec{}) || who.Clone().User != "999" || who.Fingerprint() == "" || who.action() == nil {
		t.Fatal("another user is not a setting")
	}
	// The same words in another place start another process.
	if (LaunchSpec{Command: []string{"a"}}).Fingerprint() == (LaunchSpec{Args: []string{"a"}}).Fingerprint() {
		t.Fatal("command and args are indistinguishable")
	}
}
