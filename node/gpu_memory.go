package node

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// How much memory a GPU has is not in the files of its vendor. It is asked once, when a host is
// set up, and written into the inventory. Where nobody knows, a person can say it there.

// askNVIDIA has the tool of the driver say how much memory each of its GPUs has.
var askNVIDIA = func() (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "nvidia-smi", "--query-gpu=index,uuid,memory.total", "--format=csv,noheader,nounits").Output()
	return string(out), err
}

// renderNodes is where the kernel says something about the nodes in /dev/dri.
var renderNodes = "/sys/class/drm"

// MeasureGPUs fills in the memory of those where it can be found out.
func MeasureGPUs(found []FoundGPU) {
	var nvidia map[string]int
	for i := range found {
		_, name, _ := strings.Cut(found[i].Device, "=")
		if strings.HasPrefix(found[i].Device, "nvidia.com/") {
			if nvidia == nil {
				nvidia = memoryOfNVIDIA()
			}
			found[i].MemoryMB = nvidia[name]
			continue
		}
		for _, path := range found[i].paths {
			if memory := memoryOfRenderNode(filepath.Base(path)); memory > 0 {
				found[i].MemoryMB = memory
			}
		}
	}
}

// memoryOfNVIDIA returns megabytes by index and by serial. A part of a GPU has neither.
func memoryOfNVIDIA() map[string]int {
	memory := make(map[string]int)
	said, err := askNVIDIA()
	if err != nil {
		return memory
	}
	for _, line := range strings.Split(said, "\n") {
		fields := strings.Split(line, ",")
		if len(fields) != 3 {
			continue
		}
		megabytes, err := strconv.Atoi(strings.TrimSpace(fields[2]))
		if err != nil {
			continue
		}
		memory[strings.TrimSpace(fields[0])], memory[strings.TrimSpace(fields[1])] = megabytes, megabytes
	}
	return memory
}

// memoryOfRenderNode reads what the driver of AMD says of a node such as renderD128.
func memoryOfRenderNode(name string) int {
	if !strings.HasPrefix(name, "renderD") {
		return 0
	}
	raw, err := os.ReadFile(filepath.Join(renderNodes, name, "device", "mem_info_vram_total"))
	if err != nil {
		return 0
	}
	bytes, err := strconv.ParseInt(strings.TrimSpace(string(raw)), 10, 64)
	if err != nil {
		return 0
	}
	return int(bytes >> 20)
}
