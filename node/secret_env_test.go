package node

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/arcbjorn/a4s/control"
	"github.com/arcbjorn/a4s/internal/secretfile"
)

func TestSecretsBecomeTheEnvironment(t *testing.T) {
	dir := t.TempDir()
	write := func(name, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o444); err != nil {
			t.Fatal(err)
		}
	}
	write("db", `{"DB_PASSWORD":"hunter2\nsecond line","MODE":"secret"}`)
	write("api", `{"API_TOKEN":"a=b"}`)
	// Put there from inside of the container. The node did not name it.
	write("more", `{"LD_PRELOAD":"/tmp/x.so"}`)
	t.Setenv("MODE", "from the image")
	t.Setenv("KEPT", "yes")

	var program string
	var arguments, environment []string
	become := func(path string, args, env []string) error {
		program, arguments, environment = path, args, env
		return nil
	}
	if err := startProcess(dir, []string{"db,api", "sh", "-c", "exit 0"}, become); err != nil {
		t.Fatal(err)
	}
	if filepath.Base(program) != "sh" || !filepath.IsAbs(program) || !slices.Equal(arguments, []string{"sh", "-c", "exit 0"}) {
		t.Errorf("became %s with %v", program, arguments)
	}
	for _, want := range []string{"DB_PASSWORD=hunter2\nsecond line", "API_TOKEN=a=b", "MODE=secret", "KEPT=yes"} {
		if !slices.Contains(environment, want) {
			t.Errorf("%q is missing", want)
		}
	}
	// With two of the same name most programs would take the one of the image.
	if n := len(slices.DeleteFunc(slices.Clone(environment), func(v string) bool { return !strings.HasPrefix(v, "MODE=") })); n != 1 {
		t.Errorf("MODE is set %d times", n)
	}

	if slices.ContainsFunc(environment, func(v string) bool { return strings.HasPrefix(v, "LD_PRELOAD=") }) {
		t.Error("a file that the node did not name is read")
	}

	never := func(string, []string, []string) error { t.Error("started"); return nil }
	if startProcess(dir, nil, never) == nil || startProcess(dir, []string{"db"}, never) == nil {
		t.Error("no program is no error")
	}
	if err := startProcess(dir, []string{"db", "no-such-program"}, never); err == nil {
		t.Error("a missing program is no error")
	}
	if err := startProcess(dir, []string{"db,nowhere", "sh"}, never); err == nil {
		t.Error("missing secrets are no error")
	}
	refused := func(string, []string, []string) error { return errors.New("exec format error") }
	if err := startProcess(dir, []string{"db", "sh"}, refused); err == nil || !strings.Contains(err.Error(), "exec format error") {
		t.Error(err)
	}
	write("broken", `{"A":"hunter2`)
	if err := startProcess(dir, []string{"broken", "sh"}, never); err == nil || strings.Contains(err.Error(), "hunter2") {
		t.Errorf("got %v", err)
	}
}

// secretEnvRig is a container runtime with the secrets of a file, as cmd/a4s wires it.
func secretEnvRig(t *testing.T) (*ContainerRuntime, *Secrets, DesiredAllocation) {
	t.Helper()
	files, version, _ := fakeSops(t, `{"DB_PASSWORD":"`+secretValue+`"}`, 0)
	secrets, err := NewSecrets(&FileBroker{Sops: files}, filepath.Join(t.TempDir(), "secrets"))
	if err != nil {
		t.Fatal(err)
	}
	runtime := NewContainerRuntime(&fakeBackend{})
	runtime.Starter = "/opt/a4s/bin/a4s"
	runtime.SecretMountsFor = func(allocation string) []SecretMountSpec {
		var specs []SecretMountSpec
		for _, mount := range secrets.Mounts(allocation) {
			specs = append(specs, SecretMountSpec{Source: mount.Path, Destination: mount.MountPath})
		}
		return specs
	}
	return runtime, secrets, DesiredAllocation{ID: "web-0", Workload: "web", Image: testImage,
		Secrets: []control.SecretRef{{Name: "web", Version: version, Env: []string{"DB_PASSWORD"}}}}
}

// containerd writes down what a container is made from. The value must not be in it.
func TestValuesStayOutOfTheContainerSpec(t *testing.T) {
	runtime, secrets, entry := secretEnvRig(t)
	if _, err := runtime.containerSpec(entry); err == nil || !strings.Contains(err.Error(), "is not mounted for it") {
		t.Fatalf("starts without its secret: %v", err)
	}
	evidence, err := secrets.Execute(t.Context(), control.Action{
		Kind: control.ActionMountSecret, Target: entry.ID, Secret: &entry.Secrets[0]})
	if err != nil {
		t.Fatal(err)
	}
	spec, err := runtime.containerSpec(entry)
	if err != nil {
		t.Fatal(err)
	}
	if spec.Starter != runtime.Starter || len(spec.SecretMounts) != 1 || spec.SecretMounts[0].Destination != "/.a4s/env/web" {
		t.Fatalf("%+v", spec)
	}
	for name, value := range map[string]any{"spec": spec, "evidence": evidence, "record": entry} {
		if raw, _ := json.Marshal(value); strings.Contains(string(raw), secretValue) {
			t.Errorf("the %s holds the value: %s", name, raw)
		}
	}
	if evidence.Observed["mounted_at"] != "env DB_PASSWORD" {
		t.Errorf("reported as %q", evidence.Observed["mounted_at"])
	}
	held, err := os.ReadFile(spec.SecretMounts[0].Source)
	if err != nil || string(held) != `{"DB_PASSWORD":"`+secretValue+`"}` {
		t.Errorf("the container finds %q, %v", held, err)
	}

	runtime.Starter = ""
	if _, err := runtime.containerSpec(entry); err == nil || !strings.Contains(err.Error(), "which this node cannot set") {
		t.Errorf("starts without the variable: %v", err)
	}
}

// Another choice from the same file is another secret.
func TestMountIsRepeatedOnlyForTheSame(t *testing.T) {
	files, version, _ := fakeSops(t, `{"A":"1","B":"2"}`, 0)
	secrets, err := NewSecrets(&FileBroker{Sops: files}, filepath.Join(t.TempDir(), "secrets"))
	if err != nil {
		t.Fatal(err)
	}
	mount := func(ref control.SecretRef) (string, bool) {
		t.Helper()
		ref.Name, ref.Version = "web", version
		mounted, err := secrets.Mount(t.Context(), "web-0", ref)
		if err != nil {
			t.Fatal(err)
		}
		held, _ := os.ReadFile(mounted.Path)
		return string(held), mounted.AlreadyMounted
	}
	for _, step := range []struct {
		ref      control.SecretRef
		want     string
		repeated bool
	}{
		{control.SecretRef{Key: "A", MountPath: "/run/a"}, "1", false},
		{control.SecretRef{Key: "A", MountPath: "/run/a"}, "1", true},
		{control.SecretRef{Key: "B", MountPath: "/run/a"}, "2", false},
		{control.SecretRef{Env: []string{"A"}}, `{"A":"1"}`, false},
		{control.SecretRef{Env: []string{"A", "B"}}, `{"A":"1","B":"2"}`, false},
	} {
		if held, repeated := mount(step.ref); held != step.want || repeated != step.repeated {
			t.Errorf("%+v: got %q, repeated %t", step.ref, held, repeated)
		}
	}
}

// The spec of a container that uses none of this keeps its fingerprint. With another
// one, the first crash after an upgrade would throw away what the container wrote.
func TestSpecWithoutVariablesIsUnchanged(t *testing.T) {
	raw, err := json.Marshal(ContainerSpec{SecretMounts: []SecretMountSpec{{Source: "/a", Destination: "/b"}}})
	if err != nil || strings.Contains(string(raw), "Starter") {
		t.Fatalf("%s, %v", raw, err)
	}
}

// sendingSecret is a server and a node, where the server has an encrypted file.
func sendingSecret(t *testing.T) (*roundTrip, control.Action, string) {
	t.Helper()
	trip := newRoundTrip(t)
	t.Cleanup(trip.stop)
	trip.executor.Files = &secretfile.Store{Dir: filepath.Join(t.TempDir(), "server")}
	version, err := trip.executor.Files.Put([]byte(encrypted))
	if err != nil {
		t.Fatal(err)
	}
	files, _, _ := fakeSops(t, `{"A":"`+secretValue+`"}`, 0)
	files.Files.Dir = filepath.Join(t.TempDir(), "node")
	secrets, err := NewSecrets(&FileBroker{Sops: files}, filepath.Join(t.TempDir(), "secrets"))
	if err != nil {
		t.Fatal(err)
	}
	trip.dispatcher.Files = &files.Files
	trip.dispatcher.Runtime = &CompositeRuntime{
		Containers: NewContainerRuntime(trip.backend), Secrets: secrets}
	return trip, control.Action{ID: "mount", Kind: control.ActionMountSecret, Target: "web-0", Workload: "web", Node: "base",
		Secret: &control.SecretRef{Name: "web", Version: version, Env: []string{"A"}}}, files.Files.Dir
}

// Nobody carries the file to the node: it comes with the action that needs it, and stays
// for the time after a reboot.
func TestSecretFileComesWithTheAction(t *testing.T) {
	trip, action, kept := sendingSecret(t)
	evidence, err := trip.executor.Execute(action)
	if err != nil {
		t.Fatal(err)
	}
	if evidence.Observed["version"] != action.Secret.Version {
		t.Fatalf("%+v", evidence)
	}
	if _, err := (secretfile.Store{Dir: kept}).Get(action.Secret.Version); err != nil {
		t.Fatalf("the node does not keep it: %v", err)
	}

	// A server that lost it still gets what the node has.
	trip.executor.Files = &secretfile.Store{Dir: t.TempDir()}
	action.ID, action.Target = "mount-1", "web-1"
	if _, err := trip.executor.Execute(action); err != nil {
		t.Fatal(err)
	}
	action.ID, action.Target = "mount-2", "web-2"
	action.Secret = &control.SecretRef{Name: "web", Version: control.SecretFileVersion([]byte("x")), Env: []string{"A"}}
	if _, err := trip.executor.Execute(action); err == nil || !strings.Contains(err.Error(), "this secret file is not here") {
		t.Fatalf("got %v", err)
	}
}

// The file is not signed. The action is, and it names the digest.
func TestNodeTakesOnlyTheFileThatIsNamed(t *testing.T) {
	trip, action, kept := sendingSecret(t)
	other := []byte(strings.Replace(encrypted, "web", "bad", 1))
	send := func(name string, action control.Action, file []byte, want string) {
		t.Helper()
		action.ID = name
		trip.executor.Transport = replacing{trip.executor.Transport, file}
		if _, err := trip.executor.Execute(action); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: got %v, want %q", name, err, want)
		}
		trip.executor.Transport = trip.executor.Transport.(replacing).Transport
	}
	send("another", action, other, "another file than it names")
	send("unasked", control.Action{Kind: control.ActionStopAllocation, Target: "web-0", Node: "base"}, other, "another file than it names")
	if held, _ := os.ReadDir(kept); len(held) != 0 {
		t.Errorf("the node kept %d files", len(held))
	}
	plain := []byte("password: hunter2\n")
	action.Secret = &control.SecretRef{Name: "web", Version: control.SecretFileVersion(plain), Env: []string{"A"}}
	send("plain", action, plain, "not encrypted with sops")
	trip.dispatcher.Files = nil
	action.Secret.Version = control.SecretFileVersion([]byte(encrypted))
	send("nowhere", action, []byte(encrypted), "takes no secret files")
}

// replacing is a way to the node on which somebody puts in another file.
type replacing struct {
	Transport
	file []byte
}

func (r replacing) Send(signed SignedAction) (DispatchResponse, error) {
	signed.File = r.file
	return r.Transport.Send(signed)
}
