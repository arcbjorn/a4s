//go:build linux

package node

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	types100 "github.com/containernetworking/cni/pkg/types/100"
	"github.com/containernetworking/cni/pkg/version"
)

// fakePlugins behaves like the bridge and host-local plugins where it matters:
// addresses are remembered on disk across a reboot, one container cannot hold
// two, and a check needs the result of the add.
type fakePlugins struct {
	version.PluginDecoder
	addresses map[string]string
	calls     []string
	failAdd   string
	failDel   bool
	noAddress bool
	// renamed is what udev does: these interfaces have another hardware address
	// than the add reported.
	renamed map[string]bool
}

// hardware is the address an interface has now, or had when it was added.
func (f *fakePlugins) hardware(name string, now bool) string {
	if now && f.renamed[name] {
		return "8a:00:00:00:00:01"
	}
	return "8e:00:00:00:00:01"
}

func (f *fakePlugins) FindInPath(plugin string, _ []string) (string, error) { return plugin, nil }

func (f *fakePlugins) ExecPlugin(_ context.Context, plugin string, stdin []byte, environ []string) ([]byte, error) {
	env := map[string]string{}
	for _, entry := range environ {
		key, value, _ := strings.Cut(entry, "=")
		if strings.HasPrefix(key, "CNI_") {
			env[key] = value
		}
	}
	command, id := env["CNI_COMMAND"], env["CNI_CONTAINERID"]
	f.calls = append(f.calls, command+" "+plugin)
	var config struct {
		PrevResult json.RawMessage `json:"prevResult"`
	}
	if err := json.Unmarshal(stdin, &config); err != nil {
		return nil, err
	}
	switch command {
	case "VERSION":
		return []byte(`{"cniVersion":"1.0.0","supportedVersions":["0.4.0","1.0.0"]}`), nil
	case "DEL":
		if f.failDel {
			return nil, errors.New("plugin is broken")
		}
		delete(f.addresses, id)
		return nil, nil
	case "CHECK":
		if len(config.PrevResult) == 0 {
			return nil, errors.New("required prevResult missing")
		}
		var result types100.Result
		if err := json.Unmarshal(config.PrevResult, &result); err != nil {
			return nil, err
		}
		if len(result.Interfaces) != 3 || len(result.IPs) != 1 {
			return nil, fmt.Errorf("incomplete result %s", config.PrevResult)
		}
		for _, held := range result.Interfaces {
			if held.Mac != "" && held.Mac != f.hardware(held.Name, true) {
				return nil, fmt.Errorf("Interface %s Mac doesn't match: %s not found", held.Name, held.Mac)
			}
			if held.Mac == "" && held.Sandbox != "" {
				return nil, fmt.Errorf("nobody compares %s", held.Name)
			}
		}
		return nil, nil
	}
	if plugin == f.failAdd {
		return nil, errors.New("plugin is broken")
	}
	if plugin != "bridge" {
		// A chained plugin passes on what it was given.
		if len(config.PrevResult) == 0 {
			return nil, errors.New("chained plugin got no result")
		}
		return config.PrevResult, nil
	}
	if f.addresses[id] != "" {
		return nil, fmt.Errorf("%s has been allocated to %s, duplicate allocation is not allowed", f.addresses[id], id)
	}
	if f.noAddress {
		return []byte(`{"cniVersion":"1.0.0"}`), nil
	}
	address := ""
	for _, arg := range strings.Split(env["CNI_ARGS"], ";") {
		if value, ok := strings.CutPrefix(arg, "IP="); ok {
			address = value
		}
	}
	taken := func(candidate string) bool {
		for _, used := range f.addresses {
			if used == candidate {
				return true
			}
		}
		return false
	}
	if address != "" && taken(address) {
		return nil, fmt.Errorf("requested IP address %s is not available", address)
	}
	for next := 2; address == ""; next++ {
		if candidate := fmt.Sprintf("10.42.0.%d", next); !taken(candidate) {
			address = candidate
		}
	}
	f.addresses[id] = address
	return []byte(fmt.Sprintf(`{"cniVersion":"1.0.0",
		"interfaces":[{"name":"a4s0","mac":%[3]q},{"name":"veth1","mac":%[3]q},{"name":"eth0","mac":%[3]q,"sandbox":%[1]q}],
		"ips":[{"address":"%[2]s/24","gateway":"10.42.0.1","interface":2}]}`,
		env["CNI_NETNS"], address, f.hardware("", false))), nil
}

type fakeNamespaces map[string]bool

func (f fakeNamespaces) Create(path string) error { f[path] = true; return nil }
func (f fakeNamespaces) Alive(path string) bool   { return f[path] }
func (f fakeNamespaces) Remove(path string) error { delete(f, path); return nil }

type cniRig struct {
	t          *testing.T
	plugins    *fakePlugins
	namespaces fakeNamespaces
	config     CNIConfig
	network    *Network
}

func newCNIRig(t *testing.T) *cniRig {
	t.Helper()
	r := &cniRig{t: t, plugins: &fakePlugins{addresses: map[string]string{}}, namespaces: fakeNamespaces{}}
	r.config.ConfDir = t.TempDir()
	r.reboot()
	return r
}

// restart opens the adapter again, as a new node process does.
func (r *cniRig) restart() {
	r.t.Helper()
	network, err := openCNI(r.config, r.namespaces, r.plugins)
	if err != nil {
		r.t.Fatal(err)
	}
	r.network = network
}

// reboot loses the namespaces and the kept results. Addresses are on disk.
func (r *cniRig) reboot() {
	r.t.Helper()
	clear(r.namespaces)
	run := r.t.TempDir()
	r.config.NamespaceDir, r.config.CacheDir = filepath.Join(run, "netns"), filepath.Join(run, "cni")
	r.restart()
}

func (r *cniRig) attach(allocation, address string) NetworkAttachment {
	r.t.Helper()
	attachment, err := r.network.backend.Attach(context.Background(), NetworkRequest{Allocation: allocation, Address: address})
	if err != nil {
		r.t.Fatal(err)
	}
	return attachment
}

func TestCNIAttachIsKeptAcrossNodeRestart(t *testing.T) {
	r := newCNIRig(t)
	first := r.attach("web-0", "")
	if first.Address != "10.42.0.2" || first.Interface != "eth0" || first.AlreadyAttached || !r.namespaces.Alive(first.Namespace) {
		t.Fatalf("unexpected attachment %+v", first)
	}
	r.restart()
	checked, err := r.network.Attachment(context.Background(), "web-0")
	if err != nil || checked.Address != first.Address || checked.Namespace != first.Namespace {
		t.Fatalf("a restarted node lost the attachment: %+v, %v", checked, err)
	}
	if again := r.attach("web-0", ""); !again.AlreadyAttached || again.Address != first.Address {
		t.Fatalf("a replayed attach made a new attachment: %+v", again)
	}
	if other := r.attach("web-1", ""); other.Address == first.Address || other.Namespace == first.Namespace {
		t.Fatalf("two allocations share a network: %+v", other)
	}
}

// systemd-udevd gives a new interface another hardware address a moment after it was
// made. A copy on a real server could not be started for as long as that was held
// against its network, which worked.
func TestCNICheckLeavesTheHostsAddressesToTheHost(t *testing.T) {
	r := newCNIRig(t)
	first := r.attach("web-0", "")
	r.plugins.renamed = map[string]bool{"a4s0": true, "veth1": true}
	checked, err := r.network.Attachment(context.Background(), "web-0")
	if err != nil || checked.Address != first.Address {
		t.Fatalf("a working network was refused: %+v, %v", checked, err)
	}
	// Nobody but the plugin changes what is inside the namespace.
	r.plugins.renamed = map[string]bool{"eth0": true}
	if _, err := r.network.Attachment(context.Background(), "web-0"); err == nil || !strings.Contains(err.Error(), "eth0") {
		t.Fatalf("a changed interface inside the namespace went unnoticed: %v", err)
	}
}

func TestWhatIsCheckedIsPassedOnAsItWas(t *testing.T) {
	for given, want := range map[string]string{
		`{"name":"a"}`:                         `{"name":"a"}`,
		`{"name":"a","prevResult":{"ips":[]}}`: `{"name":"a","prevResult":{"ips":[]}}`,
		`{"mtu":9007199254740993,"prevResult":{"interfaces":[{"mac":"1","name":"v","sandbox":""},{"mac":"2","mtu":1,"name":"e","sandbox":"/n"}],"x":1}}`: `{"mtu":9007199254740993,"prevResult":{"interfaces":[{"name":"v","sandbox":""},{"mac":"2","mtu":1,"name":"e","sandbox":"/n"}],"x":1}}`,
	} {
		if got, err := withoutHostAddresses([]byte(given)); err != nil || string(got) != want {
			t.Errorf("%s became %s, %v", given, got, err)
		}
	}
	for _, broken := range []string{`{`, `{"prevResult":3}`, `{"prevResult":{"interfaces":3}}`} {
		if _, err := withoutHostAddresses([]byte(broken)); err == nil {
			t.Errorf("%s was accepted", broken)
		}
	}
}

func TestCNIAttachAfterRebootGivesTheAddressBack(t *testing.T) {
	r := newCNIRig(t)
	r.attach("other-0", "")
	before := r.attach("web-0", "")
	r.reboot()
	if _, err := r.network.Attachment(context.Background(), "web-0"); err == nil {
		t.Fatal("an attachment was reported after its namespace was gone")
	}
	after := r.attach("web-0", before.Address)
	if after.AlreadyAttached || after.Address != before.Address || !r.namespaces.Alive(after.Namespace) {
		t.Fatalf("came back as %+v, was %+v", after, before)
	}
}

// Whatever fails, nothing half made may stay: the retry would take it for a
// finished attachment, or find its address taken.
func TestCNIFailedAttachLeavesNothing(t *testing.T) {
	for name, test := range map[string]struct {
		prepare func(*cniRig)
		address string
		want    string
	}{
		"plugin":     {func(r *cniRig) { r.plugins.failAdd = "bridge" }, "", "plugin is broken"},
		"later one":  {func(r *cniRig) { r.plugins.failAdd = "tuning" }, "", "plugin is broken"},
		"no address": {func(r *cniRig) { r.plugins.noAddress = true }, "", "no IPv4 address"},
		"taken":      {func(r *cniRig) { r.attach("other-0", "") }, "10.42.0.2", "not available"},
	} {
		t.Run(name, func(t *testing.T) {
			r := newCNIRig(t)
			r.writeChain()
			test.prepare(r)
			_, err := r.network.backend.Attach(context.Background(), NetworkRequest{Allocation: "web-0", Address: test.address})
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("want an error about %q, got %v", test.want, err)
			}
			if r.plugins.addresses["web-0"] != "" || r.namespaces.Alive(filepath.Join(r.config.NamespaceDir, "web-0")) {
				t.Fatal("a failed attach left something behind")
			}
			r.plugins.failAdd, r.plugins.noAddress = "", false
			r.attach("web-0", "")
		})
	}
}

func (r *cniRig) writeChain() {
	r.t.Helper()
	list := `{"cniVersion":"1.0.0","name":"a4s0","plugins":[{"type":"bridge"},{"type":"tuning"}]}`
	if err := os.WriteFile(filepath.Join(r.config.ConfDir, "a4s0.conflist"), []byte(list), 0o600); err != nil {
		r.t.Fatal(err)
	}
}

func TestCNIRunsEveryConfiguredPlugin(t *testing.T) {
	r := newCNIRig(t)
	r.writeChain()
	r.attach("web-0", "")
	if _, err := r.network.Attachment(context.Background(), "web-0"); err != nil {
		t.Fatal(err)
	}
	if _, err := r.network.backend.Detach(context.Background(), "web-0"); err != nil {
		t.Fatal(err)
	}
	ran := slices.DeleteFunc(slices.Clone(r.plugins.calls), func(call string) bool { return strings.HasPrefix(call, "VERSION") })
	want := []string{
		// The first teardown clears whatever an earlier attempt left.
		"DEL tuning", "DEL bridge", "ADD bridge", "ADD tuning",
		"CHECK bridge", "CHECK tuning", "DEL tuning", "DEL bridge",
	}
	if !slices.Equal(ran, want) {
		t.Fatalf("ran %q, want %q", ran, want)
	}
}

func TestCNIDetach(t *testing.T) {
	ctx := context.Background()
	r := newCNIRig(t)
	r.attach("web-0", "")
	r.restart()
	for i, want := range []bool{true, false} {
		released, err := r.network.backend.Detach(ctx, "web-0")
		if err != nil || released != want {
			t.Fatalf("detach %d: released %t, %v", i, released, err)
		}
	}
	if len(r.plugins.addresses) != 0 || len(r.namespaces) != 0 {
		t.Fatal("a detach left something behind")
	}

	// After a reboot only the address on disk is left, and it is given back.
	r.attach("web-0", "")
	r.reboot()
	if _, err := r.network.backend.Detach(ctx, "web-0"); err != nil || len(r.plugins.addresses) != 0 {
		t.Fatalf("the address was not given back: %v %v", r.plugins.addresses, err)
	}

	// Broken plugins fail the teardown of a real attachment, and not that of an
	// allocation that never had one.
	r.attach("web-0", "")
	r.plugins.failDel = true
	if _, err := r.network.backend.Detach(ctx, "web-0"); err == nil {
		t.Fatal("a failed teardown was reported as done")
	}
	if _, err := r.network.backend.Detach(ctx, "job-0"); err != nil {
		t.Fatalf("an allocation without a network could not be deleted: %v", err)
	}
}

func TestCNIRefusesUnusableConfiguration(t *testing.T) {
	for name, config := range map[string]CNIConfig{
		"relative namespace directory": {NamespaceDir: "netns"},
		"relative cache directory":     {NamespaceDir: t.TempDir(), CacheDir: "cni"},
		"subnet":                       {NamespaceDir: t.TempDir(), Subnet: "not-a-subnet"},
	} {
		if _, err := openCNI(config, fakeNamespaces{}, &fakePlugins{}); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestNamespaceIsNotAliveForAPlainFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "web-0")
	namespaces := linuxNamespaces{}
	if namespaces.Alive(path) {
		t.Fatal("a missing file is a namespace")
	}
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	// What is left after a reboot when the directory is not on tmpfs.
	if namespaces.Alive(path) {
		t.Fatal("a plain file is a namespace")
	}
	if err := namespaces.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := namespaces.Remove(path); err != nil {
		t.Fatalf("removing one that is gone failed: %v", err)
	}
}
