package node

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/arcbjorn/a4s/control"
)

// DefaultKillDeadline bounds how long a task may take to exit after being
// signalled before it is killed.
const DefaultKillDeadline = 30 * time.Second

// ContainerSpec is the small, runtime-neutral contract between the a4s node
// daemon and a concrete container runtime. It intentionally exposes less
// authority than the containerd client.
type ContainerSpec struct {
	ID              string
	Workload        string
	Image           string
	Resources       control.Resources
	SnapshotKey     string
	LogPath         string
	NoNewPrivileges bool
	Capabilities    []string
	// Command replaces the image's entrypoint and its default arguments, Args
	// replaces the default arguments, and Env holds NAME=value pairs that add to
	// the image's environment or override it.
	Command []string
	Args    []string
	Env     []string
	// FileMounts are the node's own files bound read-only into the container:
	// the workload's configuration, and the resolver and hosts files.
	FileMounts []FileMountSpec
	// VolumeMounts are durable storage bound into the container.
	VolumeMounts []VolumeMountSpec
	// SecretMounts are host paths bound read-only into the container. Material
	// stays on the node's tmpfs; the container sees a file, never a value that
	// passed through the control plane.
	SecretMounts []SecretMountSpec
	// Starter is the node's own program, which starts the container's process when that
	// gets secrets as environment variables. See StartWithSecrets.
	Starter string `json:",omitempty"`
	// Namespace is the CNI-created network namespace the container must join.
	// Empty means a new namespace with nothing in it but loopback, which is only
	// appropriate for a workload that serves no port.
	Namespace string
	// Seccomp requests the runtime's default seccomp profile, which blocks the
	// syscalls a container has no business making. An empty capability set stops
	// a process using privileged syscalls it holds no capability for; seccomp
	// stops it reaching the kernel surface those syscalls live on at all, which
	// is where most container escapes are found.
	Seccomp bool
	// AppArmor names a loaded profile to confine the container. Empty leaves
	// AppArmor unset, because naming a profile the host has not loaded makes the
	// container fail to start rather than run unconfined.
	AppArmor string
	// User runs the container as a specific uid:gid instead of the image default. It is
	// the host's, or else what the goal says. Empty keeps the image's own user, which is
	// commonly root.
	User string
	// ReadOnlyRoot mounts the root filesystem read-only. A workload that needs
	// scratch space should declare a volume rather than write into its image
	// layer, which does not survive a restart anyway.
	ReadOnlyRoot bool
	// UserNamespace maps container uids to unprivileged host uids, so root inside
	// the container is not root on the host. HostUIDBase is the first host uid of
	// the mapped range and UIDMapSize its length.
	UserNamespace bool
	HostUIDBase   uint32
	UIDMapSize    uint32
	// What follows is for a container of an allocation that has several. It is left out
	// of the fingerprint where it is empty, so that nothing else is built anew for it.
	//
	// Allocation is the one that the container belongs to, and Hostname what it calls
	// itself. Both are the ID for an allocation that is one container.
	Allocation string `json:",omitempty"`
	Hostname   string `json:",omitempty"`
	WorkDir    string `json:",omitempty"`
	// Groups are the further groups of the user.
	Groups []int `json:",omitempty"`
	// CPURequest is the share of the processor that it is sure to get, in thousandths.
	CPURequest int             `json:",omitempty"`
	ShmMB      int             `json:",omitempty"`
	StopSignal string          `json:",omitempty"`
	Scratch    []ScratchSpec   `json:",omitempty"`
	HostMounts []HostMountSpec `json:",omitempty"`
	// KeepOwners leaves the files on the volumes to whoever they belong to. Several
	// containers with different users share them, and a volume has an owner of its own.
	KeepOwners bool `json:",omitempty"`
	// Parts are bound before the container starts, see parts.go.
	Parts []PartSpec `json:",omitempty"`
	// GPU is what the container gets for its GPUs, see gpu.go.
	GPU *GPUSpec `json:",omitempty"`
}

// Fingerprint identifies a spec. The backend records it on the container it
// builds, which is how a container left from an interrupted start is told from
// the one now asked for.
func (s ContainerSpec) Fingerprint() string {
	// Strings, numbers, and lists of them always marshal.
	raw, _ := json.Marshal(s)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// SandboxProfile is the host-level container hardening the node applies to every
// allocation it creates.
//
// It lives on the runtime rather than in an action, so a proposal cannot ask for
// a weaker sandbox than the node was configured to enforce. An action carries
// what to run; the host decides how tightly to confine it.
type SandboxProfile struct {
	Seccomp       bool
	AppArmor      string
	User          string
	ReadOnlyRoot  bool
	UserNamespace bool
	HostUIDBase   uint32
	UIDMapSize    uint32
}

// DefaultSandboxProfile is the profile applied when none is configured.
//
// Seccomp is on because the runtime's default profile is well tested and costs
// nothing. User namespaces and a read-only root are off by default: both can
// break a workload that was not written for them, and a default that makes
// working images fail to start would push operators to disable hardening
// wholesale rather than adopt it incrementally.
func DefaultSandboxProfile() SandboxProfile {
	return SandboxProfile{Seccomp: true}
}

// VolumeMountSpec binds one durable volume into a container.
type VolumeMountSpec struct {
	Source      string
	Destination string
	ReadOnly    bool
	// Shared marks a volume that another allocation holds. This one reads it, and has no
	// say in whose files they are.
	Shared bool `json:",omitempty"`
}

// SecretMountSpec binds one secret file into a container.
type SecretMountSpec struct {
	// Source is the node-side tmpfs path holding the material.
	Source string
	// Destination is where the workload expects to read it.
	Destination string
	// Executable lets the container start the file as a program.
	Executable bool `json:",omitempty"`
}

// FileMountSpec binds one file the node wrote into a container.
type FileMountSpec struct {
	Source      string
	Destination string
	// Executable lets the container start the file as a program.
	Executable bool `json:",omitempty"`
}

type BackendTask struct {
	PID            uint32
	AlreadyRunning bool
}

type ContainerBackend interface {
	Pull(context.Context, string) (string, error)
	// Create makes sure a container built from exactly this spec exists, and
	// reports whether it had to build one. A container left with another spec is
	// replaced unless its task is running.
	Create(context.Context, ContainerSpec) (bool, error)
	// Start starts the container's task. A task that already exited is cleared
	// first, so this also restarts a crashed one.
	Start(context.Context, string, string) (BackendTask, error)
	// Stop signals the task and waits up to the kill deadline before killing it.
	// It reports the observed exit code and whether the task was already absent.
	Stop(context.Context, string, time.Duration) (BackendStop, error)
	// Delete removes the container and its snapshot. It must succeed when the
	// container is already absent so a replayed delete stays idempotent.
	Delete(context.Context, string) (bool, error)
	// Inspect reports observed runtime state, which the node uses to detect
	// crashed tasks and orphans without trusting its own prior beliefs.
	Inspect(context.Context, string) (BackendState, error)
	Close() error
}

// BackendStop is the observed result of stopping a task.
type BackendStop struct {
	ExitCode    uint32
	AlreadyGone bool
	Killed      bool
}

// BackendState is observed container state, used for readiness probing,
// crash detection, and orphan discovery.
type BackendState struct {
	Exists   bool
	Running  bool
	PID      uint32
	ExitCode uint32
	// Exited says that the process ran and ended, which is when ExitCode and
	// ExitedAt mean something. A container without a process never exited.
	Exited   bool
	ExitedAt time.Time
}

type ContainerRuntime struct {
	backend ContainerBackend
	// VolumeMountsFor resolves an allocation's volume mounts, so a container
	// receives the storage that was attached to it.
	VolumeMountsFor func(string) []VolumeMountSpec
	// Starter is a static program that containers can run as StartWithSecrets. Empty
	// means that this node sets no secrets as environment variables.
	Starter string
	// SecretMountsFor resolves an allocation's secret mounts, so a container
	// receives the credentials that were mounted for it.
	SecretMountsFor func(string) []SecretMountSpec
	// Namespaces resolves an allocation's network namespace. It is set when the
	// node has a network capability, so a container joins the namespace CNI
	// created for it rather than sharing the host network.
	Namespaces func(string) string
	// NetworkFault says what is wrong with an allocation's network if Namespaces
	// finds none, so that it reaches whoever asked for the start.
	NetworkFault func(string) error
	// Sandbox is the host hardening applied to every container this runtime
	// creates. The zero value means DefaultSandboxProfile.
	Sandbox SandboxProfile
	// FileRoot is where the node writes the files it binds into containers.
	// Without it a workload that declares files is refused.
	FileRoot string
	// ScratchRoot is where copies have their scratch directories on the disk. Without it a
	// workload that wants one is refused.
	ScratchRoot string
	// NodeID is what this node is called, for a container that wants to know.
	NodeID string
	// Nameservers are the resolvers every allocation is given, in order.
	Nameservers []string
	// Ceiling is the most that this node lets a container have, see Ceiling.
	Ceiling Ceiling
	// Record returns the node's durable record of an allocation. Without it only what was
	// created since the start of this process is known.
	Record func(string) (DesiredAllocation, bool)
	// Records returns all of them.
	Records func() []DesiredAllocation
	// GPUs are those that containers of this node can have. Nil means none.
	GPUs *GPUs
	// ModelsURL is where containers reach the model gateway of this node. Without it a
	// workload that calls models is refused.
	ModelsURL string
	// VolumePath returns where a volume of an allocation is, if the allocation has it.
	VolumePath func(allocation string, ref control.VolumeRef) (string, bool)
	// DealSecrets gives one container what it takes from the secrets of its allocation.
	DealSecrets func(entry DesiredAllocation, container string, uses SecretUses) ([]SecretMountSpec, error)

	mu sync.Mutex
	// reserved holds allocations that were created here, for a node that keeps
	// no desired state. A dispatcher with desired state starts from that record
	// instead, which survives a restart of this process.
	reserved map[string]DesiredAllocation
	// fetching are the images that were gone and are on their way, see refetch.go.
	fetching map[string]*refetch
}

func NewContainerRuntime(backend ContainerBackend) *ContainerRuntime {
	return &ContainerRuntime{backend: backend, Sandbox: DefaultSandboxProfile()}
}

// volumeMounts resolves the volume mounts for an allocation, if any.
func (r *ContainerRuntime) volumeMounts(allocation string) []VolumeMountSpec {
	if r == nil || r.VolumeMountsFor == nil {
		return nil
	}
	return r.VolumeMountsFor(allocation)
}

// secretMounts resolves the secret mounts for an allocation, if any.
func (r *ContainerRuntime) secretMounts(allocation string) []SecretMountSpec {
	if r == nil || r.SecretMountsFor == nil {
		return nil
	}
	return r.SecretMountsFor(allocation)
}

// Namespace resolves the network namespace for an allocation, if one exists.
func (r *ContainerRuntime) Namespace(allocation string) string {
	if r == nil || r.Namespaces == nil {
		return ""
	}
	return r.Namespaces(allocation)
}

func (r *ContainerRuntime) Execute(ctx context.Context, action control.Action) (control.Evidence, error) {
	if r == nil || r.backend == nil {
		return control.Evidence{}, fmt.Errorf("container runtime is not initialized")
	}

	switch action.Kind {
	case control.ActionPullImage:
		want, err := imageDigest(action.Image)
		if err != nil {
			return control.Evidence{}, err
		}
		got, err := r.backend.Pull(ctx, action.Image)
		if err != nil {
			return control.Evidence{}, fmt.Errorf("pull image %q: %w", action.Image, err)
		}
		if got != want {
			return control.Evidence{}, fmt.Errorf("pulled image digest %q does not match requested digest %q", got, want)
		}
		return control.Evidence{
			Kind:   "image.present",
			Target: action.Image,
			Observed: map[string]string{
				"digest": got,
			},
		}, nil

	case control.ActionCreateAllocation:
		if action.Target == "" || action.Workload == "" || action.Image == "" {
			return control.Evidence{}, fmt.Errorf("create allocation requires target, workload, and image")
		}
		if action.Resources.CPUMillis <= 0 || action.Resources.MemoryMB <= 0 {
			return control.Evidence{}, fmt.Errorf("create allocation requires positive resource limits")
		}
		if _, err := imageDigest(action.Image); err != nil {
			return control.Evidence{}, err
		}
		if action.Launch != nil && len(action.Launch.Files) > 0 && r.FileRoot == "" {
			return control.Evidence{}, fmt.Errorf("allocation %q declares files, and this node has nowhere to write them", action.Target)
		}
		if err := r.admitGroup(action.Group); err != nil {
			return control.Evidence{}, fmt.Errorf("allocation %q: %w", action.Target, err)
		}
		if err := r.admitGPUs(reservation(action)); err != nil {
			return control.Evidence{}, fmt.Errorf("allocation %q: %w", action.Target, err)
		}
		// Creating reserves the identity and nothing more. A container's mounts
		// and namespace are fixed when it is built, and they do not exist yet:
		// the steps that make them name this allocation. Building it here was
		// how a workload came to run without its network, data, and secrets.
		r.mu.Lock()
		if r.reserved == nil {
			r.reserved = make(map[string]DesiredAllocation)
		}
		_, repeated := r.reserved[action.Target]
		r.reserved[action.Target] = reservation(action)
		r.mu.Unlock()
		return control.Evidence{
			Kind:   "allocation.created",
			Target: action.Target,
			Observed: map[string]string{
				"created": fmt.Sprintf("%t", !repeated),
				"image":   action.Image,
			},
		}, nil

	case control.ActionStartAllocation:
		if action.Target == "" {
			return control.Evidence{}, fmt.Errorf("start allocation requires target")
		}
		r.mu.Lock()
		entry, ok := r.reserved[action.Target]
		r.mu.Unlock()
		if !ok {
			return control.Evidence{}, fmt.Errorf("allocation %q was never created on this node", action.Target)
		}
		return r.Launch(ctx, entry)

	case control.ActionStopAllocation:
		if action.Target == "" {
			return control.Evidence{}, fmt.Errorf("stop allocation requires target")
		}
		stopped, err := r.stop(ctx, action.Target)
		if err != nil {
			return control.Evidence{}, fmt.Errorf("stop allocation %q: %w", action.Target, err)
		}
		return control.Evidence{
			Kind:   control.EvidenceAllocationStopped,
			Target: action.Target,
			Observed: map[string]string{
				"exit_code":    fmt.Sprintf("%d", stopped.ExitCode),
				"already_gone": fmt.Sprintf("%t", stopped.AlreadyGone),
				"killed":       fmt.Sprintf("%t", stopped.Killed),
			},
		}, nil

	case control.ActionDeleteAllocation:
		if action.Target == "" {
			return control.Evidence{}, fmt.Errorf("delete allocation requires target")
		}
		deleted, err := r.remove(ctx, action.Target)
		if err != nil {
			return control.Evidence{}, fmt.Errorf("delete allocation %q: %w", action.Target, err)
		}
		if err := errors.Join(r.removeFiles(action.Target), r.removeScratch(action.Target)); err != nil {
			return control.Evidence{}, err
		}
		r.mu.Lock()
		delete(r.reserved, action.Target)
		r.mu.Unlock()
		return control.Evidence{
			Kind:   control.EvidenceAllocationDeleted,
			Target: action.Target,
			Observed: map[string]string{
				"deleted": fmt.Sprintf("%t", deleted),
			},
		}, nil

	case control.ActionCollectImages:
		return r.collectImages(ctx, action)

	default:
		return control.Evidence{}, fmt.Errorf("container runtime does not support action kind %q", action.Kind)
	}
}

// reservation is the node's record of an authorized create action.
func reservation(action control.Action) DesiredAllocation {
	entry := DesiredAllocation{
		ID: action.Target, Workload: action.Workload, Image: action.Image,
		Resources: action.Resources, Launch: action.Launch,
		Probe: control.ProbeTarget{
			Allocation: action.Target, Kind: probeKindFor(action.Port), Port: action.Port,
		},
		Job: action.Job != nil,
		UID: action.UID, Digest: action.Digest, Group: action.Group,
		GPU: action.GPU, Devices: action.Devices,
	}
	if action.Job != nil {
		entry.Generation = action.Job.Generation()
	}
	return entry.clone()
}

// Launch builds the container from the node's record and starts it.
//
// It is the only way a task comes to run: the server's start, the restart after
// a crash, and the return after a reboot all end here, so none of them can
// assemble something the others would not. Repeating it is safe. A container
// that already matches is kept, and a running task is reported as it is.
func (r *ContainerRuntime) Launch(ctx context.Context, entry DesiredAllocation) (control.Evidence, error) {
	if r == nil || r.backend == nil {
		return control.Evidence{}, fmt.Errorf("container runtime is not initialized")
	}
	if entry.Group != nil {
		return r.launchGroup(ctx, entry)
	}
	spec, err := r.containerSpec(entry)
	if err != nil {
		return control.Evidence{}, fmt.Errorf("start allocation %q: %w", entry.ID, err)
	}
	if _, err := r.build(ctx, spec); err != nil {
		return control.Evidence{}, fmt.Errorf("start allocation %q: build container: %w", entry.ID, err)
	}
	task, err := r.backend.Start(ctx, entry.ID, spec.LogPath)
	if err != nil {
		return control.Evidence{}, fmt.Errorf("start allocation %q: %w", entry.ID, err)
	}
	return control.Evidence{
		Kind:   "allocation.running",
		Target: entry.ID,
		Observed: map[string]string{
			"pid":             fmt.Sprintf("%d", task.PID),
			"already_running": fmt.Sprintf("%t", task.AlreadyRunning),
		},
	}, nil
}

// containerSpec assembles what the container is built from, and refuses when
// anything the server authorized for it is not in place. A workload that starts
// without its data writes to a directory nobody keeps, and one that starts
// without its network is running and unreachable.
func (r *ContainerRuntime) containerSpec(entry DesiredAllocation) (ContainerSpec, error) {
	spec := ContainerSpec{
		VolumeMounts:    r.volumeMounts(entry.ID),
		SecretMounts:    r.secretMounts(entry.ID),
		ID:              entry.ID,
		Workload:        entry.Workload,
		Image:           entry.Image,
		Resources:       entry.Resources,
		SnapshotKey:     entry.ID + "-rootfs",
		LogPath:         entry.ID + ".log",
		NoNewPrivileges: true,
		Capabilities:    []string{},
		// Hardening comes from the node's profile, never from the action, so
		// an authorized proposal cannot ask to be confined less.
		Seccomp:       r.Sandbox.Seccomp,
		AppArmor:      r.Sandbox.AppArmor,
		User:          r.Sandbox.User,
		ReadOnlyRoot:  r.Sandbox.ReadOnlyRoot,
		UserNamespace: r.Sandbox.UserNamespace,
		HostUIDBase:   r.Sandbox.HostUIDBase,
		UIDMapSize:    r.Sandbox.UIDMapSize,
	}
	var err error
	if spec.Namespace, err = r.joinNetwork(entry); err != nil {
		return ContainerSpec{}, err
	}
	if spec.GPU, err = r.gpuSpec(entry); err != nil {
		return ContainerSpec{}, err
	}
	for _, ref := range entry.Volumes {
		if !slices.ContainsFunc(spec.VolumeMounts, func(m VolumeMountSpec) bool { return m.Destination == ref.MountPath }) {
			return ContainerSpec{}, fmt.Errorf("volume %q is not attached to it", ref.Name)
		}
	}
	for _, ref := range entry.Secrets {
		if !slices.ContainsFunc(spec.SecretMounts, func(m SecretMountSpec) bool { return m.Destination == mountPath(ref) }) {
			return ContainerSpec{}, fmt.Errorf("secret %q is not mounted for it", ref.Name)
		}
		if len(ref.Env) > 0 && r.Starter == "" {
			return ContainerSpec{}, fmt.Errorf("secret %q is for env variables, which this node cannot set", ref.Name)
		}
		if len(ref.Env) > 0 {
			spec.Starter = r.Starter
		}
	}
	if launch := entry.Launch; launch != nil {
		spec.Command, spec.Args = slices.Clone(launch.Command), slices.Clone(launch.Args)
		for _, variable := range launch.Env {
			spec.Env = append(spec.Env, variable.Name+"="+variable.Value)
		}
		// A user the host sets for every container has the last word.
		spec.User = cmp.Or(spec.User, launch.User)
	}
	if entry.Generation != "" {
		spec.Env = append(spec.Env, control.GenerationVariable+"="+entry.Generation)
	}
	files, err := r.writeFiles(entry)
	if err != nil {
		return ContainerSpec{}, err
	}
	spec.FileMounts = files
	return spec, nil
}

// joinNetwork returns the namespace of an allocation, or why there is none it could run in.
func (r *ContainerRuntime) joinNetwork(entry DesiredAllocation) (string, error) {
	namespace := r.Namespace(entry.ID)
	unreachable := errors.New("none is attached")
	if namespace == "" && r.NetworkFault != nil {
		if err := r.NetworkFault(entry.ID); err != nil {
			unreachable = err
		}
	}
	switch {
	case entry.Probe.Port > 0 && namespace == "":
		return "", fmt.Errorf("it serves port %d and has no network: %w", entry.Probe.Port, unreachable)
	case entry.Address != "" && namespace == "":
		return "", fmt.Errorf("it has address %s and no network: %w", entry.Address, unreachable)
	case entry.Address == "" && namespace != "":
		return "", errors.New("its network was not finished")
	}
	return namespace, nil
}

// ImageCollector is the optional backend capability that reclaims image
// storage. It is separate from ContainerBackend so a backend that cannot
// enumerate its content store is still a valid runtime, in the same way orphan
// discovery is optional.
type ImageCollector interface {
	// ListImages reports every image reference the content store holds.
	ListImages(context.Context) ([]string, error)
	// RemoveImage deletes one image and reports whether it was present.
	RemoveImage(context.Context, string) (bool, error)
}

// collectImages reclaims images the control plane does not reference.
//
// The protected set arrives with the authorized action rather than being
// decided here. A node choosing for itself what is unreferenced would be acting
// on a local view of a cluster-wide fact, and would eventually delete an image
// the control plane was about to use.
func (r *ContainerRuntime) collectImages(ctx context.Context,
	action control.Action) (control.Evidence, error) {

	collector, ok := r.backend.(ImageCollector)
	if !ok {
		return control.Evidence{}, fmt.Errorf("runtime backend cannot collect images")
	}
	present, err := collector.ListImages(ctx)
	if err != nil {
		return control.Evidence{}, fmt.Errorf("list images: %w", err)
	}

	protected := make(map[string]bool, len(action.Protected))
	for _, image := range action.Protected {
		protected[image] = true
	}

	var reclaimed []string
	var skipped []string
	for _, image := range present {
		if protected[image] {
			skipped = append(skipped, image)
			continue
		}
		if action.DryRun {
			// A dry run reports exactly what a real run would remove, which is
			// what makes the evidence reviewable before anything is destroyed.
			reclaimed = append(reclaimed, image)
			continue
		}
		removed, err := collector.RemoveImage(ctx, image)
		if err != nil {
			return control.Evidence{}, fmt.Errorf("remove image %q: %w", image, err)
		}
		if removed {
			reclaimed = append(reclaimed, image)
		}
	}
	sort.Strings(reclaimed)
	sort.Strings(skipped)

	return control.Evidence{
		Kind: control.EvidenceImagesCollected, Target: action.Node,
		Observed: map[string]string{
			"reclaimed": strings.Join(reclaimed, "\n"),
			"protected": strings.Join(skipped, "\n"),
			"dry_run":   fmt.Sprintf("%t", action.DryRun),
			"scanned":   fmt.Sprintf("%d", len(present)),
		},
	}, nil
}

// Inspect exposes observed container state for probing and reconciliation.
func (r *ContainerRuntime) Inspect(ctx context.Context, id string) (BackendState, error) {
	if r == nil || r.backend == nil {
		return BackendState{}, fmt.Errorf("container runtime is not initialized")
	}
	if entry, known := r.record(id); known && entry.Group != nil {
		return r.inspectGroup(ctx, entry)
	}
	return r.backend.Inspect(ctx, id)
}

func (r *ContainerRuntime) Close() error {
	if r == nil || r.backend == nil {
		return nil
	}
	return r.backend.Close()
}

func imageDigest(ref string) (string, error) {
	_, digest, ok := strings.Cut(ref, "@")
	if !ok || !strings.HasPrefix(digest, "sha256:") || len(digest) != len("sha256:")+64 {
		return "", fmt.Errorf("image %q must use an immutable sha256 digest", ref)
	}
	for _, char := range strings.TrimPrefix(digest, "sha256:") {
		if !strings.ContainsRune("0123456789abcdef", char) {
			return "", fmt.Errorf("image %q has an invalid sha256 digest", ref)
		}
	}
	return digest, nil
}
