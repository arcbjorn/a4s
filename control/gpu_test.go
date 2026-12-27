package control

import (
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"
)

const card = "nvidia.com/gpu="

func gpuWorld(gpus ...GPU) World {
	world := spreadWorld(map[string]string{"a": ""})
	world.Nodes["a"].GPUs = gpus
	return world
}

func gpuGoal(name string, request GPURequest) Goal {
	goal := spreadGoal(1, 0)
	goal.ID, goal.Workload.Name, goal.Workload.GPU = name, name, &request
	return goal
}

// devices says who has what, as holder=device, by the world.
func devices(world World) []string {
	var has []string
	for _, id := range sortedNames(world.Allocations) {
		for _, device := range world.Allocations[id].Devices {
			has = append(has, id+" "+strings.TrimPrefix(device, card))
		}
	}
	return has
}

func TestEveryCopyGetsAGPUOfItsOwn(t *testing.T) {
	h := newLossHarness(t, gpuGoal("one", GPURequest{Count: 1}), gpuWorld(GPU{Device: card + "0"}, GPU{Device: card + "1"}))
	run := func(goal Goal) error {
		h.goal = goal
		return h.pass(t, 2*time.Minute)
	}
	expect := func(when string, want ...string) {
		t.Helper()
		if got := devices(h.world()); !slices.Equal(got, want) {
			t.Fatalf("%s: %q, want %q", when, got, want)
		}
	}
	for _, name := range []string{"one", "two"} {
		if err := run(gpuGoal(name, GPURequest{Count: 1})); err != nil {
			t.Fatal(err)
		}
	}
	expect("two goals", "one-0 0", "two-0 1")

	if err := run(gpuGoal("three", GPURequest{Count: 1})); err == nil {
		t.Error("there was a GPU for a third one")
	}
	why := LogDiagnoser{}.Diagnose("three", h.engine.Events, h.world()).String()
	for _, want := range []string{"one-0 has nvidia.com/gpu=0 alone", "two-0 has nvidia.com/gpu=1 alone", "a4s gpus says"} {
		if !strings.Contains(why, want) {
			t.Errorf("the diagnosis does not say %q:\n%s", want, why)
		}
	}
	if err := run(recoveryGoal(1, 0)); err != nil {
		t.Errorf("a workload without one: %v", err)
	}
	expect("nobody else got one", "one-0 0", "two-0 1")

	// The next version finds no other GPU, so the one before gives up its own first.
	next := gpuGoal("one", GPURequest{Count: 1})
	next.Workload.Image = version(1)
	if err := run(next); err != nil {
		t.Fatal(err)
	}
	expect("after an update", "one-0 0", "two-0 1")
	if h.world().Allocations["one-0"].Image != version(1) {
		t.Error("the update did not happen")
	}

	// History says the same after a restart of the server.
	projector, err := NewDurableProjector(h.base, evidenceSource(h.engine.Events))
	if err != nil {
		t.Fatal(err)
	}
	if got := devices(projector.World()); !slices.Equal(got, []string{"one-0 0", "two-0 1"}) {
		t.Errorf("history says %q", got)
	}
}

// With a GPU to spare, a model goes on answering while its next version loads.
func TestTheNextVersionStartsOnAnotherGPU(t *testing.T) {
	goal := gpuGoal("web", GPURequest{Count: 1})
	v := newVisited(t, goal, gpuWorld(GPU{Device: card + "0"}, GPU{Device: card + "1"}))
	if err := v.pass(t, 2*time.Minute); err != nil {
		t.Fatal(err)
	}
	v.goal.Workload.Image, v.missed = version(1), nil
	if err := v.pass(t, 5*time.Minute); err != nil {
		t.Fatal(err)
	}
	if len(v.missed) > 0 || v.most != 2 {
		t.Errorf("%d copies at most, and requests failed at %q", v.most, v.missed)
	}
}

func TestWhichGPUIsTaken(t *testing.T) {
	small, large, other := GPU{card + "0", 8000}, GPU{card + "1", 24000}, GPU{"amd.com/gpu=0", 16000}
	unknown := GPU{Device: card + "9"}
	had := func(name string, request GPURequest, devices ...string) World {
		return World{}.claimingGPUs("a", name, &request, devices)
	}
	sharing := GPURequest{Count: 1, MemoryMB: 6000, Shared: true}
	for name, each := range map[string]struct {
		gpus    []GPU
		held    World
		request GPURequest
		want    string
		why     string
	}{
		"the smallest that is free":       {[]GPU{large, small}, World{}, GPURequest{Count: 1}, card + "0", ""},
		"one that is large enough":        {[]GPU{small, large}, World{}, GPURequest{Count: 1, MemoryMB: 20000}, card + "1", ""},
		"none is large enough":            {[]GPU{small}, World{}, GPURequest{Count: 1, MemoryMB: 20000}, "", "has 8000 of 8000 MB left"},
		"nobody knows how large":          {[]GPU{unknown}, World{}, GPURequest{Count: 1, MemoryMB: 1}, "", "does not say how much memory"},
		"one without a size will do":      {[]GPU{unknown}, World{}, GPURequest{Count: 1}, card + "9", ""},
		"of a kind":                       {[]GPU{small, other}, World{}, GPURequest{Count: 1, Kind: "amd.com/gpu"}, "amd.com/gpu=0", ""},
		"of a kind that is not there":     {[]GPU{small}, World{}, GPURequest{Count: 1, Kind: "amd.com/gpu"}, "", "not of kind"},
		"two at once":                     {[]GPU{small, other, large}, World{}, GPURequest{Count: 2}, card + "0 " + card + "1", ""},
		"two of different kinds":          {[]GPU{small, other}, World{}, GPURequest{Count: 2}, "", "only 1 of nvidia.com/gpu are free"},
		"somebody has it alone":           {[]GPU{small}, had("x-0", GPURequest{Count: 1}, card+"0"), GPURequest{Count: 1}, "", "x-0 has nvidia.com/gpu=0 alone"},
		"alone means from sharers too":    {[]GPU{small}, had("x-0", GPURequest{Count: 1}, card+"0"), sharing, "", "x-0 has nvidia.com/gpu=0 alone"},
		"and sharers keep it from others": {[]GPU{small}, had("x-0", sharing, card+"0"), GPURequest{Count: 1}, "", "is shared by x-0"},
		"next to who shares":              {[]GPU{small, large}, had("x-0", sharing, card+"1"), sharing, card + "1", ""},
		"unless that is full":             {[]GPU{small, large}, had("x-0", sharing, card+"0"), sharing, card + "1", ""},
		"sharers fill it":                 {[]GPU{small}, had("x-0", sharing, card+"0"), sharing, "", "has 2000 of 8000 MB left"},
		"there is none":                   {nil, World{}, GPURequest{Count: 1}, "", "has none in the inventory"},
	} {
		t.Run(name, func(t *testing.T) {
			world, goal := gpuWorld(each.gpus...), gpuGoal("model", each.request)
			world.gpuClaims = each.held.gpuClaims
			got, err := world.pickGPUs(goal.Workload, *world.Nodes["a"])
			if strings.Join(got, " ") != each.want {
				t.Errorf("it gets %q, want %q", got, each.want)
			}
			if each.why != "" && (err == nil || !strings.Contains(err.Error(), each.why)) {
				t.Errorf("it hears %v", err)
			}
			if each.want != "" {
				action := Action{Node: "a", GPU: &each.request, Devices: got}
				if err := checkGPUs(goal, world, *world.Nodes["a"], action); err != nil {
					t.Errorf("the kernel refuses that: %v", err)
				}
			}
		})
	}
}

func TestTheKernelLooksAtTheGPUsItself(t *testing.T) {
	world := gpuWorld(GPU{card + "0", 8000}, GPU{card + "1", 8000}, GPU{"amd.com/gpu=0", 8000})
	world = world.claimingGPUs("a", "other-0", &GPURequest{Count: 1}, []string{card + "1"})
	two := GPURequest{Count: 2}
	for name, each := range map[string]struct {
		wants, says *GPURequest
		devices     []string
		want        string
	}{
		"nothing, for a goal without":   {nil, nil, nil, ""},
		"one that nobody asked for":     {nil, nil, []string{card + "0"}, "asks for no gpu"},
		"none, although asked":          {&GPURequest{Count: 1}, &GPURequest{Count: 1}, nil, "the plan names 0"},
		"another request":               {&GPURequest{Count: 1}, &GPURequest{Count: 1, Shared: true, MemoryMB: 1}, []string{card + "0"}, "differs from goal"},
		"one that is taken":             {&GPURequest{Count: 1}, &GPURequest{Count: 1}, []string{card + "1"}, "other-0 has"},
		"one that is not there":         {&GPURequest{Count: 1}, &GPURequest{Count: 1}, []string{card + "7"}, "no GPU \"nvidia.com/gpu=7\""},
		"the same one twice":            {&two, &two, []string{card + "0", card + "0"}, "named twice"},
		"two that do not work together": {&two, &two, []string{card + "0", "amd.com/gpu=0"}, "two kinds"},
	} {
		t.Run(name, func(t *testing.T) {
			goal := gpuGoal("model", GPURequest{})
			goal.Workload.GPU = each.wants
			err := checkGPUs(goal, world, *world.Nodes["a"], Action{Node: "a", GPU: each.says, Devices: each.devices})
			if each.want == "" && err != nil || each.want != "" && (err == nil || !strings.Contains(err.Error(), each.want)) {
				t.Errorf("it says %v, want %q", err, each.want)
			}
		})
	}
}

func TestAGPUIsAskedForInAWayThatCanBeMeant(t *testing.T) {
	for text, want := range map[string]string{
		`{"count": 1}`: "", `{"count": 2, "kind": "amd.com/gpu", "memory_mb": 8000}`: "", `{"count": 1, "memory_mb": 1, "shared": true}`: "",
		`{}`: "count must be", `{"count": 65}`: "count must be", `{"count": 1, "shared": true}`: "shared needs memory_mb",
		`{"count": 1, "kind": "nvidia"}`: "not one like", `{"count": 1, "kind": "nvidia.com/gpu=0"}`: "not one like", `{"count": 1, "memory_mb": -1}`: "memory_mb must be",
	} {
		var request GPURequest
		if err := json.Unmarshal([]byte(text), &request); err != nil {
			t.Fatal(err)
		}
		scenario := Scenario{Goal: gpuGoal("model", request), World: gpuWorld()}
		if err := scenario.NormalizeAndValidate(); want == "" && err != nil || want != "" && (err == nil || !strings.Contains(err.Error(), want)) {
			t.Errorf("%s: %v, want %q", text, err, want)
		}
	}
	for _, device := range []string{card + "0", card + "0:1", card + "GPU-8a7", "intel.com/gpu=card0"} {
		if err := (&World{Nodes: gpuWorld(GPU{Device: device}).Nodes}).validate(); err != nil {
			t.Errorf("%s: %v", device, err)
		}
	}
	for _, gpus := range [][]GPU{{{Device: "0"}}, {{Device: card + "all"}}, {{Device: card}}, {{Device: card + "0"}, {Device: card + "0"}}, {{card + "0", -1}}, {{Device: card + "0 1"}}} {
		if err := (&World{Nodes: gpuWorld(gpus...).Nodes}).validate(); err == nil {
			t.Errorf("an inventory with %v was taken", gpus)
		}
	}
}

func TestOneContainerOfACopyHasTheGPU(t *testing.T) {
	scenario := groupScenario(t)
	w := &scenario.Goal.Workload
	w.Containers[1].GPU = &GPURequest{Count: 1}
	if err := scenario.NormalizeAndValidate(); err != nil {
		t.Fatal(err)
	}
	if got := w.effective().effective().GPU; got == nil || got.Count != 1 {
		t.Errorf("the copy asks for %+v", got)
	}
	for name, change := range map[string]func(*WorkloadSpec){
		"beside the containers":  func(w *WorkloadSpec) { w.GPU = &GPURequest{Count: 1} },
		"in two of them":         func(w *WorkloadSpec) { w.Containers[0].GPU = &GPURequest{Count: 1} },
		"in an init step":        func(w *WorkloadSpec) { w.Init[0].GPU = &GPURequest{Count: 1} },
		"in a way that is wrong": func(w *WorkloadSpec) { w.Containers[1].GPU = &GPURequest{} },
	} {
		wrong := groupScenario(t)
		wrong.Goal.Workload.Containers[1].GPU = &GPURequest{Count: 1}
		change(&wrong.Goal.Workload)
		if err := wrong.NormalizeAndValidate(); err == nil {
			t.Errorf("a gpu %s was taken", name)
		}
	}
}

// A copy on a node that nobody hears from may still be computing. Its GPU stays its own until
// the node is back and has removed it.
func TestALostNodeKeepsItsGPUs(t *testing.T) {
	world := spreadWorld(map[string]string{"a": "", "b": ""})
	world.Nodes["a"].GPUs, world.Nodes["b"].GPUs = []GPU{{Device: card + "0"}}, []GPU{{Device: card + "0"}}
	h := newLossHarness(t, gpuGoal("model", GPURequest{Count: 1}), world)
	if err := h.pass(t, time.Minute); err != nil {
		t.Fatal(err)
	}
	h.want(t, "at first", "a/model-0")
	h.lose(t, "a")
	if err := h.pass(t, 10*time.Minute); err != nil {
		t.Fatal(err)
	}
	h.want(t, "after the loss", "a/model-0", "b/model-0")
	if holders := GPUHolders(h.world(), "a"); !slices.Equal(holders[card+"0"], []string{"model-0"}) {
		t.Errorf("the lost node's GPU belongs to %v", holders)
	}
	h.restore(t, "a")
	if err := h.pass(t, 10*time.Minute); err != nil {
		t.Fatal(err)
	}
	h.want(t, "once it is back", "b/model-0")
	if holders := GPUHolders(h.world(), "a"); len(holders) != 0 {
		t.Errorf("it still belongs to %v", holders)
	}
}

// Two goals that decide at the same time do not count on the same GPU.
func TestAGPUThatIsPromisedIsTaken(t *testing.T) {
	leases := &LeaseManager{}
	request := GPURequest{Count: 1}
	leases.reserve("lease", "first", []Action{{Kind: ActionCreateAllocation, Target: "first-0", Node: "a", GPU: &request, Devices: []string{card + "0"}}})
	world := gpuWorld(GPU{Device: card + "0"})
	leases.reserved("second", &world)
	if _, err := world.pickGPUs(gpuGoal("second", request).Workload, *world.Nodes["a"]); err == nil || !strings.Contains(err.Error(), "first-0 has") {
		t.Errorf("the second goal hears %v", err)
	}
	world = gpuWorld(GPU{Device: card + "0"})
	leases.reserved("first", &world)
	if _, err := world.pickGPUs(gpuGoal("first", request).Workload, *world.Nodes["a"]); err != nil {
		t.Errorf("its own claim stands in its way: %v", err)
	}
}

func TestSeveralCopiesInOnePlanGetSeveralGPUs(t *testing.T) {
	goal := gpuGoal("model", GPURequest{Count: 1})
	goal.Workload.Replicas = 3
	h := newLossHarness(t, goal, gpuWorld(GPU{Device: card + "0"}, GPU{Device: card + "1"}))
	if err := h.pass(t, 5*time.Minute); err == nil {
		t.Error("three copies are met with two GPUs")
	}
	if got := devices(h.world()); !slices.Equal(got, []string{"model-0 0", "model-1 1"}) {
		t.Errorf("they have %q", got)
	}
}

// A node of an older version answers and says nothing about GPUs. Its copy would run without.
func TestACopyWithoutItsGPUIsNotTaken(t *testing.T) {
	action := Action{Kind: ActionCreateAllocation, Target: "model-0", Node: "a", GPU: &GPURequest{Count: 1}, Devices: []string{card + "0"}}
	evidence := Evidence{Kind: EvidenceAllocationCreated, Target: "model-0", Observed: map[string]string{}}
	if err := AdmitActionEvidence(action, evidence); err == nil || !strings.Contains(err.Error(), "another version") {
		t.Errorf("err %v", err)
	}
	ObserveLaunch(evidence.Observed, action)
	if err := AdmitActionEvidence(action, evidence); err != nil {
		t.Error(err)
	}
}

func TestGoalsThatWantTooManyGPUs(t *testing.T) {
	world := gpuWorld(GPU{card + "0", 24000}, GPU{card + "1", 8000})
	sharing := func(name string, memory int) Goal {
		return gpuGoal(name, GPURequest{Count: 1, MemoryMB: memory, Shared: true})
	}
	if err := PlaceGPUs(world, []Goal{sharing("a", 6000), sharing("b", 12000), sharing("c", 10000), recoveryGoal(1, 0)}); err != nil {
		t.Error(err)
	}
	if err := PlaceGPUs(world, []Goal{sharing("a", 6000), sharing("b", 20000), gpuGoal("c", GPURequest{Count: 1})}); err == nil {
		t.Error("three goals fit on GPUs for two")
	}
	elsewhere := gpuGoal("c", GPURequest{Count: 1})
	elsewhere.Constraints.AllowedNodes = []string{"b"}
	if err := PlaceGPUs(world, []Goal{elsewhere}); err == nil {
		t.Error("a goal for a node that is not there has a GPU")
	}
}

// Whatever is asked for and taken away in whatever order, no GPU has two owners, and those that
// share one never take more than it has.
func TestGPUsAreNeverGivenTwice(t *testing.T) {
	eachSeed(t, 200, func(t *testing.T, seed int64) {
		random := rand.New(rand.NewPCG(uint64(seed), 7))
		var gpus []GPU
		for i := range 1 + random.IntN(4) {
			gpus = append(gpus, GPU{fmt.Sprintf("%s%d", card, i), 8000 * (1 + random.IntN(3))})
		}
		world := gpuWorld(gpus...)
		size := map[string]int{}
		for _, gpu := range gpus {
			size[gpu.Device] = gpu.MemoryMB
		}
		for step := range 60 {
			if id := fmt.Sprintf("m%d-0", random.IntN(12)); world.Allocations[id] != nil && random.IntN(2) == 0 {
				delete(world.Allocations, id)
				continue
			}
			name := fmt.Sprintf("m%d", step)
			request := GPURequest{Count: 1 + random.IntN(2), MemoryMB: 2000 * random.IntN(6)}
			request.Shared = request.MemoryMB > 0 && random.IntN(3) > 0
			goal := gpuGoal(name, request)
			action := Action{Kind: ActionCreateAllocation, Target: name + "-0", Workload: name, Node: "a", GPU: &request}
			// Half of the time the choice is a bad one, and the kernel has to see it.
			if random.IntN(2) == 0 {
				for range request.Count {
					action.Devices = append(action.Devices, gpus[random.IntN(len(gpus))].Device)
				}
			} else if picked, err := world.pickGPUs(goal.Workload, *world.Nodes["a"]); err == nil {
				action.Devices = picked
			}
			if checkGPUs(goal, world, *world.Nodes["a"], action) != nil {
				continue
			}
			if err := simulateAction(&world, action); err != nil {
				t.Fatal(err)
			}
			alone, shared, memory := map[string]int{}, map[string]int{}, map[string]int{}
			for _, held := range world.Allocations {
				for _, device := range held.Devices {
					if held.GPU.Shared {
						shared[device]++
						memory[device] += held.GPU.MemoryMB
					} else {
						alone[device]++
					}
				}
			}
			for device := range size {
				if alone[device] > 1 || alone[device] == 1 && shared[device] > 0 || memory[device] > size[device] {
					t.Fatalf("step %d: %s has %d owners and %d sharers with %d of %d MB", step, device, alone[device], shared[device], memory[device], size[device])
				}
			}
		}
	})
}
