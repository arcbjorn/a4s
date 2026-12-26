package node

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/arcbjorn/a4s/control"
)

// commanded is a backend that runs commands, which this one only writes down.
type commanded struct {
	fakeBackend
	id      string
	command []string
	code    uint32
}

func (c *commanded) Command(_ context.Context, id string, command []string) (uint32, error) {
	c.id, c.command = id, command
	return c.code, nil
}

func checkedGroup() *control.ContainerGroup {
	return &control.ContainerGroup{Containers: []control.WorkloadContainer{{
		Name: "web", Ready: &control.ProbeSpec{Kind: control.ProbeExec, Command: []string{"/bin/check"}},
	}, {Name: "side"}}}
}

func TestOnlyTheCommandOfTheCopyIsRun(t *testing.T) {
	backend := &commanded{fakeBackend: fakeBackend{state: BackendState{Exists: true, Running: true, PID: 7}}}
	runtime := NewContainerRuntime(backend)
	entries := map[string]DesiredAllocation{
		"web-0":   {ID: "web-0", Group: checkedGroup()},
		"plain-0": {ID: "plain-0", Group: &control.ContainerGroup{Containers: []control.WorkloadContainer{{Name: "web"}}}},
	}
	runtime.Record = func(id string) (DesiredAllocation, bool) { entry, known := entries[id]; return entry, known }
	observer := NewRuntimeObserver(runtime)
	for code, want := range map[uint32]bool{0: true, 1: false} {
		backend.code = code
		ready, observed, err := observer.ObserveReadiness(control.ProbeTarget{Allocation: "web-0", Kind: control.ProbeExec})
		if err != nil || ready != want || observed["exit_code"] == "" {
			t.Errorf("code %d: ready %v, %v, %v", code, ready, observed, err)
		}
	}
	if backend.id != "web-0.web" || !slices.Equal(backend.command, []string{"/bin/check"}) {
		t.Errorf("ran %v in %s", backend.command, backend.id)
	}
	// Whoever asks for a command that the copy was not made with gets none.
	backend.command = nil
	for _, id := range []string{"plain-0", "gone-0"} {
		if ready, _, err := observer.ObserveReadiness(control.ProbeTarget{Allocation: id, Kind: control.ProbeExec}); err == nil || ready || backend.command != nil {
			t.Errorf("%s: ready %v, %v, ran %v", id, ready, err, backend.command)
		}
	}
}

func TestLeadingPorts(t *testing.T) {
	script, err := RenderLeads("172.30.42.7", []control.ServicePort{{Port: 80, To: 3000}, {Port: 443, To: 3001}})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"ip daddr 172.30.42.7 tcp dport 80 redirect to :3000", "tcp dport 443 redirect to :3001", "hook prerouting", "hook output"} {
		if !strings.Contains(script, want) {
			t.Errorf("no %q in\n%s", want, script)
		}
	}
	if _, err := RenderLeads("172.30.42.7; flush ruleset", nil); err == nil {
		t.Error("something else than an address was taken")
	}
	nft, err := exec.LookPath("nft")
	if err != nil || os.Geteuid() != 0 {
		t.Skip("whether nft takes it needs nft and root")
	}
	check := exec.Command("unshare", "-n", nft, "-c", "-f", "-")
	check.Stdin = strings.NewReader(script)
	if out, err := check.CombinedOutput(); err != nil {
		t.Errorf("nft: %v: %s", err, out)
	}
}

func TestFurtherNamesAreAnswered(t *testing.T) {
	resolver := NewResolver("one")
	resolver.zone.Aliases = map[string]string{"web.shop.svc.cluster.local": "shop-web"}
	resolver.zone.Records = map[string][]control.ResolvedEndpoint{"shop-web.a4s.internal": {{Address: "172.30.42.7", Local: true}}}
	for _, name := range []string{"web.shop.svc.cluster.local", "WEB.shop.svc.cluster.local.", "shop-web.a4s.internal"} {
		if got := resolver.Lookup(name); !slices.Equal(got, []string{"172.30.42.7"}) {
			t.Errorf("%s is %v", name, got)
		}
	}
	if got := resolver.Lookup("other.shop.svc.cluster.local"); got != nil {
		t.Errorf("an unknown name is %v", got)
	}
	// A name of the cluster never goes to the internet to be looked up.
	for name, ours := range map[string]bool{"other.shop.svc.cluster.local": true, "cluster.local": true, "example.com": false, "notcluster.local": false} {
		if inServiceZone(name) != ours {
			t.Errorf("%s: ours is %v", name, !ours)
		}
	}
}

func TestScratchOfACopy(t *testing.T) {
	root := t.TempDir()
	runtime := NewContainerRuntime(&fakeBackend{})
	runtime.ScratchRoot, runtime.FileRoot = filepath.Join(root, "scratch"), filepath.Join(root, "files")
	entry := DesiredAllocation{ID: "web-0", Address: "172.30.42.7", Group: &control.ContainerGroup{Scratch: []control.ScratchVolume{{Name: "shared", OnDisk: true}}}}
	for _, container := range []string{"web", "side"} {
		spec := ContainerSpec{ID: "web-0." + container}
		if err := runtime.addMount(&spec, entry, control.ContainerMount{Scratch: "shared", Path: "/shared"}, nil); err != nil {
			t.Fatal(err)
		}
		if spec.VolumeMounts[0].Source != filepath.Join(root, "scratch/web-0/shared") {
			t.Errorf("%s has %s", container, spec.VolumeMounts[0].Source)
		}
	}
	spec := ContainerSpec{ID: "web-0.web"}
	if err := runtime.addMount(&spec, entry, control.ContainerMount{Scratch: "shared", Path: "/part", SubPath: "a"}, nil); err != nil {
		t.Fatal(err)
	}
	if len(spec.Parts) != 1 || spec.Parts[0].Within != filepath.Join(root, "scratch/web-0/shared") || spec.VolumeMounts[0].Source != spec.Parts[0].Bound {
		t.Errorf("parts %+v, mounts %+v", spec.Parts, spec.VolumeMounts)
	}
	if err := runtime.removeScratch("web-0"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, "scratch/web-0")); !os.IsNotExist(err) {
		t.Errorf("it is still there: %v", err)
	}
	for _, id := range []string{"", "..", "a/b"} {
		if err := runtime.removeScratch(id); err == nil {
			t.Errorf("%q was removed", id)
		}
	}
	runtime.NodeID = "one"
	for from, want := range map[string]string{control.EnvFromCopy: "web-0", control.EnvFromAddress: "172.30.42.7", control.EnvFromNode: "one", control.EnvFromNothing: ""} {
		if got, err := runtime.valueOf(entry, control.ContainerEnv{Name: "X", From: from}); err != nil || got != want {
			t.Errorf("%s is %q, %v", from, got, err)
		}
	}
}

func TestADirectoryLikeAVolumeOfKubernetes(t *testing.T) {
	root := t.TempDir()
	runtime := NewContainerRuntime(&fakeBackend{})
	runtime.FileRoot = root
	entry := DesiredAllocation{ID: "web-0", Group: &control.ContainerGroup{Configs: []control.Config{
		{Name: "conf", Content: "listen 80"}, {Name: "run", Content: "#!/bin/sh", Executable: true}}}}
	mount := control.ContainerMount{Path: "/etc/app", Files: []control.MountedFile{{Name: "app.conf", Config: "conf"}, {Name: "bin/run", Config: "run"}}}
	add := func() (ContainerSpec, error) {
		spec := ContainerSpec{ID: "web-0.web"}
		err := runtime.addMount(&spec, entry, mount, nil)
		return spec, err
	}
	if err := os.MkdirAll(filepath.Join(root, "web-0"), 0o700); err != nil {
		t.Fatal(err)
	}
	spec, err := add()
	if err != nil {
		t.Fatal(err)
	}
	place := spec.FileMounts[0].Source
	if !spec.FileMounts[0].Executable {
		t.Error("the script cannot be started")
	}
	for name, want := range map[string]string{"app.conf": "listen 80", "bin/run": "#!/bin/sh"} {
		if raw, err := os.ReadFile(filepath.Join(place, name)); err != nil || string(raw) != want {
			t.Errorf("%s: %q, %v", name, raw, err)
		}
	}
	for link, to := range map[string]string{"app.conf": "..data/app.conf", "bin": "..data/bin", "..data": "..files"} {
		if got, err := os.Readlink(filepath.Join(place, link)); err != nil || got != to {
			t.Errorf("%s leads to %q, %v", link, got, err)
		}
	}
	if info, err := os.Stat(filepath.Join(place, "bin/run")); err != nil || info.Mode().Perm() != 0o555 {
		t.Errorf("the script: %v, %v", info.Mode(), err)
	}
	// A container that runs has it open, so it stays the same one.
	before, _ := os.Stat(place)
	if _, err := add(); err != nil {
		t.Fatal(err)
	}
	if after, _ := os.Stat(place); !os.SameFile(before, after) {
		t.Error("it was made anew under a container that runs")
	}
	if err := writeDirectory(filepath.Join(root, "x"), []fileContent{{name: "../out"}}); err == nil {
		t.Error("a file was written outside")
	}
	if _, err := contentsOf(entry, control.ContainerMount{Files: []control.MountedFile{{Name: "a", Secret: "login"}}}, nil); err == nil {
		t.Error("a secret was made up")
	}
}
