package control

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

// exampleScenario reads one of the committed examples, which are what a reader copies.
func exampleScenario(t *testing.T, name string) Scenario {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "examples", name))
	if err != nil {
		t.Fatal(err)
	}
	var scenario Scenario
	if err := json.Unmarshal(raw, &scenario); err != nil {
		t.Fatal(err)
	}
	return scenario
}

func groupScenario(t *testing.T) Scenario { return exampleScenario(t, "containers.json") }

func TestContainerExamplesConverge(t *testing.T) {
	for _, name := range []string{"containers.json", "postgres.json"} {
		t.Run(name, func(t *testing.T) {
			scenario := exampleScenario(t, name)
			if err := scenario.NormalizeAndValidate(); err != nil {
				t.Fatal(err)
			}
			engine := NewEngine(NewMemoryExecutor(scenario.World), RemediationAgent{}, RolloutAgent{}, PlacementAgent{}, NetworkAgent{})
			if err := engine.Run(scenario.Goal, 12); err != nil {
				t.Fatal(err)
			}
			world := engine.World.World()
			copied := world.Allocations[AllocationID(scenario.Goal.Workload.Name, 0)]
			if copied == nil || copied.Phase != AllocationRunning || copied.UID == "" || copied.Digest != scenario.Goal.Workload.Digest() {
				t.Fatalf("the copy is %+v", copied)
			}
			if used := world.Nodes["main"].Used; used != scenario.Goal.Effective().Workload.Resources {
				t.Fatalf("the node accounts for %+v", used)
			}
		})
	}
}

// A goal in the short form must be encoded as it always was, or every goal in history
// would look changed.
func TestShortFormWritesNothingNew(t *testing.T) {
	raw, err := json.Marshal(validScenario().Goal)
	if err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{"containers", "init", "configs", "scratch", "host_paths", "dns",
		"termination_seconds", "replace", "format", "owner", "readers", "generation"} {
		if strings.Contains(string(raw), `"`+field+`"`) {
			t.Errorf("a goal in the short form writes %q: %s", field, raw)
		}
	}
}

func TestEffectiveIsNotStored(t *testing.T) {
	scenario := groupScenario(t)
	before, _ := json.Marshal(scenario.Goal)
	effective := scenario.Goal.Effective()
	if effective.Workload.Port != 8080 || effective.Workload.Image == "" ||
		effective.Workload.Resources != (Resources{CPUMillis: 400, MemoryMB: 1024}) {
		t.Fatalf("effective workload %+v", effective.Workload)
	}
	if err := scenario.NormalizeAndValidate(); err != nil {
		t.Fatal(err)
	}
	if after, _ := json.Marshal(scenario.Goal); string(after) != string(before) {
		t.Fatalf("validation changed the document:\n%s\n%s", before, after)
	}
	if again := effective.Effective(); !again.Equal(effective) {
		t.Fatal("filling it in twice gives something else")
	}
}

// The steps are over before the containers start, so the larger of the two is charged.
func TestChargeIsTheLargerOfStepsAndContainers(t *testing.T) {
	workload := groupScenario(t).Goal.Workload
	workload.Init[0].Requests = Resources{CPUMillis: 3000, MemoryMB: 10}
	if got := workload.effective().Resources; got != (Resources{CPUMillis: 3000, MemoryMB: 1024}) {
		t.Fatalf("charged %+v", got)
	}
}

func intPointer(value int) *int { return &value }

func TestValidateContainers(t *testing.T) {
	digest := "@sha256:" + strings.Repeat("1", 64)
	tests := map[string]struct {
		change func(*WorkloadSpec)
		denied string
	}{
		"as it is": {func(*WorkloadSpec) {}, ""},

		// One form or the other.
		"image beside the containers":     {func(w *WorkloadSpec) { w.Image = "x" + digest }, "and not beside them"},
		"port beside the containers":      {func(w *WorkloadSpec) { w.Port = 80 }, "and not beside them"},
		"resources beside the containers": {func(w *WorkloadSpec) { w.Resources.MemoryMB = 1 }, "and not beside them"},
		"env beside the containers":       {func(w *WorkloadSpec) { w.LaunchSpec.Env = []EnvVar{{Name: "A", Value: "b"}} }, "and not beside them"},

		// Fields that nothing carries out.
		"startup":  {func(w *WorkloadSpec) { w.Containers[0].Startup = &ProbeSpec{Kind: ProbeTCP} }, "startup is not supported yet"},
		"live":     {func(w *WorkloadSpec) { w.Containers[1].Live = &ProbeSpec{Kind: ProbeProcess} }, "live is not supported yet"},
		"pre stop": {func(w *WorkloadSpec) { w.Containers[0].PreStopSeconds = 5 }, "pre_stop_seconds is not supported yet"},
		"period":   {func(w *WorkloadSpec) { w.Containers[0].Ready.PeriodSeconds = 5 }, "ready.period_seconds is not supported yet"},
		"dns":      {func(w *WorkloadSpec) { w.DNS = &DNSConfig{Servers: []string{"192.0.2.1"}} }, "dns.servers is not supported yet"},
		"schedule": {func(w *WorkloadSpec) { w.Schedule = &Schedule{Cron: "0 1 * * *"} }, "schedule is not supported yet"},
		"runtime":  {func(w *WorkloadSpec) { w.Runtime = &AgentRuntime{} }, "runtime is not supported yet"},
		"a step for every change with two replicas": {func(w *WorkloadSpec) { w.Replicas = 2 }, "init.run is not supported yet"},

		// Names.
		"two of one name":         {func(w *WorkloadSpec) { w.Containers[1].Name = "migrate" }, `are called "migrate"`},
		"a name with a dot":       {func(w *WorkloadSpec) { w.Containers[0].Name = "a.b" }, "container name"},
		"a name that is too long": {func(w *WorkloadSpec) { w.Containers[0].Name = strings.Repeat("a", 75) }, "too long"},
		"nine containers": {func(w *WorkloadSpec) {
			for len(w.Containers) < 9 {
				extra := w.Containers[1]
				extra.Name = "worker" + strings.Repeat("x", len(w.Containers))
				w.Containers = append(w.Containers, extra)
			}
		}, "at most 8 containers"},

		// What runs, and as whom.
		"a tag":                 {func(w *WorkloadSpec) { w.Init[0].Image = "app:latest" }, "pinned by sha256 digest"},
		"no user":               {func(w *WorkloadSpec) { w.Containers[0].User = nil }, "user must name a uid and a gid"},
		"a user without group":  {func(w *WorkloadSpec) { w.Containers[0].User = &ContainerUser{UID: intPointer(1)} }, "user must name a uid and a gid"},
		"a negative user":       {func(w *WorkloadSpec) { w.Containers[0].User.UID = intPointer(-1) }, "must be between 0"},
		"an unknown capability": {func(w *WorkloadSpec) { w.Containers[0].AddCapabilities = []string{"SYS_ADMIN"} }, "cannot be added"},
		"a relative workdir":    {func(w *WorkloadSpec) { w.Containers[0].WorkDir = "app" }, "must be absolute and clean"},
		"a signal that kills":   {func(w *WorkloadSpec) { w.Containers[0].StopSignal = "KILL" }, "stop_signal"},
		"no requests":           {func(w *WorkloadSpec) { w.Containers[0].Requests = Resources{} }, "requests must name"},
		"limits below requests": {func(w *WorkloadSpec) {
			w.Containers[0].Limits = Resources{CPUMillis: 5000, MemoryMB: 1}
		}, "limits must be at least"},
		"a minute too long to end": {func(w *WorkloadSpec) { w.TerminationSeconds = 170 }, "termination_seconds"},

		// Variables.
		"a value and a secret": {func(w *WorkloadSpec) { w.Containers[0].Env[0].Value = "x" }, "either a value, or a secret"},
		"neither":              {func(w *WorkloadSpec) { w.Containers[0].Env[0].Secret = nil }, "either a value, or a secret"},
		"a password as a value": {func(w *WorkloadSpec) {
			w.Containers[0].Env = append(w.Containers[0].Env, ContainerEnv{Name: "DB_PASSWORD", Value: "hunter2"})
		}, "looks like a credential"},
		"a secret nobody declared": {func(w *WorkloadSpec) { w.Containers[0].Env[0].Secret.Name = "other" }, "is not among the secrets"},
		"a map without a key":      {func(w *WorkloadSpec) { w.Containers[0].Env[0].Secret.Key = "" }, "a key has to name one"},
		"a key of one value":       {func(w *WorkloadSpec) { w.Secrets[0].Format = SecretRaw }, "there is no key"},
		"an encrypted file as one value": {func(w *WorkloadSpec) {
			w.Secrets[0].Version, w.Secrets[0].Format = "sha256:"+strings.Repeat("a", 64), ""
		}, `its format is "map"`},

		// Mounts.
		"two sources":         {func(w *WorkloadSpec) { w.Containers[0].Mounts[0].Config = "app-config" }, "must name exactly one"},
		"no source":           {func(w *WorkloadSpec) { w.Containers[0].Mounts[0].Volume = "" }, "must name exactly one"},
		"one path twice":      {func(w *WorkloadSpec) { w.Containers[0].Mounts[1].Path = "/data" }, "share path"},
		"over /proc":          {func(w *WorkloadSpec) { w.Containers[0].Mounts[1].Path = "/proc/x" }, "reserved for the kernel"},
		"over a4s":            {func(w *WorkloadSpec) { w.Containers[0].Mounts[1].Path = "/.a4s/start" }, "belongs to a4s"},
		"with dots":           {func(w *WorkloadSpec) { w.Containers[0].Mounts[1].Path = "/etc/../x" }, "must be absolute and clean"},
		"a volume nobody has": {func(w *WorkloadSpec) { w.Containers[0].Mounts[0].Volume = "other" }, "is not among the volumes"},
		"one scratch for two": {func(w *WorkloadSpec) {
			w.Containers[1].Mounts = append(w.Containers[1].Mounts, ContainerMount{Scratch: "tmp", Path: "/tmp"})
		}, "belongs to \"api\" already"},
		"a config nobody mounts":    {func(w *WorkloadSpec) { w.Configs = append(w.Configs, Config{Name: "b", Content: "x"}) }, "is used by no container"},
		"a host path of a4s":        {func(w *WorkloadSpec) { w.HostPaths = []HostPath{{Name: "h", Path: "/var/lib/a4s/secrets"}} }, "belongs to the kernel or to a4s"},
		"a host path with dots":     {func(w *WorkloadSpec) { w.HostPaths = []HostPath{{Name: "h", Path: "/etc/../root"}} }, "absolute and clean"},
		"a private key in a config": {func(w *WorkloadSpec) { w.Configs[0].Content = "-----BEGIN PRIVATE KEY-----" }, "private key"},

		// Steps and probes.
		"attempts that may not be made":   {func(w *WorkloadSpec) { w.Init[1].MaxAttempts = 3 }, "max_attempts is for a step"},
		"a step with a port":              {func(w *WorkloadSpec) { w.Init[0].Ports = []ContainerPort{{Port: 1}} }, "no ports and no probe"},
		"a command as a probe":            {func(w *WorkloadSpec) { w.Containers[0].Ready.Kind = "script" }, "kind must be"},
		"a probe of no port":              {func(w *WorkloadSpec) { w.Containers[0].Ready.Port = "admin" }, `no port "admin"`},
		"a probe of the second container": {func(w *WorkloadSpec) { w.Containers[1].Ready = &ProbeSpec{Kind: ProbeProcess} }, "ready is for the first container"},
		"one port twice":                  {func(w *WorkloadSpec) { w.Containers[1].Ports = []ContainerPort{{Port: 8080}} }, "both listen on port 8080"},

		// Volumes and updates.
		"a mode that is no number": {func(w *WorkloadSpec) { w.Volumes[0].Owner.Mode = "rwx" }, "in octal"},
		"two readers of one name":  {func(w *WorkloadSpec) { w.Volumes[0].Readers = []string{"a", "a"} }, "named once"},
		"start first with data":    {func(w *WorkloadSpec) { w.Replace = ReplaceStartFirst }, "only one copy at a time"},
		"updates by itself":        {nil, ""},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			scenario := groupScenario(t)
			if test.change != nil {
				test.change(&scenario.Goal.Workload)
			} else {
				scenario.Goal.Workload.Volumes, scenario.Goal.Workload.Stateful = nil, false
				scenario.Goal.Workload.Init = nil
				for i := range scenario.Goal.Workload.Containers {
					scenario.Goal.Workload.Containers[i].Mounts = nil
				}
				scenario.Goal.Workload.Configs, scenario.Goal.Workload.Scratch = nil, nil
				scenario.Goal.Update = &ImageUpdate{Tag: "latest"}
			}
			err := scenario.NormalizeAndValidate()
			if test.denied == "" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), test.denied) {
				t.Fatalf("got %v, want a refusal with %q", err, test.denied)
			}
		})
	}
}

func TestRouteNeedsAPort(t *testing.T) {
	scenario := groupScenario(t)
	scenario.Goal.Route = &RouteSpec{Host: "app.example.com", Port: 443, Exposure: "tailnet"}
	if err := scenario.NormalizeAndValidate(); err != nil {
		t.Fatal(err)
	}
	scenario.Goal.Workload.Containers[0].Ports, scenario.Goal.Workload.Containers[0].Ready = nil, nil
	if err := scenario.NormalizeAndValidate(); err == nil || !strings.Contains(err.Error(), "a route leads to the first port") {
		t.Fatalf("got %v", err)
	}
}

// What only the long form carries out must not be accepted in silence in the short one.
func TestShortFormRefusesFieldsOfTheLongOne(t *testing.T) {
	for name, change := range map[string]func(*WorkloadSpec){
		"termination": func(w *WorkloadSpec) { w.TerminationSeconds = 5 },
		"init":        func(w *WorkloadSpec) { w.Init = []InitStep{{}} },
		"host paths":  func(w *WorkloadSpec) { w.HostPaths = []HostPath{{Name: "h", Path: "/etc"}} },
		"format": func(w *WorkloadSpec) {
			w.Secrets = []SecretRef{{Name: "a", Version: "1", MountPath: "/a", Format: SecretMap}}
		},
	} {
		scenario := validScenario()
		change(&scenario.Goal.Workload)
		if err := scenario.NormalizeAndValidate(); err == nil || !strings.Contains(err.Error(), "for a workload with containers") {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// Every field of a container either changes what a running copy is, or has a reason not to.
// One that is added later fails here until somebody decides.
func TestEveryContainerChangeIsNoticed(t *testing.T) {
	silent := map[string]bool{"Attestation": true, "RollbackAttestation": true}
	base := groupScenario(t).Goal.Workload
	digest := base.Digest()
	fields := reflect.TypeFor[WorkloadContainer]()
	for i := range fields.NumField() {
		field := fields.Field(i)
		changed := groupScenario(t).Goal.Workload
		value := reflect.ValueOf(&changed.Containers[0]).Elem().Field(i)
		switch value.Kind() {
		case reflect.String:
			value.SetString(value.String() + "x")
		case reflect.Int:
			value.SetInt(value.Int() + 1)
		case reflect.Bool:
			value.SetBool(!value.Bool())
		case reflect.Pointer:
			if value.IsNil() {
				value.Set(reflect.New(value.Type().Elem()))
			} else {
				value.Set(reflect.Zero(value.Type()))
			}
		case reflect.Slice:
			value.Set(reflect.Append(value, reflect.Zero(value.Type().Elem())))
		case reflect.Struct:
			value.Set(reflect.ValueOf(Resources{CPUMillis: 7, MemoryMB: 7}))
		default:
			t.Fatalf("decide how to change %s", field.Name)
		}
		if noticed := changed.Digest() != digest; noticed == silent[field.Name] {
			t.Errorf("a change of %s: noticed is %t", field.Name, noticed)
		}
	}
	for name, change := range map[string]func(*WorkloadSpec){
		"secret version": func(w *WorkloadSpec) { w.Secrets[0].Version = "v8" },
		"config":         func(w *WorkloadSpec) { w.Configs[0].Content = "log_level: debug\n" },
		"step":           func(w *WorkloadSpec) { w.Init[1].TimeoutSeconds = 5 },
		"scratch":        func(w *WorkloadSpec) { w.Scratch[0].SizeMB = 65 },
		"termination":    func(w *WorkloadSpec) { w.TerminationSeconds = 31 },
	} {
		changed := groupScenario(t).Goal.Workload
		if change(&changed); changed.Digest() == digest {
			t.Errorf("a change of the %s is not noticed", name)
		}
	}
	for name, change := range map[string]func(*WorkloadSpec){
		"who may read a volume":       func(w *WorkloadSpec) { w.Volumes[0].Readers = nil },
		"who a volume is made for":    func(w *WorkloadSpec) { w.Volumes[0].Owner.UID = 5 },
		"how the copies are replaced": func(w *WorkloadSpec) { w.Replace = ReplaceStopFirst },
	} {
		changed := groupScenario(t).Goal.Workload
		if change(&changed); changed.Digest() != digest {
			t.Errorf("a change of %s replaces the copies", name)
		}
	}
}

// A new password is no reason to migrate again, and a new migration is one for a new backup.
func TestInitDigestFollowsTheStepsOnly(t *testing.T) {
	base := groupScenario(t).Goal.Workload
	rotated := groupScenario(t).Goal.Workload
	rotated.Secrets[0].Version = "v8"
	if rotated.initDigest() != base.initDigest() {
		t.Error("a new version of a secret makes the steps new")
	}
	migrated := groupScenario(t).Goal.Workload
	migrated.Init[1].Command = []string{"/app/migrate", "--to", "5"}
	if migrated.initDigest() == base.initDigest() {
		t.Error("another migration leaves the steps as they were")
	}
}

func TestKernelComparesContainersWithTheGoal(t *testing.T) {
	for name, change := range map[string]func(*Action){
		"another command":    func(a *Action) { a.Group.Containers[0].Command = []string{"/bin/sh"} },
		"another user":       func(a *Action) { a.Group.Containers[0].User.UID = intPointer(0) },
		"one container less": func(a *Action) { a.Group.Containers = a.Group.Containers[:1] },
		"no containers":      func(a *Action) { a.Group = nil },
		"another digest":     func(a *Action) { a.Digest = "v1:x" },
	} {
		scenario := groupScenario(t)
		if err := scenario.NormalizeAndValidate(); err != nil {
			t.Fatal(err)
		}
		goal := scenario.Goal.Effective()
		proposal, err := (PlacementAgent{}).Propose(goal, scenario.World)
		if err != nil {
			t.Fatal(err)
		}
		if err := (Kernel{Policy: DefaultPolicy()}).Authorize((PlacementAgent{}).Descriptor(), goal, scenario.World, proposal); err != nil {
			t.Fatalf("the plan itself is refused: %v", err)
		}
		for i := range proposal.Actions {
			if proposal.Actions[i].Kind == ActionCreateAllocation {
				change(&proposal.Actions[i])
			}
		}
		err = (Kernel{Policy: DefaultPolicy()}).Authorize((PlacementAgent{}).Descriptor(), goal, scenario.World, proposal)
		if err == nil || !strings.Contains(err.Error(), "containers differ from goal") {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestReadersOfAVolume(t *testing.T) {
	owner := groupScenario(t).Goal
	reader := func(schedule bool) Goal {
		goal := validScenario().Goal
		goal.ID, goal.Workload.Name = "viewer", "viewer"
		if schedule {
			goal.Workload.Schedule = &Schedule{Cron: "0 1 * * *"}
		}
		return goal
	}
	silent := owner.Clone()
	silent.Workload.Volumes[0].Readers = nil
	stranger := reader(false)
	stranger.Workload.Name = "stranger"
	job := reader(true)
	job.Workload.Name = "job"
	for name, test := range map[string]struct {
		owner, reader Goal
		allowed       bool
	}{
		"named":                            {owner, reader(false), true},
		"not named":                        {owner, stranger, false},
		"a job that is not named":          {owner, job, false},
		"nobody is named":                  {silent, reader(false), false},
		"nobody is named, and it is a job": {silent, job, true},
	} {
		world := World{}.WithGoals([]Goal{test.owner, test.reader})
		if err := checkReader(test.reader, world, "app-data"); (err == nil) != test.allowed {
			t.Errorf("%s: %v", name, err)
		}
	}
	if err := checkReader(reader(false), World{}, "app-data"); err == nil {
		t.Error("a volume that belongs to nobody may be read")
	}
}

// Which of several images failed is not known, so no approval can take one of them back.
func TestRollbackNeedsOneImage(t *testing.T) {
	scenario := groupScenario(t)
	failed := scenario.Goal.Workload.Containers[0].Image
	good := "registry.example.com/app@sha256:" + strings.Repeat("7", 64)
	world := scenario.World
	world.ObservedAt = time.Now()
	world.KnownGood = map[string]string{"app": good}
	world.Approvals = map[string]*Approval{"r": {
		ID: "r", GoalID: "app", Scope: "rollback", Granted: true, IssuedBy: "arc", Subject: failed, Rollback: good,
	}}
	back, from, compensating := CompensatedGoal(scenario.Goal, world)
	if !compensating || from != failed || back.Workload.images()[0] != good || len(back.Workload.images()) != 1 {
		t.Fatalf("rolled back %t from %q to %v", compensating, from, back.Workload.images())
	}
	if scenario.Goal.Workload.Containers[0].Image != failed {
		t.Fatal("the rollback changed the goal itself")
	}
	scenario.Goal.Workload.Containers[1].Image = "registry.example.com/worker@sha256:" + strings.Repeat("8", 64)
	if _, _, compensating := CompensatedGoal(scenario.Goal, world); compensating {
		t.Fatal("a workload of two images was rolled back")
	}
}
