package node

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/arcbjorn/a4s/control"
)

// launchNode is one node assembled the way cmd/a4s does it, with everything
// that lives on disk kept apart from what a reboot destroys.
type launchNode struct {
	t       *testing.T
	disk    string
	broker  SecretBroker
	backend *supervisedBackend
	key     ed25519.PrivateKey
	public  ed25519.PublicKey

	desired    *DesiredState
	network    *MemoryNetwork
	runtime    *CompositeRuntime
	dispatcher *Dispatcher
	supervisor *Supervisor
	sequence   int
}

func newLaunchNode(t *testing.T) *launchNode {
	t.Helper()
	broker, _, _ := sealedFixture(t, secretValue)
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	n := &launchNode{
		t: t, disk: t.TempDir(), broker: broker, key: private, public: public,
		backend: &supervisedBackend{states: map[string]BackendState{}},
	}
	n.reboot()
	return n
}

// restart replaces the node process. Containers, namespaces, and files stay.
func (n *launchNode) restart() { n.assemble(n.network, filepath.Dir(n.runtime.Containers.FileRoot)) }

// reboot replaces the machine's memory: tasks, namespaces, and tmpfs are gone.
func (n *launchNode) reboot() {
	network, err := NewMemoryNetwork("10.42.0.0/24")
	if err != nil {
		n.t.Fatal(err)
	}
	for id, state := range n.backend.states {
		state.Running = false
		n.backend.states[id] = state
	}
	n.assemble(network, n.t.TempDir())
}

func (n *launchNode) assemble(memory *MemoryNetwork, tmpfs string) {
	n.t.Helper()
	must := func(err error) {
		n.t.Helper()
		if err != nil {
			n.t.Fatal(err)
		}
	}
	var err error
	n.network = memory
	n.desired, err = OpenDesiredState(filepath.Join(n.disk, "desired.jsonl"))
	must(err)
	volumes, err := OpenVolumes(filepath.Join(n.disk, "volumes"), filepath.Join(n.disk, "volumes.jsonl"))
	must(err)
	secrets, err := NewSecrets(n.broker, filepath.Join(tmpfs, "secrets"))
	must(err)
	ledger, err := OpenFileLedger(filepath.Join(n.disk, "ledger.jsonl"))
	must(err)
	n.t.Cleanup(func() { _ = ledger.Close() })

	network := NewNetwork(memory)
	containers := NewContainerRuntime(n.backend)
	containers.FileRoot = filepath.Join(tmpfs, "files")
	containers.Nameservers = []string{"192.0.2.53"}
	containers.Namespaces = func(id string) string {
		attachment, err := network.Attachment(context.Background(), id)
		if err != nil {
			return ""
		}
		return attachment.Namespace
	}
	containers.VolumeMountsFor = func(id string) []VolumeMountSpec {
		entry, _ := n.desired.Get(id)
		return volumes.Mounts(id, entry.Volumes)
	}
	containers.SecretMountsFor = func(id string) []SecretMountSpec {
		var mounts []SecretMountSpec
		for _, mount := range secrets.Mounts(id) {
			mounts = append(mounts, SecretMountSpec{Source: mount.Path, Destination: mount.MountPath})
		}
		return mounts
	}
	n.runtime = &CompositeRuntime{Containers: containers, Networks: network, Volumes: volumes, Secrets: secrets}
	n.dispatcher = &Dispatcher{
		NodeID: "base", Keys: map[string]ed25519.PublicKey{"control-1": n.public},
		Runtime: n.runtime, Ledger: ledger, Desired: n.desired, Now: time.Now,
	}
	jobs := NewJobs(containers, n.desired)
	n.dispatcher.Jobs, n.dispatcher.Observer = jobs, &CompositeObserver{Jobs: jobs}
	n.supervisor = NewSupervisor(containers, n.desired)
	n.supervisor.Backoff, n.supervisor.Jobs = 0, jobs
	n.supervisor.Resume = func(ctx context.Context, id string) (control.Evidence, error) {
		return n.runtime.Resume(ctx, n.desired, id)
	}
}

func (n *launchNode) dispatch(action control.Action) error {
	n.t.Helper()
	n.sequence++
	now := time.Now().UTC()
	envelope := validEnvelope(now)
	envelope.ID = fmt.Sprintf("envelope-%d", n.sequence)
	envelope.IdempotencyKey = fmt.Sprintf("key-%d", n.sequence)
	action.ID, action.Node, action.Target = fmt.Sprintf("action-%d", n.sequence), "base", "web-0"
	envelope.Action = action
	signed, err := Sign(envelope, "control-1", n.key)
	if err != nil {
		n.t.Fatal(err)
	}
	_, err = n.dispatcher.Dispatch(context.Background(), signed)
	return err
}

func (n *launchNode) reconcile() []control.Evidence {
	n.t.Helper()
	observations, err := n.supervisor.Reconcile(context.Background())
	if err != nil {
		n.t.Fatal(err)
	}
	return observations
}

var launchSpec = control.LaunchSpec{
	Command: []string{"/bin/app"}, Args: []string{"serve"},
	Env:   []control.EnvVar{{Name: "LOG_LEVEL", Value: "info"}, {Name: "EMPTY"}},
	Files: []control.ConfigFile{{Path: "/etc/app/app.yaml", Content: "port: 8080\n"}},
}

// prepare runs every action the server sends before a start.
func (n *launchNode) prepare() {
	n.t.Helper()
	volume := control.VolumeRef{Name: "data", MountPath: "/data"}
	secret := secretRef()
	launch := launchSpec.Clone()
	for _, action := range []control.Action{
		{Kind: control.ActionCreateAllocation, Workload: "web", Image: testImage, Port: 8080,
			Resources: control.Resources{CPUMillis: 100, MemoryMB: 128}, Launch: &launch},
		{Kind: control.ActionCreateVolume, Workload: "web", Volume: &volume},
		{Kind: control.ActionAttachVolume, Workload: "web", Volume: &volume},
		{Kind: control.ActionMountSecret, Workload: "web", Secret: &secret},
		{Kind: control.ActionAttachNetwork, Workload: "web", Port: 8080},
	} {
		if err := n.dispatch(action); err != nil {
			n.t.Fatalf("%s: %v", action.Kind, err)
		}
	}
}

var startWeb = control.Action{Kind: control.ActionStartAllocation, Workload: "web"}

// checkComplete asserts that the container last built has everything.
func (n *launchNode) checkComplete() {
	n.t.Helper()
	spec := n.backend.created
	if !reflect.DeepEqual(spec.Command, []string{"/bin/app"}) || !reflect.DeepEqual(spec.Args, []string{"serve"}) ||
		!reflect.DeepEqual(spec.Env, []string{"LOG_LEVEL=info", "EMPTY="}) {
		n.t.Errorf("process settings lost: %q %q %q", spec.Command, spec.Args, spec.Env)
	}
	if spec.Namespace == "" {
		n.t.Error("no network namespace")
	}
	if len(spec.VolumeMounts) != 1 || spec.VolumeMounts[0].Destination != "/data" {
		n.t.Errorf("volume mounts %+v", spec.VolumeMounts)
	}
	if len(spec.SecretMounts) != 1 || spec.SecretMounts[0].Destination != "/run/secrets/db" {
		n.t.Fatalf("secret mounts %+v", spec.SecretMounts)
	}
	entry, _ := n.desired.Get("web-0")
	want := map[string]string{
		"/etc/hosts":        "127.0.0.1\tlocalhost\n::1\tlocalhost\n" + entry.Address + "\tweb-0\n",
		"/etc/resolv.conf":  "nameserver 192.0.2.53\n",
		"/etc/app/app.yaml": "port: 8080\n",
	}
	for _, mount := range append(spec.FileMounts, FileMountSpec{Source: spec.SecretMounts[0].Source, Destination: spec.SecretMounts[0].Destination}) {
		content, err := os.ReadFile(mount.Source)
		if err != nil {
			n.t.Errorf("%s is bound to a file that is not there: %v", mount.Destination, err)
			continue
		}
		if mount.Destination == "/run/secrets/db" {
			if string(content) != secretValue {
				n.t.Error("the secret file does not hold the secret")
			}
			continue
		}
		if string(content) != want[mount.Destination] {
			n.t.Errorf("%s holds %q, want %q", mount.Destination, content, want[mount.Destination])
		}
		delete(want, mount.Destination)
	}
	if len(want) > 0 {
		n.t.Errorf("files never reached the container: %v", want)
	}
}

func TestStartBuildsACompleteContainer(t *testing.T) {
	n := newLaunchNode(t)
	n.prepare()
	if n.backend.created.ID != "" {
		t.Fatal("the container was built before the start")
	}
	if err := n.dispatch(startWeb); err != nil {
		t.Fatal(err)
	}
	n.checkComplete()
	if !n.backend.states["web-0"].Running {
		t.Fatal("nothing runs")
	}
}

// The node process may end between any two of the server's actions. What it was
// told is on disk, so the start still builds what was authorized.
func TestStartAfterNodeProcessRestart(t *testing.T) {
	n := newLaunchNode(t)
	n.prepare()
	n.restart()
	if err := n.dispatch(startWeb); err != nil {
		t.Fatal(err)
	}
	n.checkComplete()
}

func TestStartOfAnAllocationNeverCreatedIsRefused(t *testing.T) {
	n := newLaunchNode(t)
	if err := n.dispatch(startWeb); err == nil || !strings.Contains(err.Error(), "never created") {
		t.Fatalf("want a refusal, got %v", err)
	}
	if n.backend.starts != 0 {
		t.Fatal("something was started")
	}
}

// After a reboot nothing in memory is left: no task, no namespace, no secret,
// no files. The node brings the service back alone, at the address every other
// record still points to.
func TestServiceReturnsAfterReboot(t *testing.T) {
	n := newLaunchNode(t)
	// Another allocation takes the first address, so getting the right one back
	// is not luck.
	if _, err := n.network.Attach(context.Background(), NetworkRequest{Allocation: "other-0"}); err != nil {
		t.Fatal(err)
	}
	n.prepare()
	if err := n.dispatch(startWeb); err != nil {
		t.Fatal(err)
	}
	before, _ := n.desired.Get("web-0")
	if before.Address == "" || before.Address == "10.42.0.2" {
		t.Fatalf("unexpected address %q", before.Address)
	}

	n.reboot()
	n.backend.created = ContainerSpec{}
	if observations := n.reconcile(); len(observations) != 1 || observations[0].Kind != control.EvidenceAllocationRunning {
		t.Fatalf("the service did not return: %+v", observations)
	}
	n.checkComplete()
	attachment, err := n.network.Check(context.Background(), "web-0")
	if err != nil || attachment.Address != before.Address {
		t.Fatalf("returned at %q, want %q: %v", attachment.Address, before.Address, err)
	}
	if observations := n.reconcile(); len(observations) != 0 {
		t.Fatalf("a healthy service was touched again: %+v", observations)
	}
}

// Another address would be worse than none: the service would run where no
// route, name, or firewall rule points.
func TestReturnAtAnotherAddressIsRefused(t *testing.T) {
	n := newLaunchNode(t)
	n.prepare()
	if err := n.dispatch(startWeb); err != nil {
		t.Fatal(err)
	}
	starts := n.backend.starts
	n.reboot()
	if _, err := n.network.Attach(context.Background(), NetworkRequest{Allocation: "thief-0"}); err != nil {
		t.Fatal(err)
	}
	observations := n.reconcile()
	if len(observations) != 1 || observations[0].Kind != control.EvidenceAllocationFailed ||
		!strings.Contains(observations[0].Observed["reason"], "belongs to another allocation") {
		t.Fatalf("want a reported failure, got %+v", observations)
	}
	if n.backend.starts != starts {
		t.Fatal("the service was started at another address")
	}
}

// A container removed behind the node's back is built again from the record.
func TestMissingContainerIsBuiltAgain(t *testing.T) {
	n := newLaunchNode(t)
	n.prepare()
	if err := n.dispatch(startWeb); err != nil {
		t.Fatal(err)
	}
	delete(n.backend.states, "web-0")
	n.backend.created = ContainerSpec{}
	n.reconcile()
	n.checkComplete()
	if !n.backend.states["web-0"].Running {
		t.Fatal("the container was not started")
	}
}

// Whatever the server authorized has to be there. Starting without it gives a
// workload that runs and is wrong.
func TestIncompleteAllocationIsNotStarted(t *testing.T) {
	entry := DesiredAllocation{ID: "web-0", Workload: "web", Image: testImage}
	for name, test := range map[string]struct {
		change func(*DesiredAllocation)
		want   string
	}{
		"network": {func(e *DesiredAllocation) { e.Probe.Port = 8080 }, "has no network"},
		"volume": {func(e *DesiredAllocation) {
			e.Volumes = []control.VolumeRef{{Name: "data", MountPath: "/data"}}
		}, `volume "data"`},
		"secret": {func(e *DesiredAllocation) { e.Secrets = []control.SecretRef{secretRef()} }, `secret "db-password"`},
		"files": {func(e *DesiredAllocation) {
			e.Launch = &control.LaunchSpec{Files: []control.ConfigFile{{Path: "/a"}}}
		}, "nowhere to write"},
	} {
		backend := &fakeBackend{}
		incomplete := entry
		test.change(&incomplete)
		_, err := NewContainerRuntime(backend).Launch(context.Background(), incomplete)
		if err == nil || !strings.Contains(err.Error(), test.want) {
			t.Errorf("%s: want a refusal about %q, got %v", name, test.want, err)
		}
		if backend.created.ID != "" || backend.startedID != "" {
			t.Errorf("%s: a container was built or started anyway", name)
		}
	}
	// The reason reaches whoever asked, or nobody finds out why it does not start.
	unreachable := entry
	unreachable.Probe.Port = 8080
	containers := NewContainerRuntime(&fakeBackend{})
	containers.NetworkFault = func(string) error { return errors.New("the check said no") }
	if _, err := containers.Launch(context.Background(), unreachable); err == nil || !strings.Contains(err.Error(), "the check said no") {
		t.Errorf("the reason was lost: %v", err)
	}
	// The same through the node's capabilities, when one of them is missing.
	for name, change := range map[string]func(*DesiredAllocation){
		"network": func(e *DesiredAllocation) { e.Probe.Port = 8080 },
		"secret":  func(e *DesiredAllocation) { e.Secrets = []control.SecretRef{secretRef()} },
	} {
		incomplete := entry
		change(&incomplete)
		runtime := &CompositeRuntime{Containers: NewContainerRuntime(&fakeBackend{})}
		if _, err := runtime.Launch(context.Background(), incomplete); err == nil ||
			!strings.Contains(err.Error(), "node has no "+name+" capability") {
			t.Errorf("%s: want a missing capability, got %v", name, err)
		}
	}
}

// The supervisor decides from what it read a moment ago. If the server withdrew
// the allocation since, nothing may be attached or started for it any more.
func TestWithdrawnAllocationIsNotResumed(t *testing.T) {
	for name, withdraw := range map[string]func(*DesiredState) error{
		"stopped": func(d *DesiredState) error { return d.SetRunning("web-0", false) },
		"deleted": func(d *DesiredState) error { return d.Forget("web-0") },
	} {
		n := newLaunchNode(t)
		n.prepare()
		if err := n.dispatch(startWeb); err != nil {
			t.Fatal(err)
		}
		n.reboot()
		starts := n.backend.starts
		resume := n.supervisor.Resume
		n.supervisor.Resume = func(ctx context.Context, id string) (control.Evidence, error) {
			if err := withdraw(n.desired); err != nil {
				t.Fatal(err)
			}
			evidence, err := resume(ctx, id)
			if !errors.Is(err, errWithdrawn) {
				t.Errorf("%s: want errWithdrawn, got %v", name, err)
			}
			return evidence, err
		}
		if observations := n.reconcile(); len(observations) != 0 {
			t.Errorf("%s: a withdrawal was reported as %+v", name, observations)
		}
		if _, err := n.network.Check(context.Background(), "web-0"); err == nil || n.backend.starts != starts {
			t.Errorf("%s: the allocation was brought back", name)
		}
	}
}

func TestDeleteRemovesFiles(t *testing.T) {
	n := newLaunchNode(t)
	n.prepare()
	if err := n.dispatch(startWeb); err != nil {
		t.Fatal(err)
	}
	directory := filepath.Join(n.runtime.Containers.FileRoot, "web-0")
	if _, err := os.Stat(directory); err != nil {
		t.Fatal(err)
	}
	for _, kind := range []control.ActionKind{control.ActionStopAllocation, control.ActionDeleteAllocation} {
		if err := n.dispatch(control.Action{Kind: kind, Workload: "web"}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := os.Stat(directory); !os.IsNotExist(err) {
		t.Fatalf("files outlived their allocation: %v", err)
	}
}

func TestFilesStayInsideTheirDirectory(t *testing.T) {
	root := t.TempDir()
	keep := filepath.Join(root, "keep")
	if err := os.WriteFile(keep, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	runtime := NewContainerRuntime(&fakeBackend{})
	runtime.FileRoot = filepath.Join(root, "files")
	for _, id := range []string{"", ".", "..", "../keep", "a/b"} {
		if _, err := runtime.writeFiles(DesiredAllocation{ID: id}); err == nil {
			t.Errorf("wrote files for allocation %q", id)
		}
		if err := runtime.removeFiles(id); err == nil {
			t.Errorf("removed files for allocation %q", id)
		}
	}
	if _, err := os.Stat(keep); err != nil {
		t.Fatal(err)
	}
}

func TestReachableNameservers(t *testing.T) {
	dir := t.TempDir()
	write := func(name, content string) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	stub := write("stub", "# systemd-resolved\nnameserver 127.0.0.53\noptions edns0\n")
	real := write("real", "nameserver 192.0.2.1\nnameserver 2001:db8::1\nnameserver fe80::1%eth0\n"+
		"nameserver 192.0.2.1\nnameserver broken\nnameserver\nnameserver 192.0.2.2\nnameserver 192.0.2.3\nnameserver 192.0.2.4\n")
	for name, test := range map[string]struct{ paths, want []string }{
		"behind a local stub":  {[]string{stub, real}, []string{"192.0.2.1", "192.0.2.2", "192.0.2.3"}},
		"the first that works": {[]string{real, stub}, []string{"192.0.2.1", "192.0.2.2", "192.0.2.3"}},
		"nothing reachable":    {[]string{stub, filepath.Join(dir, "missing")}, nil},
	} {
		if got := reachableNameservers(test.paths...); !reflect.DeepEqual(got, test.want) {
			t.Errorf("%s: got %v, want %v", name, got, test.want)
		}
	}
}

func TestSpecFingerprintFollowsEveryPart(t *testing.T) {
	base := ContainerSpec{ID: "web-0", Image: testImage, Args: []string{"a"}}
	seen := map[string]string{base.Fingerprint(): "base"}
	for name, change := range map[string]func(*ContainerSpec){
		"args":      func(s *ContainerSpec) { s.Args = []string{"b"} },
		"env":       func(s *ContainerSpec) { s.Env = []string{"A=1"} },
		"namespace": func(s *ContainerSpec) { s.Namespace = "/run/x" },
		"volume":    func(s *ContainerSpec) { s.VolumeMounts = []VolumeMountSpec{{Destination: "/d"}} },
		"sandbox":   func(s *ContainerSpec) { s.ReadOnlyRoot = true },
	} {
		spec := base
		change(&spec)
		if other, clash := seen[spec.Fingerprint()]; clash {
			t.Errorf("a change of %s looks like %s", name, other)
		}
		seen[spec.Fingerprint()] = name
	}
}
