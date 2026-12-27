package node

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/opencontainers/runtime-spec/specs-go"

	"github.com/arcbjorn/a4s/control"
)

// The files here are like those of a vendor, and what they describe are harmless devices that
// every host has. That is enough for all that a4s does with a GPU: it never computes on one.
const twoCards = `{"cdiVersion": "0.6.0", "kind": "nvidia.com/gpu",
  "containerEdits": {"env": ["DRIVER=550"], "mounts": [{"hostPath": "/usr/lib/libcuda.so.550", "containerPath": "/usr/lib/libcuda.so.550", "options": ["ro", "bind"]}],
    "hooks": [{"hookName": "createContainer", "path": "/usr/bin/nvidia-cdi-hook", "args": ["nvidia-cdi-hook", "update-ldcache"]}]},
  "devices": [
    {"name": "0", "containerEdits": {"deviceNodes": [{"path": "/dev/nvidia0", "hostPath": "/dev/null"}]}},
    {"name": "GPU-aaa", "containerEdits": {"deviceNodes": [{"path": "/dev/nvidia0", "hostPath": "/dev/null"}]}},
    {"name": "1", "containerEdits": {"deviceNodes": [{"path": "/dev/nvidia1", "hostPath": "/dev/zero"}]}},
    {"name": "all", "containerEdits": {"deviceNodes": [{"path": "/dev/nvidia0", "hostPath": "/dev/null"}, {"path": "/dev/nvidia1", "hostPath": "/dev/zero"}]}}
  ]}`

func cards(t *testing.T, text string) (directory string) {
	t.Helper()
	directory = t.TempDir()
	if err := os.Chmod(directory, 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(directory, "nvidia.json"), text)
	return directory
}

func write(t *testing.T, path, text string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestGPUsOfAHostAreFoundOnce(t *testing.T) {
	directory := cards(t, twoCards)
	write(t, filepath.Join(directory, "amd.json"), `{"cdiVersion": "0.6.0", "kind": "amd.com/gpu", "devices": [
		{"name": "0", "containerEdits": {"deviceNodes": [{"path": "/dev/kfd", "hostPath": "/dev/full"}, {"path": "/dev/dri/renderD128"}]}}]}`)
	write(t, filepath.Join(directory, "card.json"), `{"cdiVersion": "0.6.0", "kind": "example.com/nic", "devices": [
		{"name": "0", "containerEdits": {"deviceNodes": [{"path": "/dev/nic", "hostPath": "/dev/null"}]}}]}`)
	write(t, filepath.Join(directory, "broken.json"), `{`)

	before, nodes := askNVIDIA, renderNodes
	t.Cleanup(func() { askNVIDIA, renderNodes = before, nodes })
	askNVIDIA = func() (string, error) { return "0, GPU-aaa, 24564\n1, GPU-bbb, 8192\nnonsense\n", nil }
	renderNodes = t.TempDir()
	if err := os.MkdirAll(filepath.Join(renderNodes, "renderD128", "device"), 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(renderNodes, "renderD128", "device", "mem_info_vram_total"), "17163091968\n")

	found, err := FindGPUs(directory)
	if err == nil || !strings.Contains(err.Error(), "broken.json") {
		t.Errorf("the damaged file: %v", err)
	}
	MeasureGPUs(found)
	var got []string
	for _, gpu := range found {
		got = append(got, strings.Join(append([]string{gpu.Device, filepath.Base(gpu.File)}, gpu.Also...), " "))
	}
	if want := []string{"amd.com/gpu=0 amd.json", "nvidia.com/gpu=0 nvidia.json nvidia.com/gpu=GPU-aaa", "nvidia.com/gpu=1 nvidia.json"}; !slices.Equal(got, want) {
		t.Errorf("found %q, want %q", got, want)
	}
	if found[0].MemoryMB != 16368 || found[1].MemoryMB != 24564 || found[2].MemoryMB != 8192 {
		t.Errorf("memory %+v", found)
	}
	if none, err := FindGPUs(filepath.Join(directory, "none")); err != nil || len(none) != 0 {
		t.Errorf("a host without: %v, %v", none, err)
	}
}

func TestAContainerGetsWhatTheFilesSay(t *testing.T) {
	directory := cards(t, twoCards)
	gpus := &GPUs{Allowed: []string{"nvidia.com/gpu=0", "nvidia.com/gpu=1"}, Directories: []string{directory}}
	one, err := gpus.Spec([]string{"nvidia.com/gpu=1"})
	if err != nil {
		t.Fatal(err)
	}
	spec := &specs.Spec{
		Process: &specs.Process{User: specs.User{UID: 10001, GID: 10001}, Env: []string{"A=b"}},
		Root:    &specs.Root{Readonly: true}, Linux: &specs.Linux{},
	}
	if err := withGPUs(one)(context.Background(), nil, nil, spec); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(spec.Process.Env, []string{"A=b", "DRIVER=550"}) || len(spec.Mounts) != 1 || len(spec.Hooks.CreateContainer) != 1 {
		t.Errorf("env %q, mounts %+v, hooks %+v", spec.Process.Env, spec.Mounts, spec.Hooks)
	}
	// One device and not the other, for whoever the process runs as, and allowed by the cgroup.
	if len(spec.Linux.Devices) != 1 || spec.Linux.Devices[0].Path != "/dev/nvidia1" || *spec.Linux.Devices[0].UID != 10001 || spec.Linux.Devices[0].Minor != 5 {
		t.Errorf("devices %+v", spec.Linux.Devices)
	}
	if rules := spec.Linux.Resources.Devices; len(rules) != 1 || !rules[0].Allow || *rules[0].Minor != 5 {
		t.Errorf("rules %+v", rules)
	}

	// Another driver makes it another container, and one that is being built does not mix both.
	write(t, filepath.Join(directory, "nvidia.json"), strings.ReplaceAll(twoCards, "550", "560"))
	after, err := gpus.Spec([]string{"nvidia.com/gpu=1"})
	if err != nil {
		t.Fatal(err)
	}
	if (ContainerSpec{GPU: one}).Fingerprint() == (ContainerSpec{GPU: after}).Fingerprint() {
		t.Error("nobody sees that the driver is another one")
	}
	if err := withGPUs(one)(context.Background(), nil, nil, &specs.Spec{}); err == nil || !strings.Contains(err.Error(), "just changed") {
		t.Errorf("err %v", err)
	}
}

func TestANodeHandsOutOnlyWhatItMay(t *testing.T) {
	directory := cards(t, twoCards)
	gpus := &GPUs{Allowed: []string{"nvidia.com/gpu=0", "nvidia.com/gpu=7"}, Directories: []string{directory}}
	for device, want := range map[string]string{
		"nvidia.com/gpu=0": "", "nvidia.com/gpu=1": "does not hand out", "nvidia.com/gpu=7": "no file in",
	} {
		if _, err := gpus.Spec([]string{device}); want == "" && err != nil || want != "" && (err == nil || !strings.Contains(err.Error(), want)) {
			t.Errorf("%s: %v, want %q", device, err, want)
		}
	}
	if _, err := (*GPUs)(nil).Spec([]string{"nvidia.com/gpu=0"}); err == nil {
		t.Error("a node without any handed one out")
	}
	for _, path := range []string{filepath.Join(directory, "nvidia.json"), directory} {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(path, 0o777); err != nil {
			t.Fatal(err)
		}
		if _, err := gpus.Spec([]string{"nvidia.com/gpu=0"}); err == nil || !strings.Contains(err.Error(), "runs as root") {
			t.Errorf("%s can be written by everybody, and is believed: %v", path, err)
		}
		if err := os.Chmod(path, info.Mode()); err != nil {
			t.Fatal(err)
		}
	}
}

func gpuAction(id string, request control.GPURequest, devices ...string) control.Action {
	return control.Action{Kind: control.ActionCreateAllocation, Target: id, Workload: id, Image: testImage,
		Resources: control.Resources{CPUMillis: 100, MemoryMB: 128}, GPU: &request, Devices: devices}
}

// A server with an old view of things must not get one GPU into two containers.
func TestANodeGivesAGPUAwayOnce(t *testing.T) {
	alone, shared := control.GPURequest{Count: 1}, control.GPURequest{Count: 1, MemoryMB: 1000, Shared: true}
	first, second := "nvidia.com/gpu=0", "nvidia.com/gpu=1"
	runtime := NewContainerRuntime(&fakeBackend{})
	runtime.GPUs = &GPUs{Allowed: []string{first, second}, Directories: []string{cards(t, twoCards)}}
	kept := []DesiredAllocation{{ID: "old-0", GPU: &alone, Devices: []string{second}}}
	runtime.Records = func() []DesiredAllocation { return kept }
	for _, step := range []struct {
		action control.Action
		want   string
	}{
		{gpuAction("a-0", shared, first), ""},
		{gpuAction("a-0", shared, first), ""}, // the answer to the first one was lost
		{gpuAction("b-0", shared, first), ""},
		{gpuAction("c-0", alone, first), "still held by \"a-0\""},
		{gpuAction("c-0", alone, second), "still held by \"old-0\""}, // from before a restart
		{gpuAction("c-0", control.GPURequest{Count: 2}, first), "was given 1"},
		{gpuAction("c-0", alone, "nvidia.com/gpu=9"), "does not hand out"},
	} {
		_, err := runtime.Execute(context.Background(), step.action)
		if step.want == "" && err != nil || step.want != "" && (err == nil || !strings.Contains(err.Error(), step.want)) {
			t.Errorf("%s gets %v: %v, want %q", step.action.Target, step.action.Devices, err, step.want)
		}
	}
	kept = nil
	if _, err := runtime.Execute(context.Background(), gpuAction("c-0", alone, second)); err != nil {
		t.Errorf("one that was given back: %v", err)
	}
}

// A reboot is when drivers change, and the files are only written again some time after it.
func TestAfterARebootTheContainerFitsTheDriver(t *testing.T) {
	directory := cards(t, twoCards)
	n := newLaunchNode(t)
	open := func() {
		n.runtime.Containers.GPUs = &GPUs{Allowed: []string{"nvidia.com/gpu=0"}, Directories: []string{directory}}
		n.runtime.Containers.Records = n.desired.List
	}
	open()
	create := gpuAction("web-0", control.GPURequest{Count: 1}, "nvidia.com/gpu=0")
	create.Workload, create.Port = "web", 8080
	for _, action := range []control.Action{create, {Kind: control.ActionAttachNetwork, Workload: "web", Port: 8080}, startWeb} {
		if err := n.dispatch(action); err != nil {
			t.Fatalf("%s: %v", action.Kind, err)
		}
	}
	before := n.backend.created.GPU
	if before == nil || !reflect.DeepEqual(before.Devices, []string{"nvidia.com/gpu=0"}) {
		t.Fatalf("the container has %+v", before)
	}

	if err := os.Remove(filepath.Join(directory, "nvidia.json")); err != nil {
		t.Fatal(err)
	}
	n.reboot()
	open()
	starts := n.backend.starts
	n.reconcile()
	if n.backend.starts != starts {
		t.Error("it was started without its GPU")
	}
	write(t, filepath.Join(directory, "nvidia.json"), strings.ReplaceAll(twoCards, "550", "560"))
	n.reconcile()
	if n.backend.starts != starts+1 || n.backend.created.GPU.Edits == before.Edits {
		t.Errorf("%d starts, and the container is for the driver from before: %t", n.backend.starts-starts, n.backend.created.GPU.Edits == before.Edits)
	}
}
