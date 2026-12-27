package node

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/containerd/containerd/v2/core/containers"
	"github.com/containerd/containerd/v2/pkg/oci"
	specs "github.com/opencontainers/runtime-spec/specs-go"
	"tags.cncf.io/container-device-interface/pkg/cdi"

	"github.com/arcbjorn/a4s/control"
)

// Graphics processors.
//
// What a container needs to use one is up to the vendor: some nodes in /dev, the libraries that
// belong to the driver of the host, a hook that runs before the container does. The vendor's
// toolkit writes that into files of the Container Device Interface (CDI), and a4s puts what is in
// them into the container. It knows no vendor.
//
// Those files change with the driver, and what is in them can have other numbers after every
// boot. So they are read again for each start, and a digest of what they say is part of what a
// container is recognized by: one that was built for the driver from before is built anew.

// GPUDirectories are where vendors put their files. Those of the second one count when both
// describe the same device. It is empty after a boot until they are written again.
var GPUDirectories = []string{"/etc/cdi", "/var/run/cdi"}

// GPUs hands out the graphics processors of this node.
type GPUs struct {
	// Allowed are the devices that containers may get here, whatever the server says.
	Allowed []string
	// Directories are read for what the devices consist of. Empty means GPUDirectories.
	Directories []string
}

// GPUSpec is what a container gets for its GPUs.
type GPUSpec struct {
	Devices     []string
	Directories []string
	// Edits is the digest of what the files said when the spec was made.
	Edits string
}

// Spec looks up devices, and refuses what this node does not hand out or cannot describe.
func (g *GPUs) Spec(devices []string) (*GPUSpec, error) {
	if g == nil || len(g.Allowed) == 0 {
		return nil, errors.New("this node hands out no GPUs, see --gpus")
	}
	for _, device := range devices {
		if !slices.Contains(g.Allowed, device) {
			return nil, fmt.Errorf("this node does not hand out GPU %s, see --gpus", device)
		}
	}
	spec := &GPUSpec{Devices: slices.Clone(devices), Directories: g.directories()}
	_, edits, err := readGPUs(spec)
	spec.Edits = edits
	return spec, err
}

func (g *GPUs) directories() []string {
	if g == nil || len(g.Directories) == 0 {
		return slices.Clone(GPUDirectories)
	}
	return slices.Clone(g.Directories)
}

func openGPUFiles(directories []string) (*cdi.Cache, error) {
	cache, err := cdi.NewCache(cdi.WithAutoRefresh(false), cdi.WithSpecDirs(directories...))
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", strings.Join(directories, " and "), err)
	}
	return cache, nil
}

// readGPUs returns the files as they are now, and the digest of what they put into a container
// for these devices. The numbers of the devices on this host are part of that.
func readGPUs(gpu *GPUSpec) (*cdi.Cache, string, error) {
	cache, err := openGPUFiles(gpu.Directories)
	if err != nil {
		return nil, "", err
	}
	for _, name := range gpu.Devices {
		device := cache.GetDevice(name)
		if device == nil {
			err := fmt.Errorf("no file in %s describes GPU %s", strings.Join(gpu.Directories, " or "), name)
			return nil, "", errors.Join(append([]error{err}, fileErrors(cache)...)...)
		}
		if err := onlyRootWrites(device.GetSpec().GetPath()); err != nil {
			return nil, "", fmt.Errorf("GPU %s: %w", name, err)
		}
	}
	said := &specs.Spec{}
	if _, err := cache.InjectDevices(said, gpu.Devices...); err != nil {
		return nil, "", fmt.Errorf("GPU %s: %w", strings.Join(gpu.Devices, ", "), err)
	}
	raw, err := json.Marshal(said)
	if err != nil {
		return nil, "", err
	}
	sum := sha256.Sum256(raw)
	return cache, hex.EncodeToString(sum[:]), nil
}

func fileErrors(cache *cdi.Cache) []error {
	found := cache.GetErrors()
	var all []error
	for _, path := range slices.Sorted(maps.Keys(found)) {
		all = append(all, fmt.Errorf("%s: %w", path, errors.Join(found[path]...)))
	}
	return all
}

// onlyRootWrites refuses a file that others could have written. What is in it runs as root on
// the host, before the container starts.
func onlyRootWrites(path string) error {
	for _, each := range []string{path, filepath.Dir(path)} {
		info, err := os.Stat(each)
		if err != nil {
			return err
		}
		stat, known := info.Sys().(*syscall.Stat_t)
		if !known || stat.Uid != 0 && int(stat.Uid) != os.Geteuid() || info.Mode().Perm()&0o022 != 0 {
			return fmt.Errorf("%s can be written by others than root, and what is in it runs as root", each)
		}
	}
	return nil
}

// withGPUs puts the devices into a container. It comes after everything else: files of the
// driver can add variables, mounts, groups and hooks, and nothing may take them away again.
func withGPUs(gpu *GPUSpec) oci.SpecOpts {
	return func(_ context.Context, _ oci.Client, _ *containers.Container, spec *oci.Spec) error {
		cache, edits, err := readGPUs(gpu)
		if err != nil {
			return err
		}
		if edits != gpu.Edits {
			return errors.New("the files that describe its GPUs have just changed")
		}
		if _, err := cache.InjectDevices(spec, gpu.Devices...); err != nil {
			return fmt.Errorf("GPU %s: %w", strings.Join(gpu.Devices, ", "), err)
		}
		return nil
	}
}

// gpuSpec is what an allocation gets for the GPUs that the server chose for it.
func (r *ContainerRuntime) gpuSpec(entry DesiredAllocation) (*GPUSpec, error) {
	if entry.GPU == nil && len(entry.Devices) == 0 {
		return nil, nil
	}
	if entry.GPU == nil || entry.GPU.Count != len(entry.Devices) {
		return nil, fmt.Errorf("it asks for GPUs and was given %d", len(entry.Devices))
	}
	return r.GPUs.Spec(entry.Devices)
}

// admitGPUs refuses a copy whose GPUs this node cannot give it.
//
// The kernel has counted them already. The node looks once more at what it holds itself: a
// server whose view is behind would give a GPU to two copies, and each would find out when its
// memory is gone.
func (r *ContainerRuntime) admitGPUs(entry DesiredAllocation) error {
	if spec, err := r.gpuSpec(entry); err != nil || spec == nil {
		return err
	}
	for _, other := range r.others(entry.ID) {
		if other.GPU == nil || other.GPU.Shared && entry.GPU.Shared {
			continue
		}
		for _, device := range entry.Devices {
			if slices.Contains(other.Devices, device) {
				return fmt.Errorf("GPU %s is still held by %q", device, other.ID)
			}
		}
	}
	return nil
}

// others are the allocations this node knows, but for one.
func (r *ContainerRuntime) others(id string) []DesiredAllocation {
	known := make(map[string]DesiredAllocation)
	r.mu.Lock()
	for each, entry := range r.reserved {
		known[each] = entry
	}
	r.mu.Unlock()
	if r.Records != nil {
		// What was there before this process started, and it is right where both know one.
		for _, entry := range r.Records() {
			known[entry.ID] = entry
		}
	}
	delete(known, id)
	entries := make([]DesiredAllocation, 0, len(known))
	for _, each := range slices.Sorted(maps.Keys(known)) {
		entries = append(entries, known[each])
	}
	return entries
}

// FoundGPU is one that the files on this host describe.
type FoundGPU struct {
	control.GPU
	// Also are its other names, and File is what describes it.
	Also []string
	File string
	// paths are its nodes in /dev.
	paths []string
}

// FindGPUs lists the GPUs of this host. One can have several names, by its number and by its
// serial, and there is a name for all of them together: each is listed once, and that one is not.
func FindGPUs(directories ...string) ([]FoundGPU, error) {
	if len(directories) == 0 {
		directories = GPUDirectories
	}
	cache, err := openGPUFiles(directories)
	if err != nil {
		return nil, err
	}
	var found []FoundGPU
	at := make(map[string]int)
	names := cache.ListDevices()
	// The shortest name of each is the one it goes by.
	slices.SortFunc(names, func(a, b string) int { return cmp.Or(cmp.Compare(len(a), len(b)), cmp.Compare(a, b)) })
	for _, name := range names {
		gpu := control.GPU{Device: name}
		if !strings.HasSuffix(gpu.Kind(), "/gpu") || control.ValidateGPUDevice(name) != nil {
			continue
		}
		device := cache.GetDevice(name)
		var paths []string
		for _, each := range device.ContainerEdits.DeviceNodes {
			paths = append(paths, cmp.Or(each.HostPath, each.Path))
		}
		slices.Sort(paths)
		key := gpu.Kind() + "\n" + strings.Join(paths, "\n")
		if index, seen := at[key]; seen && len(paths) > 0 {
			found[index].Also = append(found[index].Also, name)
			continue
		}
		at[key] = len(found)
		found = append(found, FoundGPU{GPU: gpu, File: device.GetSpec().GetPath(), paths: paths})
	}
	return found, errors.Join(fileErrors(cache)...)
}
