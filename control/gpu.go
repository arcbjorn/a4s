package control

import (
	"cmp"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
)

// Graphics processors.
//
// A processor and memory are amounts, and any part of them is as good as another. A GPU is a
// thing with a name: a copy gets this one and not that one, and whoever reads the history has
// to be able to say which. So the plan names the devices, the kernel checks that they are free,
// and the node looks once more before it hands them over.
//
// Devices have the names that their vendor gives them in the files of the Container Device
// Interface (CDI), such as nvidia.com/gpu=0. What such a device consists of, which files of the
// driver and which nodes in /dev, is in those files on the node, and nobody here needs to know.

// GPURequest says which graphics processors one copy gets.
type GPURequest struct {
	// Count is how many.
	Count int `json:"count"`
	// Kind is whose they are, such as "nvidia.com/gpu" or "amd.com/gpu". An image is made for one
	// of them as a rule. Without it any will do, and all of them are of the same kind.
	Kind string `json:"kind,omitempty"`
	// MemoryMB is how much memory each of them has to have, in megabytes. With `shared` it is how
	// much the copy takes of each.
	MemoryMB int `json:"memory_mb,omitempty"`
	// Shared lets other copies that say so too use the same ones at the same time, as long as what
	// they all take fits. That is counted and not enforced: a GPU does not keep a program from
	// using more. Without it the copy has them alone.
	Shared bool `json:"shared,omitempty"`
}

// GPU is one that a node has and may hand out, as its operator says in the inventory.
type GPU struct {
	// Device is its name by CDI, such as nvidia.com/gpu=0.
	Device string `json:"device"`
	// MemoryMB is its memory. Without it nothing that asks for some goes there.
	MemoryMB int `json:"memory_mb,omitempty"`
}

// Kind is the vendor and class of the device: its name up to the equals sign.
func (g GPU) Kind() string {
	kind, _, _ := strings.Cut(g.Device, "=")
	return kind
}

const (
	maxGPUs        = 64
	maxGPUMemoryMB = 1 << 24
	gpuKind        = `[A-Za-z](?:[A-Za-z0-9_.-]*[A-Za-z0-9])?/[A-Za-z](?:[A-Za-z0-9_.-]*[A-Za-z0-9])?`
)

var (
	gpuKindPattern   = regexp.MustCompile(`^` + gpuKind + `$`)
	gpuDevicePattern = regexp.MustCompile(`^` + gpuKind + `=[A-Za-z0-9](?:[A-Za-z0-9_.:-]*[A-Za-z0-9])?$`)
)

// ValidateGPUDevice checks the name of a device.
func ValidateGPUDevice(device string) error {
	if !gpuDevicePattern.MatchString(device) {
		return fmt.Errorf("GPU %q is not a name like nvidia.com/gpu=0", device)
	}
	if strings.HasSuffix(device, "=all") {
		return fmt.Errorf("GPU %q stands for all of them, and each has to be named to be counted", device)
	}
	return nil
}

func (r *GPURequest) validate() error {
	switch {
	case r == nil:
		return nil
	case r.Count < 1 || r.Count > maxGPUs:
		return fmt.Errorf("gpu: count must be between 1 and %d", maxGPUs)
	case r.Kind != "" && !gpuKindPattern.MatchString(r.Kind):
		return fmt.Errorf("gpu: kind %q is not one like nvidia.com/gpu", r.Kind)
	case r.MemoryMB < 0 || r.MemoryMB > maxGPUMemoryMB:
		return fmt.Errorf("gpu: memory_mb must be between 0 and %d", maxGPUMemoryMB)
	case r.Shared && r.MemoryMB == 0:
		return errors.New("gpu: shared needs memory_mb, or nobody knows how many fit on one")
	}
	return nil
}

// validateGPUs checks what a workload says about GPUs, in both of its forms.
func validateGPUs(w WorkloadSpec) error {
	if !w.Grouped() {
		return w.GPU.validate()
	}
	if w.GPU != nil {
		return errors.New("a workload with containers has its gpu in one of them, and not beside them")
	}
	for _, step := range w.Init {
		if step.GPU != nil {
			return fmt.Errorf("init step %q cannot have a gpu: only a container that goes on running can", step.Name)
		}
	}
	holder := ""
	for _, container := range w.Containers {
		if container.GPU == nil {
			continue
		}
		if holder != "" {
			return fmt.Errorf("containers %q and %q both ask for a gpu, and only one of a copy can", holder, container.Name)
		}
		if err := container.GPU.validate(); err != nil {
			return fmt.Errorf("container %q: %w", container.Name, err)
		}
		holder = container.Name
	}
	return nil
}

func validateNodeGPUs(node Node) error {
	seen := make(map[string]bool, len(node.GPUs))
	for _, gpu := range node.GPUs {
		if err := ValidateGPUDevice(gpu.Device); err != nil {
			return fmt.Errorf("node %q: %w", node.ID, err)
		}
		if gpu.MemoryMB < 0 || gpu.MemoryMB > maxGPUMemoryMB {
			return fmt.Errorf("node %q: memory_mb of GPU %q must be between 0 and %d", node.ID, gpu.Device, maxGPUMemoryMB)
		}
		if seen[gpu.Device] {
			return fmt.Errorf("node %q has GPU %q twice", node.ID, gpu.Device)
		}
		seen[gpu.Device] = true
	}
	return nil
}

// gpu is what the containers of a group ask for together: what the one of them does that asks.
func (g ContainerGroup) gpu() *GPURequest {
	for _, container := range g.Containers {
		if container.GPU != nil {
			return container.GPU
		}
	}
	return nil
}

// clone copies a request, for an action or a record that outlives the goal it came from.
func (r *GPURequest) clone() *GPURequest {
	if r == nil {
		return nil
	}
	copied := *r
	return &copied
}

func sameGPUs(a, b *GPURequest) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

// observeGPUs adds to the evidence of a new copy which GPUs it was given, and on what terms.
func observeGPUs(observed map[string]string, action Action) {
	if action.GPU == nil {
		return
	}
	observed["devices"] = strings.Join(action.Devices, "\n")
	if action.GPU.Kind != "" {
		observed["gpu_kind"] = action.GPU.Kind
	}
	if action.GPU.MemoryMB > 0 {
		observed["gpu_memory_mb"] = fmt.Sprint(action.GPU.MemoryMB)
	}
	if action.GPU.Shared {
		observed["gpu_shared"] = "true"
	}
}

func observedGPUs(evidence Evidence) (*GPURequest, []string) {
	devices := splitLines(evidence.Observed["devices"])
	if len(devices) == 0 {
		return nil, nil
	}
	return &GPURequest{
		Count: len(devices), Kind: evidence.Observed["gpu_kind"],
		MemoryMB: observedInt(evidence, "gpu_memory_mb"), Shared: evidence.Observed["gpu_shared"] == "true",
	}, devices
}

// gpuClaim is what a copy is about to take: one that another goal's plan makes, or one that
// comes earlier in the same plan.
type gpuClaim struct {
	node, holder string
	request      GPURequest
	devices      []string
}

// claimingGPUs returns the world with GPUs taken by a copy that is not in it yet.
func (w World) claimingGPUs(node, holder string, request *GPURequest, devices []string) World {
	if request != nil {
		w.gpuClaims = append(slices.Clip(w.gpuClaims), gpuClaim{node, holder, *request, devices})
	}
	return w
}

// gpuUse is what is taken of one GPU.
type gpuUse struct {
	alone    string
	sharers  []string
	memoryMB int
}

// gpusHeld says of every GPU of a node who has it. Copies that a node may still be running
// after others took their place have theirs until the node has removed them.
func (w World) gpusHeld(node string) map[string]gpuUse {
	held := make(map[string]gpuUse)
	take := func(holder string, request GPURequest, devices []string) {
		for _, device := range devices {
			use := held[device]
			if request.Shared {
				use.sharers, use.memoryMB = append(use.sharers, holder), use.memoryMB+request.MemoryMB
			} else {
				use.alone = holder
			}
			held[device] = use
		}
	}
	for _, copies := range []map[string]*Allocation{w.Allocations, w.Abandoned} {
		for _, key := range sortedNames(copies) {
			if each := copies[key]; each.Node == node && each.GPU != nil {
				take(each.ID, *each.GPU, each.Devices)
			}
		}
	}
	for _, claim := range w.gpuClaims {
		if claim.node == node {
			take(claim.holder, claim.request, claim.devices)
		}
	}
	return held
}

// gpuRoom reports why a GPU is not for this request.
func gpuRoom(request GPURequest, gpu GPU, use gpuUse) error {
	switch {
	case request.Kind != "" && request.Kind != gpu.Kind():
		return fmt.Errorf("%s is not of kind %s", gpu.Device, request.Kind)
	case use.alone != "":
		return fmt.Errorf("%s has %s alone", use.alone, gpu.Device)
	case !request.Shared && len(use.sharers) > 0:
		return fmt.Errorf("%s is shared by %s", gpu.Device, strings.Join(use.sharers, ", "))
	case request.MemoryMB > 0 && gpu.MemoryMB == 0:
		return fmt.Errorf("the inventory does not say how much memory %s has", gpu.Device)
	case request.MemoryMB > gpu.MemoryMB-use.memoryMB && request.MemoryMB > 0:
		return fmt.Errorf("%s has %d of %d MB left", gpu.Device, gpu.MemoryMB-use.memoryMB, gpu.MemoryMB)
	}
	return nil
}

// NoGPU says why a node has none for a workload.
type NoGPU struct {
	Workload, Node string
	Why            []string
}

func (e *NoGPU) Error() string {
	if len(e.Why) == 0 {
		return fmt.Sprintf("workload %q needs a GPU, and node %q has none in the inventory", e.Workload, e.Node)
	}
	return fmt.Sprintf("node %q has no GPU left for workload %q: %s", e.Node, e.Workload, strings.Join(e.Why, "; "))
}

// pickGPUs chooses the devices a copy of the workload gets on a node.
//
// It takes the smallest that will do, so that a large one is there for whoever needs it. One
// that is shared goes where others share already, for the same reason.
func (w World) pickGPUs(workload WorkloadSpec, node Node) ([]string, error) {
	request := workload.effective().GPU
	if request == nil {
		return nil, nil
	}
	held := w.gpusHeld(node.ID)
	var kinds, why []string
	free := make(map[string][]GPU)
	for _, gpu := range node.GPUs {
		if err := gpuRoom(*request, gpu, held[gpu.Device]); err != nil {
			why = append(why, err.Error())
			continue
		}
		if len(free[gpu.Kind()]) == 0 {
			kinds = append(kinds, gpu.Kind())
		}
		free[gpu.Kind()] = append(free[gpu.Kind()], gpu)
	}
	for _, kind := range kinds {
		choice := free[kind]
		if len(choice) < request.Count {
			why = append(why, fmt.Sprintf("only %d of %s are free, and it needs %d", len(choice), kind, request.Count))
			continue
		}
		// In the order of the inventory where nothing else decides.
		slices.SortStableFunc(choice, func(a, b GPU) int {
			unsharedA, unsharedB := len(held[a.Device].sharers) == 0, len(held[b.Device].sharers) == 0
			if unsharedA != unsharedB {
				if unsharedA {
					return 1
				}
				return -1
			}
			return cmp.Compare(a.MemoryMB-held[a.Device].memoryMB, b.MemoryMB-held[b.Device].memoryMB)
		})
		devices := make([]string, request.Count)
		for i := range devices {
			devices[i] = choice[i].Device
		}
		return devices, nil
	}
	return nil, &NoGPU{Workload: workload.Name, Node: node.ID, Why: why}
}

// checkGPUs is the kernel's own look at the devices an agent chose. Which of several that fit
// does not matter to it.
func checkGPUs(goal Goal, world World, node Node, action Action) error {
	request := goal.Workload.GPU
	if !sameGPUs(action.GPU, request) {
		return errors.New("gpu differs from goal")
	}
	if request == nil {
		if len(action.Devices) > 0 {
			return errors.New("the goal asks for no gpu")
		}
		return nil
	}
	if len(action.Devices) != request.Count {
		return fmt.Errorf("the goal asks for %d GPUs, and the plan names %d", request.Count, len(action.Devices))
	}
	held := world.gpusHeld(action.Node)
	kind := ""
	for i, device := range action.Devices {
		if slices.Contains(action.Devices[:i], device) {
			return fmt.Errorf("GPU %q is named twice", device)
		}
		at := slices.IndexFunc(node.GPUs, func(gpu GPU) bool { return gpu.Device == device })
		if at < 0 {
			return fmt.Errorf("node %q has no GPU %q in the inventory", action.Node, device)
		}
		gpu := node.GPUs[at]
		if err := gpuRoom(*request, gpu, held[device]); err != nil {
			return fmt.Errorf("node %q: %w", action.Node, err)
		}
		if kind = cmp.Or(kind, gpu.Kind()); gpu.Kind() != kind {
			return fmt.Errorf("the GPUs are of two kinds, %s and %s", kind, gpu.Kind())
		}
	}
	return nil
}

// GPUHolders names the copies that have each GPU of a node.
func GPUHolders(world World, node string) map[string][]string {
	holders := make(map[string][]string)
	for device, use := range world.gpusHeld(node) {
		if use.alone != "" {
			holders[device] = append(holders[device], use.alone)
		}
		holders[device] = append(holders[device], use.sharers...)
	}
	return holders
}

// PlaceGPUs tries to give all these workloads the GPUs they ask for on nodes that have nothing
// else to do, and returns why the first one that is left without cannot have any. It is for
// checking goals before they are submitted.
func PlaceGPUs(world World, goals []Goal) error {
	type wish struct {
		goal    Goal
		request GPURequest
	}
	var wishes []wish
	for _, goal := range goals {
		goal = goal.Effective()
		if goal.Workload.GPU == nil {
			continue
		}
		for range goal.Workload.Replicas {
			wishes = append(wishes, wish{goal, *goal.Workload.GPU})
		}
	}
	// Whoever is hardest to please comes first: several at once, then alone, then the most memory.
	slices.SortStableFunc(wishes, func(a, b wish) int {
		if a.request.Shared != b.request.Shared {
			if a.request.Shared {
				return 1
			}
			return -1
		}
		return cmp.Or(cmp.Compare(b.request.Count, a.request.Count), cmp.Compare(b.request.MemoryMB, a.request.MemoryMB))
	})
	empty := World{Nodes: world.Nodes}
next:
	for _, each := range wishes {
		var refused error = &NoGPU{Workload: each.goal.Workload.Name, Node: "any"}
		for _, id := range sortedNames(empty.Nodes) {
			node := empty.Nodes[id]
			if !nodeAllowed(each.goal.Constraints, *node) {
				continue
			}
			devices, err := empty.pickGPUs(each.goal.Workload, *node)
			if err == nil {
				empty = empty.claimingGPUs(id, each.goal.Workload.Name, &each.request, devices)
				continue next
			}
			refused = err
		}
		return refused
	}
	return nil
}
