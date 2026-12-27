//go:build linux

package node

import (
	"cmp"
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	containerd "github.com/containerd/containerd/v2/client"
	"github.com/containerd/containerd/v2/contrib/seccomp"
	"github.com/containerd/containerd/v2/core/containers"
	"github.com/containerd/containerd/v2/pkg/cio"
	"github.com/containerd/containerd/v2/pkg/oci"
	"github.com/containerd/errdefs"
	specs "github.com/opencontainers/runtime-spec/specs-go"
)

type ContainerdConfig struct {
	Address     string
	Namespace   string
	Snapshotter string
	LogDir      string
	// Logins finds the login for a private registry. Without it every pull is
	// anonymous.
	Logins *RegistryLogins
}

type containerdBackend struct {
	client      *containerd.Client
	snapshotter string
	logDir      string
	logins      *RegistryLogins
	// commands counts what was run in containers, for names that are used once.
	commands atomic.Uint64
}

// Labels on every container a4s builds. The spec label is what tells a
// container left from an interrupted start from the one now asked for.
const (
	labelManaged  = "a4s.io/managed"
	labelWorkload = "a4s.io/workload"
	labelImage    = "a4s.io/image"
	labelSpec     = "a4s.io/spec"
	// labelAllocation is on the containers of an allocation that has several.
	labelAllocation = "a4s.io/allocation"
)

func OpenContainerd(ctx context.Context, config ContainerdConfig) (*ContainerRuntime, error) {
	config = defaultContainerdConfig(config)
	if !filepath.IsAbs(config.Address) || !filepath.IsAbs(config.LogDir) {
		return nil, fmt.Errorf("containerd address and log directory must be absolute paths")
	}
	if err := os.MkdirAll(config.LogDir, 0o750); err != nil {
		return nil, fmt.Errorf("create log directory: %w", err)
	}
	client, err := containerd.New(config.Address, containerd.WithDefaultNamespace(config.Namespace))
	if err != nil {
		return nil, fmt.Errorf("connect to containerd: %w", err)
	}
	healthCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	serving, err := client.IsServing(healthCtx)
	if err != nil || !serving {
		_ = client.Close()
		if err != nil {
			return nil, fmt.Errorf("containerd health check: %w", err)
		}
		return nil, fmt.Errorf("containerd is not serving")
	}
	return NewContainerRuntime(&containerdBackend{
		client:      client,
		snapshotter: config.Snapshotter,
		logDir:      config.LogDir,
		logins:      config.Logins,
	}), nil
}

func defaultContainerdConfig(config ContainerdConfig) ContainerdConfig {
	if config.Address == "" {
		config.Address = "/run/containerd/containerd.sock"
	}
	if config.Namespace == "" {
		config.Namespace = "a4s"
	}
	if config.LogDir == "" {
		config.LogDir = "/var/log/a4s/allocations"
	}
	return config
}

// Pull makes sure that this node has an image, and returns its digest. One that is here
// already is used without asking its registry, which may be away or have lost it.
func (b *containerdBackend) Pull(ctx context.Context, image string) (string, error) {
	if digest, ok := b.held(ctx, image); ok {
		return digest, nil
	}
	opts := []containerd.RemoteOpt{
		containerd.WithPullUnpack,
		containerd.WithResolver(registryResolver(ctx, b.logins)),
	}
	if b.snapshotter != "" {
		opts = append(opts, containerd.WithPullSnapshotter(b.snapshotter))
	}
	pulled, err := b.client.Pull(ctx, image, opts...)
	if err != nil {
		return "", err
	}
	return pulled.Target().Digest.String(), nil
}

// held returns the digest of an image that a container can be made from as it is.
//
// Its name ends in the digest, and containerd stores nothing under a digest that it does
// not have, so there is no newer or other version to ask for. A name that was put on
// something else does not count, nor does an image with a part missing: both are fetched.
func (b *containerdBackend) held(ctx context.Context, name string) (string, bool) {
	image, err := b.client.GetImage(ctx, name)
	if err != nil {
		return "", false
	}
	digest := image.Target().Digest.String()
	if !strings.HasSuffix(name, "@"+digest) {
		return "", false
	}
	unpacked, err := image.IsUnpacked(ctx, b.snapshotter)
	return digest, err == nil && unpacked
}

// keep reports whether the container that already has this name is the one asked
// for. One from an earlier attempt with another spec is removed, unless it is
// running: replacing a live task is a decision for the server.
func (b *containerdBackend) keep(ctx context.Context, spec ContainerSpec) (bool, error) {
	existing, err := b.client.LoadContainer(ctx, spec.ID)
	if errdefs.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	labels, err := existing.Labels(ctx)
	if err != nil {
		return false, err
	}
	if labels[labelManaged] != "true" || labels[labelWorkload] != spec.Workload || labels[labelImage] != spec.Image {
		return false, fmt.Errorf("container %q exists but is not the requested a4s allocation", spec.ID)
	}
	if labels[labelSpec] == spec.Fingerprint() {
		return true, nil
	}
	if state, err := b.Inspect(ctx, spec.ID); err != nil {
		return false, err
	} else if state.Running {
		return true, nil
	}
	_, err = b.Delete(ctx, spec.ID)
	return false, err
}

func (b *containerdBackend) Create(ctx context.Context, spec ContainerSpec) (bool, error) {
	if kept, err := b.keep(ctx, spec); err != nil || kept {
		return false, err
	}

	image, err := b.client.GetImage(ctx, spec.Image)
	if errdefs.IsNotFound(err) {
		return false, &ImageMissing{Image: spec.Image}
	}
	if err != nil {
		return false, err
	}
	// Args replace the image's default arguments and follow its entrypoint.
	opts := append(plainOpts(spec), oci.WithImageConfigArgs(image, spec.Args))
	if len(spec.Command) > 0 {
		// A command replaces the entrypoint, and with it the image's default
		// arguments, which were written for that entrypoint.
		opts = append(opts, oci.WithProcessArgs(slices.Concat(spec.Command, spec.Args)...))
	}
	if spec.Starter != "" {
		opts = append(opts, startWithSecrets(spec))
	}
	opts = append(opts, oci.WithEnv(spec.Env), oci.WithMounts(bindMounts(spec)))
	if spec.Namespace != "" {
		// Join the namespace CNI created for this allocation. Without this the
		// container gets a namespace of its own with no way in or out.
		opts = append(opts, oci.WithLinuxNamespace(specs.LinuxNamespace{
			Type: specs.NetworkNamespace, Path: spec.Namespace,
		}))
	}
	if spec.NoNewPrivileges {
		opts = append(opts, oci.WithNoNewPrivileges)
	}
	opts = append(opts, oci.WithCapabilities(spec.Capabilities))
	if spec.Allocation != "" {
		// Before the sandbox: the seccomp profile allows what the capabilities need.
		opts = append(opts, groupOpts(spec)...)
	}
	opts = append(opts, sandboxOpts(spec)...)
	if spec.Allocation != "" {
		// After it, because naming a user there takes the groups from the image.
		opts = append(opts, furtherGroups(spec.Groups))
	}
	if !spec.KeepOwners {
		opts = append(opts, giveVolumes(spec))
	}
	if spec.GPU != nil {
		opts = append(opts, withGPUs(spec.GPU))
	}

	labels := map[string]string{
		labelManaged:  "true",
		labelWorkload: spec.Workload,
		labelImage:    spec.Image,
		labelSpec:     spec.Fingerprint(),
	}
	if spec.Allocation != "" {
		labels[labelAllocation] = spec.Allocation
	}
	if spec.StopSignal != "" {
		labels[containerd.StopSignalLabel] = spec.StopSignal
	}
	_, err = b.client.NewContainer(
		ctx,
		spec.ID,
		containerd.WithImage(image),
		containerd.WithNewSnapshot(spec.SnapshotKey, image),
		containerd.WithNewSpec(opts...),
		containerd.WithContainerLabels(labels),
	)
	if err != nil {
		return false, err
	}
	return true, nil
}

// plainOpts is what every container gets, whatever its image says.
func plainOpts(spec ContainerSpec) []oci.SpecOpts {
	return []oci.SpecOpts{
		// containerd puts an empty /run over the one of the image, which only root can
		// write to. PostgreSQL has a directory of its own in there and does not start
		// without it. Docker and Kubernetes leave /run as it is, and images count on it.
		oci.WithoutRunMount,
		oci.WithHostname(cmp.Or(spec.Hostname, spec.ID)),
		oci.WithNamespacedCgroup(),
		oci.WithMemoryLimit(uint64(spec.Resources.MemoryMB) * 1024 * 1024),
		oci.WithCPUCFS(int64(spec.Resources.CPUMillis)*100, 100000),
		oci.WithPidsLimit(processLimit(spec)),
		withOpenFiles,
	}
}

// processLimit is how many processes and threads a container may have. What computes on a GPU
// begins with several threads for every processor of the host, whether it may use them or not.
func processLimit(spec ContainerSpec) int64 {
	if spec.GPU != nil {
		return 4096
	}
	return 256
}

// How many files a process may have open. These are the limits that systemd gives a
// service. containerd's 1024 cannot be raised from inside, and a database that has a month
// of data opens more than that. A program that can use them asks for the higher number
// itself, as everything written in Go does. The lower one stays what it was for programs
// that go through all numbers up to it.
const (
	openFiles    = 1024
	maxOpenFiles = 524288
)

func withOpenFiles(_ context.Context, _ oci.Client, _ *containers.Container, spec *oci.Spec) error {
	if spec.Process == nil {
		spec.Process = &specs.Process{}
	}
	others := slices.DeleteFunc(slices.Clone(spec.Process.Rlimits), func(limit specs.POSIXRlimit) bool {
		return limit.Type == "RLIMIT_NOFILE"
	})
	spec.Process.Rlimits = append(others, specs.POSIXRlimit{Type: "RLIMIT_NOFILE", Soft: openFiles, Hard: maxOpenFiles})
	return nil
}

// groupOpts is what a container of an allocation with several says about itself.
func groupOpts(spec ContainerSpec) []oci.SpecOpts {
	opts := []oci.SpecOpts{
		addedCapabilities(spec.Capabilities),
		oci.WithDevShmSize(int64(spec.ShmMB) * 1024),
	}
	if spec.CPURequest > 0 {
		// The kernel counts in 1024ths of a processor, and takes no less than two.
		opts = append(opts, oci.WithCPUShares(uint64(max(2, spec.CPURequest*1024/1000))))
	}
	if spec.WorkDir != "" {
		opts = append(opts, oci.WithProcessCwd(spec.WorkDir))
	}
	return opts
}

// addedCapabilities gives a process capabilities that it can use as any user.
//
// Being allowed to have one is not enough for that. A process that is not root loses them
// when its program is started, but for those that are also inheritable and ambient.
func addedCapabilities(names []string) oci.SpecOpts {
	return func(_ context.Context, _ oci.Client, _ *containers.Container, spec *oci.Spec) error {
		if len(names) == 0 {
			return nil
		}
		held := make([]string, 0, len(names))
		for _, name := range names {
			held = append(held, "CAP_"+name)
		}
		spec.Process.Capabilities = &specs.LinuxCapabilities{
			Bounding: held, Effective: slices.Clone(held), Permitted: slices.Clone(held),
			Inheritable: slices.Clone(held), Ambient: slices.Clone(held),
		}
		return nil
	}
}

// furtherGroups sets the groups of a process to those the goal names and no others.
func furtherGroups(groups []int) oci.SpecOpts {
	return func(_ context.Context, _ oci.Client, _ *containers.Container, spec *oci.Spec) error {
		further := []uint32{spec.Process.User.GID}
		for _, group := range groups {
			if !slices.Contains(further, uint32(group)) {
				further = append(further, uint32(group))
			}
		}
		spec.Process.User.AdditionalGids = further
		return nil
	}
}

// giveVolumes hands the volumes of a container to the user its process runs as, which is
// only known once the image has been read. The process has no capabilities, so without this
// nobody but root could write to a volume, and root not to one that somebody else had.
func giveVolumes(container ContainerSpec) oci.SpecOpts {
	return func(_ context.Context, _ oci.Client, _ *containers.Container, spec *oci.Spec) error {
		uid, gid := spec.Process.User.UID, spec.Process.User.GID
		if container.UserNamespace && container.UIDMapSize > 0 {
			uid, gid = uid+container.HostUIDBase, gid+container.HostUIDBase
		}
		for _, mount := range container.VolumeMounts {
			if mount.Shared {
				continue
			}
			if err := giveTree(mount.Source, uid, gid); err != nil {
				return fmt.Errorf("hand volume at %q to user %d: %w", mount.Destination, uid, err)
			}
		}
		return nil
	}
}

// giveTree makes a directory belong to a user, along with everything in it that belonged
// to the one before. A directory that is the user's already is left as it is: what a
// process did to its own files is its business. The directory itself comes last, so that an
// interrupted change is taken up again.
func giveTree(root string, uid, gid uint32) error {
	owner := func(info fs.FileInfo) (uint32, uint32) {
		stat := info.Sys().(*syscall.Stat_t)
		return stat.Uid, stat.Gid
	}
	info, err := os.Lstat(root)
	if err != nil {
		return err
	}
	before, group := owner(info)
	if before == uid && group == gid {
		return nil
	}
	if err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || path == root {
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if of, _ := owner(info); of != before {
			return nil
		}
		return os.Lchown(path, int(uid), int(gid))
	}); err != nil {
		return err
	}
	return os.Lchown(root, int(uid), int(gid))
}

// startWithSecrets lets the node's program start the process of a container.
func startWithSecrets(container ContainerSpec) oci.SpecOpts {
	return func(_ context.Context, _ oci.Client, _ *containers.Container, spec *oci.Spec) error {
		spec.Process.Args = starterArgs(container, spec.Process.Args)
		return nil
	}
}

// bindMounts lists everything bound into a container, outer paths first. A
// file declared inside a volume has to be mounted after the volume, or the
// volume hides it.
func bindMounts(spec ContainerSpec) []specs.Mount {
	var mounts []specs.Mount
	bind := func(source, destination string, options ...string) {
		mounts = append(mounts, specs.Mount{
			Source: source, Destination: destination, Type: "bind",
			Options: append([]string{"rbind", "nosuid", "nodev"}, options...),
		})
	}
	for _, mount := range spec.VolumeMounts {
		if mount.ReadOnly {
			bind(mount.Source, mount.Destination, "ro")
		} else {
			bind(mount.Source, mount.Destination, "rw")
		}
	}
	for _, mount := range spec.SecretMounts {
		// Read-only so a compromised workload cannot rewrite its own
		// credentials, and bound rather than copied so rotation is a remount.
		if mount.Executable {
			bind(mount.Source, mount.Destination, "ro")
		} else {
			bind(mount.Source, mount.Destination, "ro", "noexec")
		}
	}
	for _, mount := range spec.FileMounts {
		if mount.Executable {
			bind(mount.Source, mount.Destination, "ro")
		} else {
			bind(mount.Source, mount.Destination, "ro", "noexec")
		}
	}
	for _, mount := range spec.HostMounts {
		access := "rw"
		if mount.ReadOnly {
			access = "ro"
		}
		bind(mount.Source, mount.Destination, access)
	}
	for _, scratch := range spec.Scratch {
		// Memory of the container itself, so it counts toward its limit.
		mounts = append(mounts, specs.Mount{
			Source: "tmpfs", Destination: scratch.Destination, Type: "tmpfs",
			Options: []string{"nosuid", "nodev", "mode=1777", fmt.Sprintf("size=%dm", scratch.SizeMB)},
		})
	}
	if spec.Starter != "" {
		bind(spec.Starter, starterPath, "ro")
	}
	slices.SortStableFunc(mounts, func(a, b specs.Mount) int {
		return strings.Compare(filepath.Clean(a.Destination), filepath.Clean(b.Destination))
	})
	return mounts
}

func (b *containerdBackend) Start(ctx context.Context, id, logName string) (BackendTask, error) {
	container, err := b.client.LoadContainer(ctx, id)
	if err != nil {
		return BackendTask{}, err
	}
	if task, taskErr := container.Task(ctx, nil); taskErr == nil {
		status, statusErr := task.Status(ctx)
		if statusErr != nil {
			return BackendTask{}, statusErr
		}
		switch status.Status {
		case containerd.Running:
			return BackendTask{PID: task.Pid(), AlreadyRunning: true}, nil
		case containerd.Stopped, containerd.Created:
			// A container can have only one task, and one stays behind after its
			// process exits. Clearing it is what makes a crash restartable.
			if err := clearTask(ctx, task, status.Status); err != nil {
				return BackendTask{}, err
			}
		default:
			return BackendTask{}, fmt.Errorf("task %q exists in state %q", id, status.Status)
		}
	} else if !errdefs.IsNotFound(taskErr) {
		return BackendTask{}, taskErr
	}

	logPath := filepath.Join(b.logDir, filepath.Base(logName))
	task, err := container.NewTask(ctx, cio.LogFile(logPath))
	if err != nil {
		return BackendTask{}, err
	}
	if err := task.Start(ctx); err != nil {
		// A retry clears it as well, if this does not succeed.
		_, _ = task.Delete(ctx, containerd.WithProcessKill)
		return BackendTask{}, err
	}
	return BackendTask{PID: task.Pid()}, nil
}

// Command runs a command in a container that runs, as the process of the container was
// started: with its user, its capabilities, its limits and its secrets.
func (b *containerdBackend) Command(ctx context.Context, id string, command []string) (uint32, error) {
	container, err := b.client.LoadContainer(ctx, id)
	if err != nil {
		return 0, err
	}
	spec, err := container.Spec(ctx)
	if err != nil {
		return 0, err
	}
	if spec.Process == nil {
		return 0, fmt.Errorf("container %q says nothing about its process", id)
	}
	process := *spec.Process
	process.Terminal, process.ConsoleSize = false, nil
	if args := process.Args; len(args) > 2 && args[0] == starterPath && args[1] == StartWithSecrets {
		command = slices.Concat(args[:3], command)
	}
	process.Args = command
	task, err := container.Task(ctx, nil)
	if err != nil {
		return 0, err
	}
	// Its end has to be cleared away even if whoever asked has stopped waiting.
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	run, err := task.Exec(ctx, fmt.Sprintf("probe-%d", b.commands.Add(1)), &process, cio.NullIO)
	if err != nil {
		return 0, err
	}
	defer func() { _, _ = run.Delete(cleanup, containerd.WithProcessKill) }()
	ended, err := run.Wait(cleanup)
	if err != nil {
		return 0, err
	}
	if err := run.Start(ctx); err != nil {
		return 0, err
	}
	select {
	case status := <-ended:
		return status.ExitCode(), status.Error()
	case <-ctx.Done():
		return 0, ctx.Err()
	}
}

func (b *containerdBackend) Stop(ctx context.Context, id string, deadline time.Duration) (BackendStop, error) {
	container, err := b.client.LoadContainer(ctx, id)
	if err != nil {
		if errdefs.IsNotFound(err) {
			return BackendStop{AlreadyGone: true}, nil
		}
		return BackendStop{}, err
	}
	task, err := container.Task(ctx, nil)
	if err != nil {
		if errdefs.IsNotFound(err) {
			return BackendStop{AlreadyGone: true}, nil
		}
		return BackendStop{}, err
	}
	exitCh, err := task.Wait(ctx)
	if err != nil {
		return BackendStop{}, err
	}
	// A container without one of its own is asked with SIGTERM.
	signal, err := containerd.GetStopSignal(ctx, container, syscall.SIGTERM)
	if err != nil {
		return BackendStop{}, err
	}
	if err := task.Kill(ctx, signal); err != nil && !errdefs.IsNotFound(err) {
		return BackendStop{}, err
	}

	killed := false
	var status containerd.ExitStatus
	select {
	case status = <-exitCh:
	case <-time.After(deadline):
		// The task ignored the graceful signal, so escalate. The kill deadline
		// bounds how long a stop may block the control loop.
		killed = true
		if err := task.Kill(ctx, syscall.SIGKILL); err != nil && !errdefs.IsNotFound(err) {
			return BackendStop{}, err
		}
		select {
		case status = <-exitCh:
		case <-ctx.Done():
			return BackendStop{}, ctx.Err()
		}
	case <-ctx.Done():
		return BackendStop{}, ctx.Err()
	}
	if err := status.Error(); err != nil {
		return BackendStop{}, err
	}
	if _, err := task.Delete(ctx); err != nil && !errdefs.IsNotFound(err) {
		return BackendStop{}, err
	}
	return BackendStop{ExitCode: status.ExitCode(), Killed: killed}, nil
}

func (b *containerdBackend) Delete(ctx context.Context, id string) (bool, error) {
	container, err := b.client.LoadContainer(ctx, id)
	if err != nil {
		if errdefs.IsNotFound(err) {
			// A replayed delete must succeed rather than fail on absence.
			return false, nil
		}
		return false, err
	}
	labels, err := container.Labels(ctx)
	if err != nil {
		return false, err
	}
	// Never delete a container a4s does not own.
	if labels[labelManaged] != "true" {
		return false, fmt.Errorf("container %q is not an a4s allocation", id)
	}
	if task, taskErr := container.Task(ctx, nil); taskErr == nil {
		status, statusErr := task.Status(ctx)
		if statusErr != nil {
			return false, statusErr
		}
		if status.Status == containerd.Running {
			return false, fmt.Errorf("container %q is still running", id)
		}
		if err := clearTask(ctx, task, status.Status); err != nil {
			return false, err
		}
	} else if !errdefs.IsNotFound(taskErr) {
		return false, taskErr
	}
	if err := container.Delete(ctx, containerd.WithSnapshotCleanup); err != nil && !errdefs.IsNotFound(err) {
		return false, err
	}
	return true, nil
}

// clearTask removes a task that is not running. One that was created and never
// started, because this process ended in between, holds a waiting process that
// has to be killed first.
func clearTask(ctx context.Context, task containerd.Task, status containerd.ProcessStatus) error {
	var opts []containerd.ProcessDeleteOpts
	if status == containerd.Created {
		opts = append(opts, containerd.WithProcessKill)
	}
	if _, err := task.Delete(ctx, opts...); err != nil && !errdefs.IsNotFound(err) {
		return fmt.Errorf("clear task in state %q: %w", status, err)
	}
	return nil
}

func (b *containerdBackend) Inspect(ctx context.Context, id string) (BackendState, error) {
	container, err := b.client.LoadContainer(ctx, id)
	if err != nil {
		if errdefs.IsNotFound(err) {
			return BackendState{}, nil
		}
		return BackendState{}, err
	}
	task, err := container.Task(ctx, nil)
	if err != nil {
		if errdefs.IsNotFound(err) {
			return BackendState{Exists: true}, nil
		}
		return BackendState{}, err
	}
	status, err := task.Status(ctx)
	if err != nil {
		return BackendState{}, err
	}
	return BackendState{
		Exists:   true,
		Running:  status.Status == containerd.Running,
		PID:      task.Pid(),
		ExitCode: status.ExitStatus,
		Exited:   status.Status == containerd.Stopped,
		ExitedAt: status.ExitTime,
	}, nil
}

// ContainersOf returns the containers of an allocation that has several.
func (b *containerdBackend) ContainersOf(ctx context.Context, allocation string) ([]string, error) {
	containers, err := b.client.Containers(ctx, fmt.Sprintf("labels.%q==%q", labelAllocation, allocation))
	if err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(containers))
	for _, container := range containers {
		ids = append(ids, container.ID())
	}
	return ids, nil
}

// ListManaged returns the IDs of every a4s-managed allocation on this node, each
// one once however many containers it has. It is the basis for orphan discovery:
// anything present here but absent from desired state was left behind by a crash.
func (b *containerdBackend) ListManaged(ctx context.Context) ([]string, error) {
	containers, err := b.client.Containers(ctx, "labels.\"a4s.io/managed\"==true")
	if err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(containers))
	for _, container := range containers {
		id := container.ID()
		labels, err := container.Labels(ctx)
		if errdefs.IsNotFound(err) {
			// Gone since the list was made.
			continue
		}
		if err != nil {
			return nil, err
		}
		if allocation := labels[labelAllocation]; allocation != "" {
			id = allocation
		}
		if !slices.Contains(ids, id) {
			ids = append(ids, id)
		}
	}
	return ids, nil
}

// ListImages reports every image in this namespace's content store.
//
// Only this namespace is enumerated. Images another namespace pulled are not
// a4s's to reclaim, and deleting them would break workloads a4s does not manage.
func (b *containerdBackend) ListImages(ctx context.Context) ([]string, error) {
	images, err := b.client.ListImages(ctx)
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(images))
	for _, image := range images {
		names = append(names, image.Name())
	}
	return names, nil
}

// RemoveImage deletes an image record and lets containerd's own garbage
// collector reclaim the underlying content.
//
// Deleting the record rather than the blobs is deliberate: content is shared
// between images, and containerd already knows which layers are still
// referenced. Reclaiming blobs directly would risk removing layers another
// image depends on.
func (b *containerdBackend) RemoveImage(ctx context.Context, name string) (bool, error) {
	err := b.client.ImageService().Delete(ctx, name)
	if err != nil {
		if errdefs.IsNotFound(err) {
			// Already gone, which makes a replayed collection idempotent.
			return false, nil
		}
		return false, err
	}
	return true, nil
}

func (b *containerdBackend) Close() error {
	return b.client.Close()
}

// sandboxOpts translates the node's sandbox profile into OCI spec options.
//
// Each of these narrows what a compromised workload can reach. They are applied
// after the image config so they override what the image asked for: an image
// cannot opt out of the host's confinement by declaring its own user.
func sandboxOpts(spec ContainerSpec) []oci.SpecOpts {
	var opts []oci.SpecOpts
	if spec.Seccomp {
		// The runtime default profile blocks roughly the syscalls Docker and
		// Kubernetes block. Most published container escapes need one of them.
		opts = append(opts, seccomp.WithDefaultProfile())
	}
	if spec.AppArmor != "" {
		opts = append(opts, oci.WithApparmorProfile(spec.AppArmor))
	}
	if spec.User != "" {
		// WithUser accepts uid, uid:gid, or a name resolved from the image's
		// /etc/passwd, so an operator can pin either.
		opts = append(opts, oci.WithUser(spec.User), oci.WithAdditionalGIDs(spec.User))
	}
	if spec.ReadOnlyRoot {
		opts = append(opts, oci.WithRootFSReadonly())
	}
	if spec.UserNamespace && spec.UIDMapSize > 0 {
		// Root in the container maps to an unprivileged host uid, so escaping the
		// namespace does not hand over the host.
		mapping := []specs.LinuxIDMapping{{
			ContainerID: 0, HostID: spec.HostUIDBase, Size: spec.UIDMapSize,
		}}
		opts = append(opts, oci.WithUserNamespace(mapping, mapping))
	}
	return opts
}
