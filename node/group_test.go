package node

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/arcbjorn/a4s/control"
)

// groupBackend keeps the state of every container apart, as containerd does.
type groupBackend struct {
	mu      sync.Mutex
	specs   map[string]ContainerSpec
	states  map[string]BackendState
	started []string
	signals map[string]time.Duration
	// refuse makes the start of one container fail.
	refuse string
}

func newGroupBackend() *groupBackend {
	return &groupBackend{
		specs: map[string]ContainerSpec{}, states: map[string]BackendState{}, signals: map[string]time.Duration{},
	}
}

func (b *groupBackend) Pull(context.Context, string) (string, error) { return "", nil }
func (b *groupBackend) Close() error                                 { return nil }

func (b *groupBackend) Create(_ context.Context, spec ContainerSpec) (bool, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	_, existed := b.specs[spec.ID]
	b.specs[spec.ID] = spec
	state := b.states[spec.ID]
	state.Exists = true
	b.states[spec.ID] = state
	return !existed, nil
}

func (b *groupBackend) Start(_ context.Context, id, _ string) (BackendTask, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.refuse == id {
		return BackendTask{}, errors.New("no such program")
	}
	if b.states[id].Running {
		return BackendTask{PID: 1, AlreadyRunning: true}, nil
	}
	b.started = append(b.started, id)
	b.states[id] = BackendState{Exists: true, Running: true, PID: uint32(len(b.started))}
	return BackendTask{PID: uint32(len(b.started))}, nil
}

func (b *groupBackend) Stop(_ context.Context, id string, deadline time.Duration) (BackendStop, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.signals[id] = deadline
	state := b.states[id]
	gone := !state.Running
	state.Running = false
	b.states[id] = state
	return BackendStop{AlreadyGone: gone}, nil
}

func (b *groupBackend) Delete(_ context.Context, id string) (bool, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.states[id].Running {
		return false, errors.New("it is still running")
	}
	_, existed := b.specs[id]
	delete(b.specs, id)
	delete(b.states, id)
	return existed, nil
}

func (b *groupBackend) Inspect(_ context.Context, id string) (BackendState, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.states[id], nil
}

func (b *groupBackend) ContainersOf(_ context.Context, allocation string) ([]string, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	var ids []string
	for id, spec := range b.specs {
		if spec.Allocation == allocation {
			ids = append(ids, id)
		}
	}
	return ids, nil
}

// ends lets the process of a container exit.
func (b *groupBackend) ends(id string, code uint32) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.states[id] = BackendState{Exists: true, Exited: true, ExitCode: code, ExitedAt: time.Now()}
}

func number(value int) *int { return &value }

func groupUnderTest() *control.ContainerGroup {
	user := &control.ContainerUser{UID: number(1000), GID: number(1000), Groups: []int{2000}}
	size := control.Resources{CPUMillis: 100, MemoryMB: 64}
	return &control.ContainerGroup{
		TerminationSeconds: 45,
		Configs:            []control.Config{{Name: "settings", Content: "a: 1\n"}},
		Scratch:            []control.ScratchVolume{{Name: "tmp", SizeMB: 8}},
		Init: []control.InitStep{{
			WorkloadContainer: control.WorkloadContainer{Name: "migrate", Image: testImage, User: user, Requests: size,
				Mounts: []control.ContainerMount{{Volume: "data", Path: "/data"}}},
			TimeoutSeconds: 60,
		}},
		Containers: []control.WorkloadContainer{
			{Name: "api", Image: testImage, User: user, Requests: size,
				Limits: control.Resources{CPUMillis: 200, MemoryMB: 128}, StopSignal: "INT", ShmMB: 256,
				Ports: []control.ContainerPort{{Port: 8080}}, WorkDir: "/srv",
				Env: []control.ContainerEnv{
					{Name: "MODE", Value: "a"}, {Name: "TOKEN", Secret: &control.SecretKey{Name: "keys", Key: "token"}},
				},
				Mounts: []control.ContainerMount{
					{Volume: "data", Path: "/data"}, {Config: "settings", Path: "/etc/app.yaml"}, {Scratch: "tmp", Path: "/tmp"},
				}},
			{Name: "worker", Image: testImage, User: user, Requests: size, WritableRoot: true,
				Mounts: []control.ContainerMount{
					{Volume: "data", Path: "/data", ReadOnly: true}, {Secret: "keys", Key: "cert", Path: "/run/cert"},
				}},
		},
	}
}

// oneMapBroker has one secret, which is a map.
type oneMapBroker struct{ content string }

func (b oneMapBroker) Fetch(context.Context, control.SecretRef) (SecretMaterial, error) {
	return SecretMaterial{value: []byte(b.content)}, nil
}
func (oneMapBroker) Close() error { return nil }

func groupRuntime(t *testing.T) (*ContainerRuntime, *groupBackend, DesiredAllocation) {
	t.Helper()
	backend := newGroupBackend()
	secrets, err := NewSecrets(oneMapBroker{`{"token":"t0k3n","cert":"c3rt","other":"0th3r"}`}, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ref := control.SecretRef{Name: "keys", Version: "v1", Format: control.SecretMap}
	if _, err := secrets.Mount(context.Background(), "app-0", ref); err != nil {
		t.Fatal(err)
	}
	entry := DesiredAllocation{
		ID: "app-0", UID: "al-1", Workload: "app", Image: testImage, Address: "10.42.0.2", Running: true,
		Resources: control.Resources{CPUMillis: 200, MemoryMB: 128}, Group: groupUnderTest(),
		Probe:   control.ProbeTarget{Allocation: "app-0", Kind: control.ProbeTCP, Port: 8080},
		Volumes: []control.VolumeRef{{Name: "data"}}, Secrets: []control.SecretRef{ref},
	}
	runtime := NewContainerRuntime(backend)
	runtime.FileRoot, runtime.Starter = t.TempDir(), "/opt/a4s/a4s"
	runtime.Namespaces = func(string) string { return "/run/netns/app-0" }
	runtime.Record = func(id string) (DesiredAllocation, bool) { return entry, id == entry.ID }
	runtime.VolumePath = func(string, control.VolumeRef) (string, bool) { return "/var/lib/a4s/volumes/data", true }
	runtime.DealSecrets = secrets.Deal
	return runtime, backend, entry
}

func TestGroupStartsEveryContainer(t *testing.T) {
	runtime, backend, entry := groupRuntime(t)
	if _, err := runtime.Launch(context.Background(), entry); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(backend.started, " "); got != "app-0.api app-0.worker" {
		t.Fatalf("started %s", got)
	}
	api, worker := backend.specs["app-0.api"], backend.specs["app-0.worker"]
	if api.User != "1000:1000" || !slices.Equal(api.Groups, []int{2000}) || api.StopSignal != "SIGINT" || api.ShmMB != 256 ||
		api.WorkDir != "/srv" || api.Hostname != "app-0" || api.Allocation != "app-0" || !api.KeepOwners {
		t.Errorf("api is %+v", api)
	}
	if api.Resources != (control.Resources{CPUMillis: 200, MemoryMB: 128}) || api.CPURequest != 100 {
		t.Errorf("api gets %+v and is sure of %d", api.Resources, api.CPURequest)
	}
	if !api.ReadOnlyRoot || worker.ReadOnlyRoot {
		t.Errorf("read-only roots: api %t, worker %t", api.ReadOnlyRoot, worker.ReadOnlyRoot)
	}
	if len(api.Scratch) != 1 || api.Scratch[0] != (ScratchSpec{Destination: "/tmp", SizeMB: 8}) {
		t.Errorf("scratch %+v", api.Scratch)
	}
	if api.VolumeMounts[0].ReadOnly || !worker.VolumeMounts[0].ReadOnly {
		t.Error("who may write to the volume is not what the goal says")
	}
	if api.Namespace != worker.Namespace || api.Namespace == "" {
		t.Error("the containers do not share one network")
	}
	index := slices.IndexFunc(api.FileMounts, func(m FileMountSpec) bool { return m.Destination == "/etc/app.yaml" })
	if index < 0 {
		t.Fatalf("no config among %+v", api.FileMounts)
	}
	if content, err := os.ReadFile(api.FileMounts[index].Source); err != nil || string(content) != "a: 1\n" {
		t.Errorf("config %q, %v", content, err)
	}
	if slices.ContainsFunc(worker.FileMounts, func(m FileMountSpec) bool { return m.Destination == "/etc/app.yaml" }) {
		t.Error("the worker has a config that it does not mount")
	}
	// Again changes nothing.
	evidence, err := runtime.Launch(context.Background(), entry)
	if err != nil || evidence.Observed["already_running"] != "true" || len(backend.started) != 2 {
		t.Fatalf("again: %+v %v", evidence, err)
	}
}

// A container sees what it takes from a secret and nothing else of it, and no value is in
// what the container runtime stores.
func TestContainersSeeOnlyTheirSecrets(t *testing.T) {
	runtime, backend, entry := groupRuntime(t)
	if _, err := runtime.Launch(context.Background(), entry); err != nil {
		t.Fatal(err)
	}
	read := func(container, destination string) string {
		t.Helper()
		for _, mount := range backend.specs[container].SecretMounts {
			if mount.Destination == destination {
				content, err := os.ReadFile(mount.Source)
				if err != nil {
					t.Fatal(err)
				}
				return string(content)
			}
		}
		t.Fatalf("%s has nothing at %s", container, destination)
		return ""
	}
	if got := read("app-0.api", secretEnvDir+"/env"); got != `{"TOKEN":"t0k3n"}` {
		t.Errorf("the variables of api are %s", got)
	}
	if got := read("app-0.worker", "/run/cert"); got != "c3rt" {
		t.Errorf("the file of worker holds %s", got)
	}
	if backend.specs["app-0.worker"].Starter != "" || backend.specs["app-0.api"].Starter == "" {
		t.Error("only the container with secret variables is started by a4s")
	}
	stored, err := json.Marshal([]any{backend.specs, entry})
	if err != nil {
		t.Fatal(err)
	}
	for _, value := range []string{"t0k3n", "c3rt", "0th3r"} {
		if strings.Contains(string(stored), value) {
			t.Errorf("%s is in what is stored", value)
		}
	}
	args := starterArgs(backend.specs["app-0.api"], []string{"/bin/app"})
	if !slices.Equal(args, []string{starterPath, StartWithSecrets, "env", "/bin/app"}) {
		t.Errorf("it starts with %q", args)
	}
}

func TestGroupIsRefusedWhenSomethingIsMissing(t *testing.T) {
	for name, test := range map[string]struct {
		change func(*ContainerRuntime, *DesiredAllocation)
		denied string
	}{
		"volume": {func(r *ContainerRuntime, _ *DesiredAllocation) {
			r.VolumePath = func(string, control.VolumeRef) (string, bool) { return "", false }
		}, `volume "data" is not attached`},
		"secret":          {func(_ *ContainerRuntime, e *DesiredAllocation) { e.Secrets = nil }, `secret "keys" is not mounted`},
		"entry":           {func(_ *ContainerRuntime, e *DesiredAllocation) { e.Group.Containers[0].Env[1].Secret.Key = "nope" }, `no entry "nope"`},
		"network":         {func(r *ContainerRuntime, _ *DesiredAllocation) { r.Namespaces = nil }, "has no network"},
		"starter":         {func(r *ContainerRuntime, _ *DesiredAllocation) { r.Starter = "" }, "cannot set"},
		"place for files": {func(r *ContainerRuntime, _ *DesiredAllocation) { r.FileRoot = "" }, "nowhere to write"},
		"right to be root": {func(_ *ContainerRuntime, e *DesiredAllocation) {
			e.Group.Containers[1].User = &control.ContainerUser{UID: number(0), GID: number(0)}
		}, "does not allow"},
	} {
		t.Run(name, func(t *testing.T) {
			runtime, backend, entry := groupRuntime(t)
			test.change(runtime, &entry)
			_, err := runtime.Launch(context.Background(), entry)
			if err == nil || !strings.Contains(err.Error(), test.denied) {
				t.Fatalf("got %v", err)
			}
			if len(backend.started) != 0 {
				t.Fatalf("%v runs although something is missing", backend.started)
			}
			if strings.Contains(err.Error(), "t0k3n") {
				t.Fatal("the error quotes a secret")
			}
		})
	}
}

func TestOneContainerThatFailsToStart(t *testing.T) {
	runtime, backend, entry := groupRuntime(t)
	backend.refuse = "app-0.worker"
	if _, err := runtime.Launch(context.Background(), entry); err == nil {
		t.Fatal("an allocation runs with one of its containers")
	}
	if state, err := runtime.Inspect(context.Background(), "app-0"); err != nil || state.Running {
		t.Fatalf("it is reported as %+v, %v", state, err)
	}
	// The next attempt goes on from there and does not start the first one twice.
	backend.refuse = ""
	if _, err := runtime.Launch(context.Background(), entry); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(backend.started, " "); got != "app-0.api app-0.worker" {
		t.Fatalf("started %s", got)
	}
}

func TestGroupRunsWhileEachContainerDoes(t *testing.T) {
	runtime, backend, entry := groupRuntime(t)
	if _, err := runtime.Launch(context.Background(), entry); err != nil {
		t.Fatal(err)
	}
	if state, _ := runtime.Inspect(context.Background(), "app-0"); !state.Running || state.Exited {
		t.Fatalf("both run: %+v", state)
	}
	backend.ends("app-0.worker", 3)
	state, _ := runtime.Inspect(context.Background(), "app-0")
	if state.Running || !state.Exited || state.ExitCode != 3 {
		t.Fatalf("one ended: %+v", state)
	}
}

// The record is dropped before an allocation is deleted, and what it is made of has to be
// found without it.
func TestGroupIsStoppedAndDeletedAsAWhole(t *testing.T) {
	runtime, backend, entry := groupRuntime(t)
	ctx := context.Background()
	if _, err := runtime.Launch(ctx, entry); err != nil {
		t.Fatal(err)
	}
	if _, err := runtime.Execute(ctx, control.Action{Kind: control.ActionStopAllocation, Target: "app-0"}); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"app-0.api", "app-0.worker"} {
		if backend.signals[id] != 45*time.Second {
			t.Errorf("%s had %s to end", id, backend.signals[id])
		}
	}
	runtime.Record = nil
	if _, err := runtime.Execute(ctx, control.Action{Kind: control.ActionDeleteAllocation, Target: "app-0"}); err != nil {
		t.Fatal(err)
	}
	if len(backend.specs) != 0 {
		t.Fatalf("left behind: %v", backend.specs)
	}
	if _, err := runtime.Execute(ctx, control.Action{Kind: control.ActionDeleteAllocation, Target: "app-0"}); err != nil {
		t.Fatalf("deleting it again: %v", err)
	}
}

func TestCeiling(t *testing.T) {
	root := control.WorkloadContainer{Name: "a", User: &control.ContainerUser{UID: number(0), GID: number(0)}}
	able := control.WorkloadContainer{Name: "a", User: &control.ContainerUser{UID: number(5), GID: number(5)}, AddCapabilities: []string{"NET_BIND_SERVICE"}}
	open := Ceiling{Root: true, Capabilities: []string{"NET_BIND_SERVICE"}}
	for _, container := range []control.WorkloadContainer{root, able} {
		if (Ceiling{}).admit(container) == nil {
			t.Errorf("%+v is admitted by a node that allows nothing", container)
		}
		if err := open.admit(container); err != nil {
			t.Error(err)
		}
	}
	if open.admit(control.WorkloadContainer{Name: "a"}) == nil {
		t.Error("a container that does not say who it is, is admitted")
	}
}

func TestHostPathIsWhatItSays(t *testing.T) {
	directory, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	given, secret := filepath.Join(directory, "given"), filepath.Join(directory, "secret")
	for _, path := range []string{given, secret} {
		if err := os.Mkdir(path, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(secret, filepath.Join(given, "way-out")); err != nil {
		t.Fatal(err)
	}
	ceiling := Ceiling{HostPaths: []control.HostPathGrant{{Path: given}}}
	if real, err := ceiling.admitPath(control.HostPath{Path: given}); err != nil || real != given {
		t.Fatalf("%q, %v", real, err)
	}
	for name, host := range map[string]control.HostPath{
		"a link out of it":      {Path: filepath.Join(given, "way-out")},
		"another one":           {Path: secret},
		"to write to it":        {Path: given, Write: true},
		"one that is not there": {Path: filepath.Join(given, "nothing")},
	} {
		if _, err := ceiling.admitPath(host); err == nil {
			t.Errorf("%s is admitted", name)
		}
	}
	// What the node keeps for itself is not given away, wherever the file allows it.
	for name, own := range map[string]string{"a key in it": filepath.Join(given, "key"), "all of it": given, "what it is in": directory} {
		if _, err := ceiling.Protecting("", own).admitPath(control.HostPath{Path: given}); err == nil {
			t.Errorf("a directory was given away with %s", name)
		}
	}
	if _, err := ceiling.Protecting(secret).admitPath(control.HostPath{Path: given}); err != nil {
		t.Errorf("a directory next to a protected one: %v", err)
	}
}

func TestVolumeIsMadeForItsOwner(t *testing.T) {
	root := t.TempDir()
	volumes, err := OpenVolumes(filepath.Join(root, "volumes"), filepath.Join(root, "volumes.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	// Giving a file to somebody else takes root. To oneself it works for everybody.
	owner := &control.VolumeOwner{UID: os.Getuid(), GID: os.Getgid(), Mode: "2770"}
	if _, err := volumes.Execute(context.Background(), control.Action{
		Kind: control.ActionCreateVolume, Node: "base", Volume: &control.VolumeRef{Name: "data", Owner: owner},
	}); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(filepath.Join(root, "volumes", "data"))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o770 || info.Mode()&os.ModeSetgid == 0 {
		t.Fatalf("mode %s", info.Mode())
	}
}

// One failed probe does not take a copy out of service that asks for three.
func TestProbeCountsBeforeItBelieves(t *testing.T) {
	observer := NewRuntimeObserver(nil)
	target := control.ProbeTarget{Allocation: "app-0", Failures: 3, Successes: 2}
	running := func() map[string]string { return map[string]string{"pid": "7", "running": "true"} }
	for step, test := range []struct{ answered, ready bool }{
		{true, false}, {true, true}, {false, true}, {false, true}, {true, true}, {false, true}, {false, true}, {false, false}, {true, false}, {true, true},
	} {
		if got := observer.judge(target, test.answered, running()); got != test.ready {
			t.Fatalf("probe %d: ready is %t", step, got)
		}
	}
	if observer.judge(target, false, map[string]string{"running": "false"}) {
		t.Fatal("a process that is gone is ready")
	}
	if observer.judge(target, true, map[string]string{"pid": "8", "running": "true"}) {
		t.Fatal("another process takes over what the last one had shown")
	}
	if !observer.judge(control.ProbeTarget{Allocation: "web-0"}, true, running()) {
		t.Fatal("a probe without counts is believed at once")
	}
}

// A job in a container is started once, whoever asks how often, and knows its run.
func TestJobInAContainerRunsOnce(t *testing.T) {
	runtime, backend, entry := groupRuntime(t)
	entry.Group.Containers, entry.Group.Init = entry.Group.Containers[:1], nil
	entry.Job, entry.Generation = true, "20260701T130000Z"
	desired, err := OpenDesiredState(filepath.Join(t.TempDir(), "desired.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if err := desired.Record(entry); err != nil {
		t.Fatal(err)
	}
	runtime.Record = desired.Get
	jobs := NewJobs(runtime, desired)
	for range 2 {
		if _, err := jobs.Start(t.Context(), runtime, entry.ID); err != nil {
			t.Fatal(err)
		}
	}
	if exit, _, err := jobs.Settle(t.Context(), entry.ID); exit != nil || err != nil {
		t.Fatalf("it runs and has ended: %+v, %v", exit, err)
	}
	if env := backend.specs["app-0.api"].Env; !slices.Contains(env, "A4S_JOB_GENERATION=20260701T130000Z") {
		t.Errorf("it does not know its run: %q", env)
	}
	backend.ends("app-0.api", 3)
	exit, _, err := jobs.Settle(t.Context(), entry.ID)
	if err != nil || exit == nil || exit.Code != 3 {
		t.Fatalf("it ended with %+v, %v", exit, err)
	}
	if _, err := jobs.Start(t.Context(), runtime, entry.ID); err != nil || len(backend.started) != 1 {
		t.Fatalf("started %q, %v", backend.started, err)
	}
}
