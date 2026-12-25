package node

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/arcbjorn/a4s/control"
)

const testImage = "registry.example/a4s/web@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

type fakeBackend struct {
	pulled       string
	created      ContainerSpec
	startedID    string
	startLog     string
	closed       bool
	pullErr      error
	stoppedID    string
	stopDeadline time.Duration
	stopResult   BackendStop
	deletedID    string
	deleteErr    error
	state        BackendState
}

func (f *fakeBackend) Pull(_ context.Context, image string) (string, error) {
	f.pulled = image
	return "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", f.pullErr
}

func (f *fakeBackend) Create(_ context.Context, spec ContainerSpec) (bool, error) {
	f.created = spec
	return true, nil
}

func (f *fakeBackend) Start(_ context.Context, id, logPath string) (BackendTask, error) {
	f.startedID = id
	f.startLog = logPath
	return BackendTask{PID: 42}, nil
}

func (f *fakeBackend) Stop(_ context.Context, id string, deadline time.Duration) (BackendStop, error) {
	f.stoppedID = id
	f.stopDeadline = deadline
	return f.stopResult, nil
}

func (f *fakeBackend) Delete(_ context.Context, id string) (bool, error) {
	f.deletedID = id
	if f.deleteErr != nil {
		return false, f.deleteErr
	}
	return true, nil
}

func (f *fakeBackend) Inspect(_ context.Context, _ string) (BackendState, error) {
	return f.state, nil
}

func (f *fakeBackend) Close() error {
	f.closed = true
	return nil
}

// createAndStart runs a create action and the start that follows it.
func createAndStart(t *testing.T, runtime Runtime, create control.Action) {
	t.Helper()
	for _, action := range []control.Action{
		create, {Kind: control.ActionStartAllocation, Target: create.Target, Workload: create.Workload},
	} {
		if _, err := runtime.Execute(context.Background(), action); err != nil {
			t.Fatalf("%s: %v", action.Kind, err)
		}
	}
}

func TestContainerRuntimeContract(t *testing.T) {
	backend := &fakeBackend{}
	runtime := NewContainerRuntime(backend)
	ctx := context.Background()

	pull, err := runtime.Execute(ctx, control.Action{Kind: control.ActionPullImage, Image: testImage})
	if err != nil {
		t.Fatalf("pull: %v", err)
	}
	if backend.pulled != testImage || pull.Kind != "image.present" {
		t.Fatalf("unexpected pull contract: backend=%q evidence=%+v", backend.pulled, pull)
	}

	create, err := runtime.Execute(ctx, control.Action{
		Kind:      control.ActionCreateAllocation,
		Target:    "web-0",
		Workload:  "web",
		Image:     testImage,
		Resources: control.Resources{CPUMillis: 250, MemoryMB: 128},
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if create.Kind != "allocation.created" {
		t.Fatalf("unexpected create evidence: %+v", create)
	}
	// Creating reserves. The container's mounts and namespace do not exist yet,
	// so a container built now could only be built without them.
	if backend.created.ID != "" {
		t.Fatalf("a container was built before the allocation was prepared: %+v", backend.created)
	}

	start, err := runtime.Execute(ctx, control.Action{Kind: control.ActionStartAllocation, Target: "web-0"})
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	if start.Kind != "allocation.running" || backend.startedID != "web-0" || backend.startLog != "web-0.log" {
		t.Fatalf("unexpected start contract: %+v", start)
	}
	if !backend.created.NoNewPrivileges || len(backend.created.Capabilities) != 0 {
		t.Fatalf("unsafe container contract: %+v", backend.created)
	}
	if backend.created.SnapshotKey != "web-0-rootfs" {
		t.Fatalf("unexpected snapshot key %q", backend.created.SnapshotKey)
	}
	if err := runtime.Close(); err != nil || !backend.closed {
		t.Fatalf("close: err=%v closed=%t", err, backend.closed)
	}
}

func TestContainerRuntimeStopAndDeleteContract(t *testing.T) {
	backend := &fakeBackend{stopResult: BackendStop{ExitCode: 137, Killed: true}}
	runtime := NewContainerRuntime(backend)
	ctx := context.Background()

	stop, err := runtime.Execute(ctx, control.Action{Kind: control.ActionStopAllocation, Target: "web-0"})
	if err != nil {
		t.Fatalf("stop: %v", err)
	}
	if backend.stoppedID != "web-0" || backend.stopDeadline != DefaultKillDeadline {
		t.Fatalf("stop did not pass a bounded kill deadline: id=%q deadline=%v", backend.stoppedID, backend.stopDeadline)
	}
	if stop.Kind != control.EvidenceAllocationStopped || stop.Observed["exit_code"] != "137" || stop.Observed["killed"] != "true" {
		t.Fatalf("unexpected stop evidence: %+v", stop)
	}

	del, err := runtime.Execute(ctx, control.Action{Kind: control.ActionDeleteAllocation, Target: "web-0"})
	if err != nil {
		t.Fatalf("delete: %v", err)
	}
	if backend.deletedID != "web-0" || del.Kind != control.EvidenceAllocationDeleted {
		t.Fatalf("unexpected delete evidence: %+v", del)
	}
}

func TestContainerRuntimeRejectsMutableOrMismatchedImage(t *testing.T) {
	backend := &fakeBackend{}
	runtime := NewContainerRuntime(backend)

	_, err := runtime.Execute(context.Background(), control.Action{Kind: control.ActionPullImage, Image: "registry.example/web:latest"})
	if err == nil {
		t.Fatal("expected mutable image reference to be rejected")
	}

	backend.pullErr = errors.New("registry unavailable")
	_, err = runtime.Execute(context.Background(), control.Action{Kind: control.ActionPullImage, Image: testImage})
	if err == nil {
		t.Fatal("expected pull failure")
	}
}

// Seccomp is on unless an operator turns it off, because a container that
// reaches the kernel's full syscall surface is where most escapes are found.
func TestCreateAppliesDefaultSandboxProfile(t *testing.T) {
	backend := &fakeBackend{}
	runtime := NewContainerRuntime(backend)

	createAndStart(t, runtime, control.Action{
		Kind: control.ActionCreateAllocation, Target: "web-0", Workload: "web",
		Image: testImage, Resources: control.Resources{CPUMillis: 100, MemoryMB: 128},
	})
	if !backend.created.Seccomp {
		t.Fatal("the default profile did not request seccomp")
	}
}

// The node's profile decides confinement, and it reaches the spec the backend
// receives. An action has no field that can weaken any of this.
func TestCreateAppliesConfiguredSandboxProfile(t *testing.T) {
	backend := &fakeBackend{}
	runtime := NewContainerRuntime(backend)
	runtime.Sandbox = SandboxProfile{
		Seccomp: true, AppArmor: "a4s-default", User: "65532:65532",
		ReadOnlyRoot: true, UserNamespace: true, HostUIDBase: 100000, UIDMapSize: 65536,
	}

	createAndStart(t, runtime, control.Action{
		Kind: control.ActionCreateAllocation, Target: "web-0", Workload: "web",
		Image: testImage, Resources: control.Resources{CPUMillis: 100, MemoryMB: 128},
	})
	got := backend.created
	if !got.Seccomp || got.AppArmor != "a4s-default" || got.User != "65532:65532" {
		t.Fatalf("confinement did not reach the backend: %+v", got)
	}
	if !got.ReadOnlyRoot || !got.UserNamespace {
		t.Fatalf("root and namespace hardening did not reach the backend: %+v", got)
	}
	if got.HostUIDBase != 100000 || got.UIDMapSize != 65536 {
		t.Fatalf("uid mapping did not reach the backend: %+v", got)
	}
	// The baseline controls stay on regardless of the profile.
	if !got.NoNewPrivileges || len(got.Capabilities) != 0 {
		t.Fatalf("baseline hardening was lost: %+v", got)
	}
}

// Every network has an address, so one without was interrupted while it was made. Its
// firewall rules cannot be written, and nobody would find the workload.
func TestUnfinishedNetworkIsNotStartedIn(t *testing.T) {
	runtime := NewContainerRuntime(&fakeBackend{})
	runtime.Namespaces = func(string) string { return "/run/netns/web-0" }
	entry := DesiredAllocation{ID: "web-0", Workload: "web", Image: testImage}
	if _, err := runtime.containerSpec(entry); err == nil || !strings.Contains(err.Error(), "not finished") {
		t.Fatalf("got %v", err)
	}
	entry.Address = "10.42.0.2"
	if _, err := runtime.containerSpec(entry); err != nil {
		t.Fatal(err)
	}
}
