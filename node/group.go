package node

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/arcbjorn/a4s/control"
	"github.com/arcbjorn/a4s/internal/fsutil"
)

// Copies that consist of several containers.
//
// They are one allocation to everybody else. The network, the volumes, and the secrets are
// those of the allocation, and what is asked about it is answered for all containers
// together: it runs while each of them does, and it has stopped once one has not. Here is
// where one becomes several.

// ScratchSpec is a directory in memory that comes and goes with a container.
type ScratchSpec struct {
	Destination string
	SizeMB      int
}

// HostMountSpec binds a directory of the host into a container.
type HostMountSpec struct {
	Source      string
	Destination string
	ReadOnly    bool
}

// ContainerLister is a backend that can say which containers belong to an allocation.
//
// It is asked when one is stopped or deleted. The record of the allocation can be gone by
// then: it is dropped first, so that nothing starts the containers again.
type ContainerLister interface {
	ContainersOf(ctx context.Context, allocation string) ([]string, error)
}

// record returns what this node knows about an allocation.
func (r *ContainerRuntime) record(id string) (DesiredAllocation, bool) {
	if r.Record != nil {
		if entry, known := r.Record(id); known {
			return entry, true
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	entry, known := r.reserved[id]
	return entry, known
}

// admitGroup refuses containers that this node would not start, when the allocation is
// created and not once everything else has been made for it.
func (r *ContainerRuntime) admitGroup(group *control.ContainerGroup) error {
	if group == nil {
		return nil
	}
	if !group.Grouped() {
		return errors.New("it has no container")
	}
	containers := slices.Clone(group.Containers)
	for _, step := range group.Init {
		containers = append(containers, step.WorkloadContainer)
	}
	for _, container := range containers {
		if err := r.Ceiling.admit(container); err != nil {
			return err
		}
		if _, err := imageDigest(container.Image); err != nil {
			return err
		}
	}
	for _, host := range group.HostPaths {
		if _, err := r.Ceiling.admitPath(host); err != nil {
			return err
		}
	}
	return nil
}

// members lists the containers of an allocation, those of its init steps included. An
// allocation in the short form is its own only container.
func (r *ContainerRuntime) members(ctx context.Context, id string) ([]string, error) {
	var ids []string
	if entry, known := r.record(id); known && entry.Group != nil {
		for _, step := range entry.Group.Init {
			ids = append(ids, control.ContainerID(id, step.Name))
		}
		for _, container := range entry.Group.Containers {
			ids = append(ids, control.ContainerID(id, container.Name))
		}
	}
	if lister, ok := r.backend.(ContainerLister); ok {
		found, err := lister.ContainersOf(ctx, id)
		if err != nil {
			return nil, fmt.Errorf("list containers of %q: %w", id, err)
		}
		for _, container := range found {
			if !slices.Contains(ids, container) {
				ids = append(ids, container)
			}
		}
	}
	if len(ids) == 0 {
		return []string{id}, nil
	}
	return ids, nil
}

// launchGroup builds and starts every container of an allocation. One that runs is left as
// it is, so the same goes for a first start and for one that brings back what has crashed.
func (r *ContainerRuntime) launchGroup(ctx context.Context, entry DesiredAllocation) (control.Evidence, error) {
	var specs []ContainerSpec
	// All of them are put together before the first is started. What is missing for one
	// is then found while nothing runs.
	for _, container := range entry.Group.Containers {
		spec, err := r.groupSpec(entry, container)
		if err != nil {
			return control.Evidence{}, fmt.Errorf("start allocation %q: container %q: %w", entry.ID, container.Name, err)
		}
		specs = append(specs, spec)
	}
	for _, spec := range specs {
		if _, err := r.build(ctx, spec); err != nil {
			return control.Evidence{}, fmt.Errorf("start allocation %q: build container %q: %w", entry.ID, spec.ID, err)
		}
	}
	running := true
	var first BackendTask
	for index, spec := range specs {
		task, err := r.startBound(ctx, spec)
		if err != nil {
			return control.Evidence{}, fmt.Errorf("start allocation %q: container %q: %w", entry.ID, spec.ID, err)
		}
		if index == 0 {
			first = task
		}
		running = running && task.AlreadyRunning
	}
	return control.Evidence{
		Kind: control.EvidenceAllocationRunning, Target: entry.ID,
		Observed: map[string]string{
			"pid": fmt.Sprint(first.PID), "containers": strconv.Itoa(len(specs)),
			"already_running": strconv.FormatBool(running),
		},
	}, nil
}

// groupSpec assembles one container of an allocation, and refuses when anything that it is
// to have is not in place.
func (r *ContainerRuntime) groupSpec(entry DesiredAllocation, container control.WorkloadContainer) (ContainerSpec, error) {
	if err := r.Ceiling.admit(container); err != nil {
		return ContainerSpec{}, err
	}
	id := control.ContainerID(entry.ID, container.Name)
	spec := ContainerSpec{
		ID: id, Allocation: entry.ID, Workload: entry.Workload, Image: container.Image,
		Resources: container.UsableResources(), CPURequest: container.Requests.CPUMillis,
		SnapshotKey: id + "-rootfs", LogPath: id + ".log", Hostname: entry.ID,
		NoNewPrivileges: true, Capabilities: slices.Clone(container.AddCapabilities), Seccomp: r.Sandbox.Seccomp,
		AppArmor: r.Sandbox.AppArmor, UserNamespace: r.Sandbox.UserNamespace,
		HostUIDBase: r.Sandbox.HostUIDBase, UIDMapSize: r.Sandbox.UIDMapSize,
		Command: slices.Clone(container.Command), Args: slices.Clone(container.Args), WorkDir: container.WorkDir,
		User:   fmt.Sprintf("%d:%d", *container.User.UID, *container.User.GID),
		Groups: slices.Clone(container.User.Groups), ReadOnlyRoot: !container.WritableRoot || r.Sandbox.ReadOnlyRoot,
		ShmMB: container.Shm(), StopSignal: "SIG" + container.Signal(), KeepOwners: true,
	}
	if r.Sandbox.User != "" {
		return ContainerSpec{}, fmt.Errorf("this node runs everything as user %s, and the container wants to be %s", r.Sandbox.User, spec.User)
	}
	var err error
	if spec.Namespace, err = r.joinNetwork(entry); err != nil {
		return ContainerSpec{}, err
	}
	if container.GPU != nil {
		if spec.GPU, err = r.gpuSpec(entry); err != nil {
			return ContainerSpec{}, err
		}
	}
	for _, variable := range container.Env {
		if variable.Secret != nil {
			continue
		}
		value, err := r.valueOf(entry, variable)
		if err != nil {
			return ContainerSpec{}, err
		}
		spec.Env = append(spec.Env, variable.Name+"="+value)
	}
	if entry.Group.Models != nil {
		if r.ModelsURL == "" {
			return ContainerSpec{}, errors.New("it calls models, and this node has no model gateway (--models)")
		}
		for _, variable := range ModelEnvironment(entry.Group.Models, r.ModelsURL) {
			// What the goal sets itself counts.
			name, _, _ := strings.Cut(variable, "=")
			if !slices.ContainsFunc(container.Env, func(own control.ContainerEnv) bool { return own.Name == name }) {
				spec.Env = append(spec.Env, variable)
			}
		}
	}
	if entry.Generation != "" {
		spec.Env = append(spec.Env, control.GenerationVariable+"="+entry.Generation)
	}
	if spec.FileMounts, err = r.writeFiles(entry); err != nil {
		return ContainerSpec{}, err
	}
	configs, err := r.writeConfigs(entry)
	if err != nil {
		return ContainerSpec{}, err
	}
	for _, mount := range container.Mounts {
		if err := r.addMount(&spec, entry, mount, configs); err != nil {
			return ContainerSpec{}, err
		}
	}
	return spec, r.addSecrets(&spec, entry, container)
}

// valueOf is what a variable is set to, for those that are not a secret.
func (r *ContainerRuntime) valueOf(entry DesiredAllocation, variable control.ContainerEnv) (string, error) {
	switch variable.From {
	case "":
		return variable.Value, nil
	case control.EnvFromNothing:
		return "", nil
	case control.EnvFromCopy:
		return entry.ID, nil
	case control.EnvFromNode:
		if r.NodeID != "" {
			return r.NodeID, nil
		}
	case control.EnvFromAddress:
		if entry.Address != "" {
			return entry.Address, nil
		}
	}
	return "", fmt.Errorf("env %q: there is no %s to tell the container", variable.Name, variable.From)
}

func (r *ContainerRuntime) addMount(spec *ContainerSpec, entry DesiredAllocation, mount control.ContainerMount, configs map[string]string) error {
	switch {
	case len(mount.Files) > 0 && holdsSecret(mount):
		// It is put together where the secrets are, see addSecrets.
	case len(mount.Files) > 0:
		files, err := contentsOf(entry, mount, nil)
		if err != nil {
			return err
		}
		if r.FileRoot == "" {
			return errors.New("it has configs, and this node has nowhere to write them")
		}
		directory, err := r.fileDirectory(entry.ID)
		if err != nil {
			return err
		}
		directory = filepath.Join(directory, fmt.Sprintf("directory-%s-%d", filepath.Base(spec.ID), len(spec.FileMounts)))
		if err := writeDirectory(directory, files); err != nil {
			return fmt.Errorf("put together what is mounted at %s: %w", mount.Path, err)
		}
		spec.FileMounts = append(spec.FileMounts, FileMountSpec{Source: directory, Destination: mount.Path, Executable: holdsProgram(files)})
	case mount.Volume != "":
		index := slices.IndexFunc(entry.Volumes, func(ref control.VolumeRef) bool { return ref.Declared() == mount.Volume })
		if index < 0 || r.VolumePath == nil {
			return fmt.Errorf("volume %q is not attached to it", mount.Volume)
		}
		ref := entry.Volumes[index]
		source, held := r.VolumePath(entry.ID, ref)
		if !held {
			return fmt.Errorf("volume %q is not attached to it", mount.Volume)
		}
		if mount.SubPath != "" {
			bound, err := r.part(spec, source, mount.SubPath)
			if err != nil {
				return err
			}
			source = bound
		}
		spec.VolumeMounts = append(spec.VolumeMounts, VolumeMountSpec{
			Source: source, Destination: mount.Path,
			ReadOnly: mount.ReadOnly || ref.ReadOnly || ref.Shared, Shared: ref.Shared,
		})
	case mount.Config != "":
		source, written := configs[mount.Config]
		if !written {
			return fmt.Errorf("config %q is not declared", mount.Config)
		}
		at := slices.IndexFunc(entry.Group.Configs, func(config control.Config) bool { return config.Name == mount.Config })
		spec.FileMounts = append(spec.FileMounts, FileMountSpec{
			Source: source, Destination: mount.Path, Executable: at >= 0 && entry.Group.Configs[at].Executable,
		})
	case mount.Scratch != "":
		index := slices.IndexFunc(entry.Group.Scratch, func(scratch control.ScratchVolume) bool { return scratch.Name == mount.Scratch })
		if index < 0 {
			return fmt.Errorf("scratch %q is not declared", mount.Scratch)
		}
		if entry.Group.Scratch[index].OnDisk {
			source, err := r.scratchDirectory(entry.ID, mount.Scratch)
			if err == nil && mount.SubPath != "" {
				source, err = r.part(spec, source, mount.SubPath)
			}
			if err != nil {
				return err
			}
			spec.VolumeMounts = append(spec.VolumeMounts, VolumeMountSpec{Source: source, Destination: mount.Path, ReadOnly: mount.ReadOnly})
			break
		}
		spec.Scratch = append(spec.Scratch, ScratchSpec{Destination: mount.Path, SizeMB: entry.Group.Scratch[index].SizeMB})
	case mount.HostPath != "":
		index := slices.IndexFunc(entry.Group.HostPaths, func(host control.HostPath) bool { return host.Name == mount.HostPath })
		if index < 0 {
			return fmt.Errorf("host path %q is not declared", mount.HostPath)
		}
		host := entry.Group.HostPaths[index]
		source, err := r.Ceiling.admitPath(host)
		if err != nil {
			return err
		}
		spec.HostMounts = append(spec.HostMounts, HostMountSpec{
			Source: source, Destination: mount.Path, ReadOnly: mount.ReadOnly || !host.Write,
		})
	}
	// A secret is dealt with for the whole container, see addSecrets.
	return nil
}

func (r *ContainerRuntime) addSecrets(spec *ContainerSpec, entry DesiredAllocation, container control.WorkloadContainer) error {
	uses := secretUses(container)
	if len(uses.env) == 0 && len(uses.files) == 0 {
		return nil
	}
	if r.DealSecrets == nil {
		return errors.New("it takes secrets, and this node has no secret capability")
	}
	if len(uses.env) > 0 && r.Starter == "" {
		return errors.New("it takes secrets as env variables, which this node cannot set")
	}
	mounts, err := r.DealSecrets(entry, container.Name, uses)
	if err != nil {
		return err
	}
	spec.SecretMounts = mounts
	if len(uses.env) > 0 {
		spec.Starter = r.Starter
	}
	return nil
}

// SecretUses is what one container takes from the secrets of its allocation.
type SecretUses struct {
	env   []control.ContainerEnv
	files []control.ContainerMount
}

func secretUses(container control.WorkloadContainer) SecretUses {
	var uses SecretUses
	for _, variable := range container.Env {
		if variable.Secret != nil {
			uses.env = append(uses.env, variable)
		}
	}
	for _, mount := range container.Mounts {
		if mount.Secret != "" || holdsSecret(mount) {
			uses.files = append(uses.files, mount)
		}
	}
	return uses
}

// Deal gives one container what it takes from the secrets of its allocation, and nothing
// else of them.
//
// The secrets themselves were mounted for the allocation before and lie in memory, where
// only root gets to them. What a container takes is written next to them, one directory for
// each container: its variables as one file for the program that starts it, and every file
// it mounts. A container that takes one entry of a secret never sees the others.
func (s *Secrets) Deal(entry DesiredAllocation, container string, uses SecretUses) ([]SecretMountSpec, error) {
	if s == nil {
		return nil, errors.New("node has no secret capability")
	}
	if filepath.Base(container) != container || container == "." || container == ".." {
		return nil, fmt.Errorf("container name %q is not a single path element", container)
	}
	// The name of a secret never begins with a dot, so the two cannot meet.
	directory := filepath.Join(s.root, entry.ID, "."+container)
	if err := os.MkdirAll(directory, 0o700); err != nil {
		return nil, fmt.Errorf("create secret directory: %w", err)
	}
	var mounts []SecretMountSpec
	write := func(name, destination string, content []byte, executable bool) error {
		path, mode := filepath.Join(directory, name), os.FileMode(0o444)
		if executable {
			mode = 0o555
		}
		if err := fsutil.WriteFileAtomic(path, content, mode); err != nil {
			return fmt.Errorf("write a secret for container %q: %w", container, err)
		}
		mounts = append(mounts, SecretMountSpec{Source: path, Destination: destination, Executable: executable})
		return nil
	}
	variables := make(map[string]string, len(uses.env))
	for _, variable := range uses.env {
		value, err := s.entry(entry, variable.Secret.Name, variable.Secret.Key)
		if err != nil {
			return nil, fmt.Errorf("env %q: %w", variable.Name, err)
		}
		if slices.Contains(value, 0) {
			return nil, fmt.Errorf("env %q: secret %q holds a NUL byte, which no variable can", variable.Name, variable.Secret.Name)
		}
		variables[variable.Name] = string(value)
	}
	if len(variables) > 0 {
		document, err := json.Marshal(variables)
		if err != nil {
			return nil, errors.New("the secrets for the env variables are not text")
		}
		if err := write("env", secretEnvDir+"/env", document, false); err != nil {
			return nil, err
		}
	}
	for index, mount := range uses.files {
		if len(mount.Files) > 0 {
			files, err := contentsOf(entry, mount, func(name, key string) ([]byte, error) { return s.entry(entry, name, key) })
			if err != nil {
				return nil, err
			}
			place := filepath.Join(directory, fmt.Sprintf("directory-%d", index))
			if err := writeDirectory(place, files); err != nil {
				return nil, fmt.Errorf("put together what is mounted at %s: %w", mount.Path, err)
			}
			mounts = append(mounts, SecretMountSpec{Source: place, Destination: mount.Path, Executable: holdsProgram(files)})
			continue
		}
		value, err := s.entry(entry, mount.Secret, mount.Key)
		if err != nil {
			return nil, err
		}
		if err := write(fmt.Sprintf("file-%d", index), mount.Path, value, mount.Executable); err != nil {
			return nil, err
		}
	}
	return mounts, nil
}

// Read returns a value from the secrets of an allocation, for a use of the node itself. The
// allocation may run since before this process, which then has to open the secret once more.
func (s *Secrets) Read(ctx context.Context, allocation DesiredAllocation, name, key string) ([]byte, error) {
	if value, err := s.entry(allocation, name, key); err == nil {
		return value, nil
	}
	// One at a time. Whoever waits here finds it open.
	s.reading.Lock()
	defer s.reading.Unlock()
	index := slices.IndexFunc(allocation.Secrets, func(ref control.SecretRef) bool { return ref.Name == name })
	if index < 0 {
		return nil, fmt.Errorf("secret %q is not mounted for it", name)
	}
	if _, err := s.Mount(ctx, allocation.ID, allocation.Secrets[index]); err != nil {
		return nil, err
	}
	return s.entry(allocation, name, key)
}

// entry reads one secret of an allocation, or one entry of it. No error quotes any of it.
func (s *Secrets) entry(allocation DesiredAllocation, name, key string) ([]byte, error) {
	index := slices.IndexFunc(allocation.Secrets, func(ref control.SecretRef) bool { return ref.Name == name })
	if index < 0 {
		return nil, fmt.Errorf("secret %q is not mounted for it", name)
	}
	ref := allocation.Secrets[index]
	s.mu.Lock()
	mounted, held := s.mounts[allocation.ID][name]
	s.mu.Unlock()
	if !held || !mounted.holds(ref) {
		return nil, fmt.Errorf("secret %q is not mounted for it", name)
	}
	content, err := os.ReadFile(mounted.Path)
	if err != nil {
		return nil, fmt.Errorf("read secret %q: %w", name, err)
	}
	if ref.Format != control.SecretMap {
		return content, nil
	}
	var entries map[string]string
	if err := json.Unmarshal(content, &entries); err != nil {
		return nil, fmt.Errorf("secret %q is not a list of entries with text", name)
	}
	value, has := entries[key]
	if !has {
		return nil, fmt.Errorf("secret %q has no entry %q", name, key)
	}
	return []byte(value), nil
}

// stop ends every container of an allocation, all at the same time and within one deadline.
func (r *ContainerRuntime) stop(ctx context.Context, id string) (BackendStop, error) {
	ids, err := r.members(ctx, id)
	if err != nil {
		return BackendStop{}, err
	}
	deadline := DefaultKillDeadline
	if entry, known := r.record(id); known && entry.Group != nil {
		deadline = time.Duration(entry.Group.Termination()) * time.Second
	}
	if len(ids) == 1 {
		return r.backend.Stop(ctx, ids[0], deadline)
	}
	results, failures := make([]BackendStop, len(ids)), make([]error, len(ids))
	var all sync.WaitGroup
	for index, container := range ids {
		all.Add(1)
		go func() {
			defer all.Done()
			results[index], failures[index] = r.backend.Stop(ctx, container, deadline)
			if failures[index] != nil {
				failures[index] = fmt.Errorf("container %q: %w", container, failures[index])
			}
		}()
	}
	all.Wait()
	if err := errors.Join(failures...); err != nil {
		return BackendStop{}, err
	}
	ended := BackendStop{AlreadyGone: true}
	for _, result := range results {
		ended.AlreadyGone = ended.AlreadyGone && result.AlreadyGone
		ended.Killed = ended.Killed || result.Killed
		if ended.ExitCode == 0 {
			ended.ExitCode = result.ExitCode
		}
	}
	return ended, nil
}

// remove deletes every container of an allocation. It goes on from where it was if it is
// asked again, because each of them may be gone already.
func (r *ContainerRuntime) remove(ctx context.Context, id string) (bool, error) {
	ids, err := r.members(ctx, id)
	if err != nil {
		return false, err
	}
	deleted := false
	for _, container := range ids {
		gone, err := r.backend.Delete(ctx, container)
		if err != nil {
			return false, err
		}
		deleted = deleted || gone
	}
	return deleted, nil
}

// inspectGroup answers for all containers of an allocation at once.
func (r *ContainerRuntime) inspectGroup(ctx context.Context, entry DesiredAllocation) (BackendState, error) {
	whole := BackendState{Exists: true, Running: true}
	for index, container := range entry.Group.Containers {
		state, err := r.backend.Inspect(ctx, control.ContainerID(entry.ID, container.Name))
		if err != nil {
			return BackendState{}, fmt.Errorf("container %q: %w", container.Name, err)
		}
		if index == 0 {
			whole.PID = state.PID
		}
		whole.Exists = whole.Exists && state.Exists
		if state.Running {
			continue
		}
		whole.Running = false
		// The first one that ended is the one to tell about.
		if state.Exited && !whole.Exited {
			whole.Exited, whole.ExitCode, whole.ExitedAt = true, state.ExitCode, state.ExitedAt
		}
	}
	return whole, nil
}
