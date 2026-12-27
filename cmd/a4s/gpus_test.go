package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/arcbjorn/a4s/control"
	"github.com/arcbjorn/a4s/obs"
)

func TestGPUsAreListedForPeopleAndForTheInventory(t *testing.T) {
	directory := t.TempDir()
	if err := os.Chmod(directory, 0o755); err != nil {
		t.Fatal(err)
	}
	if out := mustRun(t, "gpus", "--cdi", directory); !strings.Contains(out, "nvidia-ctk cdi generate") {
		t.Errorf("a host without any: %q", out)
	}
	if out := mustRun(t, "gpus", "--json", "--cdi", directory); out != "[]\n" {
		t.Errorf("and for the inventory: %q", out)
	}
	writeFile(t, filepath.Join(directory, "example.json"), `{"cdiVersion": "0.6.0", "kind": "example.com/gpu", "devices": [
		{"name": "0", "containerEdits": {"deviceNodes": [{"path": "/dev/gpu0", "hostPath": "/dev/null"}]}},
		{"name": "serial-7", "containerEdits": {"deviceNodes": [{"path": "/dev/gpu0", "hostPath": "/dev/null"}]}},
		{"name": "1", "containerEdits": {"deviceNodes": [{"path": "/dev/gpu1", "hostPath": "/dev/zero"}]}}]}`)
	if out := mustRun(t, "gpus", "--cdi", directory); !strings.Contains(out, "example.com/gpu=0   unknown   example.com/gpu=serial-7") {
		t.Errorf("for people:\n%s", out)
	}
	listed := func(only string) []control.GPU {
		t.Helper()
		var gpus []control.GPU
		if err := json.Unmarshal([]byte(mustRun(t, "gpus", "--json", "--cdi", directory, "--only", only)), &gpus); err != nil {
			t.Fatal(err)
		}
		return gpus
	}
	for only, want := range map[string][]control.GPU{
		"auto": {{Device: "example.com/gpu=0"}, {Device: "example.com/gpu=1"}},
		"none": {},
		"example.com/gpu=1,24000 example.com/gpu=serial-7": {{Device: "example.com/gpu=1", MemoryMB: 24000}, {Device: "example.com/gpu=serial-7"}},
	} {
		if got := listed(only); !slices.Equal(got, want) {
			t.Errorf("%s: %+v, want %+v", only, got, want)
		}
	}
	for _, only := range []string{"0", "example.com/gpu=2", "example.com/gpu=0,much", "example.com/gpu=0 example.com/gpu=serial-7", "example.com/gpu=all"} {
		if out, _, err := runCLI(t, "gpus", "--cdi", directory, "--only", only); err == nil {
			t.Errorf("%q was taken: %s", only, out)
		}
	}
}

func TestCheckCountsGPUs(t *testing.T) {
	goal := func(name string, change func(*control.Goal)) goalFile {
		goal := control.Goal{ID: name, Workload: control.WorkloadSpec{Name: name, Replicas: 1, GPU: &control.GPURequest{Count: 1}}}
		change(&goal)
		return goalFile{goal: goal}
	}
	job := func(goal *control.Goal) { goal.Workload.Schedule = &control.Schedule{Cron: "0 1 * * *"} }
	same := func(*control.Goal) {}
	world := control.World{Nodes: map[string]*control.Node{"one": {ID: "one", GPUs: []control.GPU{{Device: "nvidia.com/gpu=0"}}}}}
	for name, each := range map[string]struct {
		goals []goalFile
		want  string
	}{
		"one for one":                {[]goalFile{goal("a", same)}, ""},
		"two for one":                {[]goalFile{goal("a", same), goal("b", same)}, "a has nvidia.com/gpu=0 alone"},
		"a job when it is due":       {[]goalFile{goal("a", same), goal("b", job)}, ""},
		"a job that can never start": {[]goalFile{goal("b", func(g *control.Goal) { job(g); g.Workload.GPU.Count = 2 })}, "needs 2"},
	} {
		var said []string
		for _, each := range checkRoom(each.goals, world) {
			said = append(said, each.Message)
		}
		if got := strings.Join(said, "\n"); each.want == "" && got != "" || !strings.Contains(got, each.want) {
			t.Errorf("%s: %q, want %q", name, got, each.want)
		}
	}
}

func TestMetricsSayWhoHasAGPU(t *testing.T) {
	share := &control.GPURequest{Count: 1, MemoryMB: 1, Shared: true}
	world := control.World{
		Nodes: map[string]*control.Node{"one": {ID: "one", GPUs: []control.GPU{{Device: "nvidia.com/gpu=0"}, {Device: "nvidia.com/gpu=1"}}}},
		Allocations: map[string]*control.Allocation{
			"a-0": {ID: "a-0", Node: "one", GPU: share, Devices: []string{"nvidia.com/gpu=1"}},
			"b-0": {ID: "b-0", Node: "one", GPU: share, Devices: []string{"nvidia.com/gpu=1"}},
		},
	}
	metrics := obs.NewMetrics()
	recordGPUs(metrics, world)
	out := metrics.Text()
	for _, want := range []string{`a4s_gpu_copies{gpu="nvidia.com/gpu=0",node="one"} 0`, `a4s_gpu_copies{gpu="nvidia.com/gpu=1",node="one"} 2`} {
		if !strings.Contains(out, want) {
			t.Errorf("no %s in\n%s", want, out)
		}
	}
}
