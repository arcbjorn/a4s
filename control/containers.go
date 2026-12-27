package control

import (
	"encoding/json"
	"slices"
	"strings"
)

// A workload of several containers.
//
// The short form of a workload is one container: an image, a port, and how it starts. The
// form here says more about each container and allows for several of them, and for steps
// that have to be over before they start. A goal uses one form or the other. What a4s
// does with either is the same: one replica is one allocation, with one address, one set
// of volumes and one place in every rollout, however many containers it has.
//
// Nothing here has a default that is written down. What a field means when it is left out
// is said by a method, so the goal in history stays what somebody wrote.

// ContainerGroup is the long form of a workload. Its fields sit directly on the workload.
type ContainerGroup struct {
	// Containers run side by side for as long as the allocation does. The first port of
	// the first one is the port of the service.
	Containers []WorkloadContainer `json:"containers,omitempty"`
	// Init are steps that run one after the other before the containers start.
	Init []InitStep `json:"init,omitempty"`
	// Configs are text files that containers can mount.
	Configs []Config `json:"configs,omitempty"`
	// Scratch are directories for what nobody misses later: in memory for one container, or
	// on the disk for all containers of a copy.
	Scratch []ScratchVolume `json:"scratch,omitempty"`
	// HostPaths are directories of the node. Each needs a grant, see WorkloadPolicy.
	HostPaths []HostPath `json:"host_paths,omitempty"`
	// DNS adds to how names are looked up. The name server is always that of the node.
	DNS *DNSConfig `json:"dns,omitempty"`
	// Services are further names of the workload, and ports that lead to one of its own.
	Services []ServiceAlias `json:"services,omitempty"`
	// Revision is any text. Another one replaces the copies, even if nothing else changed.
	Revision string `json:"revision,omitempty"`
	// TerminationSeconds is how long the containers may take to end once they were asked.
	TerminationSeconds int `json:"termination_seconds,omitempty"`
}

// WorkloadContainer is one container.
type WorkloadContainer struct {
	// Name is that of the container, in its logs and measurements.
	Name string `json:"name"`
	// Image is what runs, by its digest.
	Image string `json:"image"`
	// Attestation and RollbackAttestation are as on a workload in the short form.
	Attestation *SignedAttestation `json:"attestation,omitempty"`
	// RollbackAttestation is that of the image an approved rollback goes to.
	RollbackAttestation *SignedAttestation `json:"rollback_attestation,omitempty"`
	// Command replaces the entrypoint of the image and Args its default arguments.
	Command []string `json:"command,omitempty"`
	// Args replace the default arguments of the image.
	Args []string `json:"args,omitempty"`
	// WorkDir is the directory it starts in, instead of that of the image.
	WorkDir string `json:"workdir,omitempty"`
	// Env are variables it starts with.
	Env []ContainerEnv `json:"env,omitempty"`
	// Ports are the TCP ports it listens on.
	Ports []ContainerPort `json:"ports,omitempty"`
	// User is who it runs as, instead of whom the image names.
	User *ContainerUser `json:"user,omitempty"`
	// Mounts put volumes, configs, secrets and scratch at a path.
	Mounts []ContainerMount `json:"mounts,omitempty"`
	// Requests is what a node has to have left for the container, and Limits is what it
	// can use at most. Without limits it can use what it requests.
	Requests Resources `json:"requests"`
	// Limits are what it can use at most.
	Limits Resources `json:"limits,omitzero"`
	// GPU asks for graphics processors. One container of a copy can have some.
	GPU *GPURequest `json:"gpu,omitempty"`
	// WritableRoot lets the container write to the files of its image. What it writes is
	// gone with the container.
	WritableRoot bool `json:"writable_root,omitempty"`
	// AddCapabilities are the ones the process gets. Each needs a grant.
	AddCapabilities []string `json:"add_capabilities,omitempty"`
	// ShmMB is the size of /dev/shm. It counts toward the memory limit.
	ShmMB int `json:"shm_mb,omitempty"`
	// StopSignal asks the process to end: TERM, INT, or QUIT.
	StopSignal string `json:"stop_signal,omitempty"`
	// PreStopSeconds is how long to wait before the process is asked to end, so that nobody is
	// sent there any more.
	PreStopSeconds int `json:"pre_stop_seconds,omitempty"`
	// Ready says how it is found out that the container serves. Without it that is a
	// connection to the port of the service, or a process that runs.
	Ready *ProbeSpec `json:"ready,omitempty"`
	// Startup and Live are not supported yet.
	Startup *ProbeSpec `json:"startup,omitempty"`
	// Live is not supported yet.
	Live *ProbeSpec `json:"live,omitempty"`
}

// InitStep is a container that has to end well before the workload starts.
type InitStep struct {
	WorkloadContainer
	// Run is "per_allocation" for a step that prepares each copy, or "per_change" for
	// one that has to be done once for a version of the steps, like a migration.
	Run string `json:"run,omitempty"`
	// Rerun is "allowed" for a step that does no harm when it runs again, or "ask" for
	// one that a person has to look at first if it did not end well.
	Rerun string `json:"rerun,omitempty"`
	// MaxAttempts is how often a step is tried that may run again.
	MaxAttempts int `json:"max_attempts,omitempty"`
	// TimeoutSeconds is how long one attempt may take.
	TimeoutSeconds int `json:"timeout_seconds,omitempty"`
}

// ServiceAlias is another name under which the copies of a workload are found, next to the
// one that every workload has. Only names below ClusterDomain can be given, so that no goal
// can take a name that somebody else has in the world.
type ServiceAlias struct {
	// Name is the further name, below cluster.local.
	Name string `json:"name"`
	// Ports lead to a port that a container listens on.
	Ports []ServicePort `json:"ports,omitempty"`
}

// ServicePort is a port that a copy answers on although no container listens there. The
// connection goes to the one it names.
type ServicePort struct {
	// Port is the one that others ask for.
	Port int `json:"port"`
	// To is the one that a container listens on.
	To int `json:"to"`
}

// ContainerEnv is a variable with a value, with one from a secret, or with something that
// is only known once the copy exists.
type ContainerEnv struct {
	// Name is that of the variable.
	Name string `json:"name"`
	// Value is its value, readable for everybody who can read the goal.
	Value string `json:"value,omitempty"`
	// Secret has the value come from a secret.
	Secret *SecretKey `json:"secret,omitempty"`
	// From is "copy" for the name of the copy, "address" for its address, or "node" for the
	// node it is on. "nothing" sets the variable to an empty text, which some programs tell
	// from one that is not set.
	From string `json:"from,omitempty"`
}

// SecretKey is one entry of a secret that the workload names under secrets.
type SecretKey struct {
	// Name is one of those under secrets of the workload.
	Name string `json:"name"`
	// Key is the entry of a secret in the format "map". One in the format "raw" has none.
	Key string `json:"key,omitempty"`
}

// ContainerPort is a TCP port that a container listens on.
type ContainerPort struct {
	// Name lets a probe refer to the port.
	Name string `json:"name,omitempty"`
	// Port is its number.
	Port int `json:"port"`
}

// ContainerUser is who the process runs as, in numbers. The image can name somebody else,
// and nobody would know before it runs.
type ContainerUser struct {
	// UID is the number of the user.
	UID *int `json:"uid"`
	// GID is the number of its group.
	GID *int `json:"gid"`
	// Groups are further groups.
	Groups []int `json:"groups,omitempty"`
}

// ContainerMount puts one thing the workload has at a path. Exactly one source is named.
type ContainerMount struct {
	// Volume names a volume of the workload.
	Volume string `json:"volume,omitempty"`
	// Config names one of the configs.
	Config string `json:"config,omitempty"`
	// Secret names one of the secrets.
	Secret string `json:"secret,omitempty"`
	// Scratch names one of the scratch directories.
	Scratch string `json:"scratch,omitempty"`
	// HostPath names one of the host paths.
	HostPath string `json:"host_path,omitempty"`
	// Key is the entry of a secret in the format "map".
	Key string `json:"key,omitempty"`
	// Path is where it is in the container.
	Path string `json:"path"`
	// SubPath is a directory or file inside of a volume, or of scratch on the disk, that is
	// mounted in place of all of it. One that is not there is made as a directory.
	SubPath string `json:"sub_path,omitempty"`
	// Executable is for a script that comes from a secret, because there is one in it. A
	// config says that for itself.
	Executable bool `json:"executable,omitempty"`
	// ReadOnly is for a volume or a host path. A config or a secret is never writable.
	ReadOnly bool `json:"read_only,omitempty"`
	// Files makes the mount a directory with exactly these files, which hides what the image
	// has there. It is laid out like a volume of Kubernetes: each file is a link.
	Files []MountedFile `json:"files,omitempty"`
}

// MountedFile is one file of a directory that is put together from configs and secrets.
type MountedFile struct {
	// Name is where it is, below the path of the mount.
	Name string `json:"name"`
	// Config or Secret says what is in it, and Key which entry of a secret.
	Config string `json:"config,omitempty"`
	// Secret names the secret that the file is made of.
	Secret string `json:"secret,omitempty"`
	// Key is the entry of that secret.
	Key string `json:"key,omitempty"`
	// Executable is for a script that comes from a secret.
	Executable bool `json:"executable,omitempty"`
}

// Config is a text file, by the name that mounts use for it.
type Config struct {
	// Name is what mounts call it.
	Name string `json:"name"`
	// Content is what is in it.
	Content string `json:"content"`
	// From names a file beside the goal instead, see Goal.Inlined.
	From string `json:"from,omitempty"`
	// Executable is for a script that is started by its name.
	Executable bool `json:"executable,omitempty"`
}

// ScratchVolume is a directory that a copy begins with empty.
//
// In memory it belongs to one container, counts toward the limit of that one, and is empty
// again whenever it starts. On the disk it belongs to the copy: every container and init
// step of it sees the same files, and they stay until the copy is replaced.
type ScratchVolume struct {
	// Name is what mounts call it.
	Name string `json:"name"`
	// SizeMB is how much it may hold in memory.
	SizeMB int `json:"size_mb"`
	// OnDisk puts it on the disk of the node, for all containers of a copy.
	OnDisk bool `json:"on_disk,omitempty"`
}

// HostPath is a directory or file of the node.
type HostPath struct {
	// Name is what mounts call it.
	Name string `json:"name"`
	// Path is where it is on the node.
	Path string `json:"path"`
	// Write lets containers change it. Without that they can only read.
	Write bool `json:"write,omitempty"`
}

// DNSConfig is how a container looks up names. Search is tried behind a name with few dots
// in it. Servers is not supported.
type DNSConfig struct {
	// Servers is not supported: the name server is that of the node.
	Servers []string `json:"servers,omitempty"`
	// Search are endings that are tried behind a short name.
	Search []string `json:"search,omitempty"`
}

// VolumeOwner is who the directory of a volume belongs to when it is made.
type VolumeOwner struct {
	// UID is the number of the user.
	UID int `json:"uid"`
	// GID is the number of the group.
	GID int `json:"gid"`
	// Mode is in octal, like "0750".
	Mode string `json:"mode,omitempty"`
}

// ProbeSpec says how to find out how a container is.
type ProbeSpec struct {
	// Kind is "http", "tcp", "process", or "exec".
	Kind string `json:"kind"`
	// Port is the name of one of the container's ports, or empty for its first.
	Port string `json:"port,omitempty"`
	// Path is what an http probe asks for.
	Path string `json:"path,omitempty"`
	// Headers go along with an http probe.
	Headers []ProbeHeader `json:"headers,omitempty"`
	// Command is what an exec probe runs in the container, as its user and with its limits.
	// The copy is ready while it ends with 0. It belongs to what a copy is made of: the node
	// takes it from there, and nobody can send it another one.
	Command []string `json:"command,omitempty"`
	// PeriodSeconds is not supported yet: how often is up to the server.
	PeriodSeconds int `json:"period_seconds,omitempty"`
	// TimeoutSeconds is how long one probe may take.
	TimeoutSeconds int `json:"timeout_seconds,omitempty"`
	// Failures is how many probes in a row have to fail before a copy that was ready is
	// not any more, and Successes how many have to succeed before one is.
	Failures int `json:"failures,omitempty"`
	// Successes is how many in a row have to succeed before a copy is ready.
	Successes int `json:"successes,omitempty"`
}

// ProbeHeader is one header of an http probe.
type ProbeHeader struct {
	// Name is that of the header.
	Name string `json:"name"`
	// Value is what it says.
	Value string `json:"value"`
}

// The values that the fields above can have, and what they mean when left out.
const (
	EnvFromCopy    = "copy"
	EnvFromAddress = "address"
	EnvFromNode    = "node"
	EnvFromNothing = "nothing"

	RunPerAllocation = "per_allocation"
	RunPerChange     = "per_change"
	RerunAsk         = "ask"
	RerunAllowed     = "allowed"

	// SecretRaw is a secret whose content is one value, and SecretMap one that is a JSON
	// object of them. An encrypted file is always a map.
	SecretRaw = "raw"
	SecretMap = "map"

	// ReplaceStopFirst never runs two copies side by side for an update.
	ReplaceStopFirst = "stop_first"
	// ReplaceStartFirst is what a4s does by itself where it can.
	ReplaceStartFirst = "start_first"

	DefaultTerminationSeconds = 30
	DefaultInitTimeoutSeconds = 600
	DefaultShmMB              = 64
	DefaultProbeFailures      = 3
)

// Grouped reports whether a workload is in the long form.
func (g ContainerGroup) Grouped() bool { return len(g.Containers) > 0 }

// Termination is how long the containers may take to end, in seconds.
func (g ContainerGroup) Termination() int {
	if g.TerminationSeconds > 0 {
		return g.TerminationSeconds
	}
	return DefaultTerminationSeconds
}

// UsableResources is what a container can use at most.
func (c WorkloadContainer) UsableResources() Resources {
	if c.Limits == (Resources{}) {
		return c.Requests
	}
	return c.Limits
}

// Signal is what asks the process to end.
func (c WorkloadContainer) Signal() string {
	if c.StopSignal == "" {
		return "TERM"
	}
	return c.StopSignal
}

// Shm is the size of /dev/shm in megabytes.
func (c WorkloadContainer) Shm() int {
	if c.ShmMB > 0 {
		return c.ShmMB
	}
	return DefaultShmMB
}

// PortOf finds a port by its name. An empty name is the first one there is.
func (c WorkloadContainer) PortOf(name string) (int, bool) {
	for _, port := range c.Ports {
		if name == "" || port.Name == name {
			return port.Port, true
		}
	}
	return 0, false
}

func (s InitStep) perChange() bool   { return s.Run == RunPerChange }
func (s InitStep) mayRunAgain() bool { return s.Rerun == RerunAllowed }
func (s InitStep) attempts() int     { return max(1, s.MaxAttempts) }
func (s InitStep) TimeoutLimit() int {
	if s.TimeoutSeconds > 0 {
		return s.TimeoutSeconds
	}
	return DefaultInitTimeoutSeconds
}

// all lists every container of a group, the steps first.
func (g ContainerGroup) all() []WorkloadContainer {
	containers := make([]WorkloadContainer, 0, len(g.Init)+len(g.Containers))
	for _, step := range g.Init {
		containers = append(containers, step.WorkloadContainer)
	}
	return append(containers, g.Containers...)
}

// Step returns the init step with a name.
func (g ContainerGroup) Step(name string) (InitStep, bool) {
	for _, step := range g.Init {
		if step.Name == name {
			return step, true
		}
	}
	return InitStep{}, false
}

// clone copies a group, so that a caller editing its goal cannot change an action that was
// already authorized.
func (g ContainerGroup) clone() *ContainerGroup {
	raw, err := json.Marshal(g)
	if err != nil {
		// A group is plain data and always encodes.
		return &g
	}
	var clone ContainerGroup
	if err := json.Unmarshal(raw, &clone); err != nil {
		return &g
	}
	return &clone
}

// Clone copies a group. A nil one stays nil.
func (g *ContainerGroup) Clone() *ContainerGroup {
	if g == nil {
		return nil
	}
	return g.clone()
}

// carried returns the group as a create action has it, and nil for the short form.
func (g ContainerGroup) carried() *ContainerGroup {
	if !g.Grouped() {
		return nil
	}
	return g.clone()
}

// sameGroup reports whether two groups describe the same containers.
func sameGroup(a, b *ContainerGroup) bool {
	if a == nil || b == nil {
		return a == b
	}
	return groupText(*a) == groupText(*b)
}

func groupText(g ContainerGroup) string {
	raw, _ := json.Marshal(g)
	return string(raw)
}

// images lists every image a workload runs, each one once and in a fixed order.
func (w WorkloadSpec) images() []string {
	if !w.Grouped() {
		return []string{w.Image}
	}
	var images []string
	for _, container := range w.all() {
		if !slices.Contains(images, container.Image) {
			images = append(images, container.Image)
		}
	}
	return images
}

// attestedImages lists the images with what vouches for each of them.
func (w WorkloadSpec) attestedImages() []attestedImage {
	if !w.Grouped() {
		return []attestedImage{{w.Image, w.Attestation}}
	}
	var images []attestedImage
	for _, container := range w.all() {
		images = append(images, attestedImage{container.Image, container.Attestation})
	}
	return images
}

type attestedImage struct {
	image       string
	attestation *SignedAttestation
}

// charge is what one allocation takes from the capacity of its node. The steps are over
// before the containers start, so it is the larger of the two and not their sum.
func (g ContainerGroup) charge() Resources {
	var running, largest Resources
	for _, container := range g.Containers {
		running = running.Add(container.Requests)
	}
	for _, step := range g.Init {
		largest.CPUMillis = max(largest.CPUMillis, step.Requests.CPUMillis)
		largest.MemoryMB = max(largest.MemoryMB, step.Requests.MemoryMB)
	}
	return Resources{
		CPUMillis: max(running.CPUMillis, largest.CPUMillis), MemoryMB: max(running.MemoryMB, largest.MemoryMB),
	}
}

// effective fills in what the rest of a4s asks a workload for, from its containers. That
// is what the short form says directly: the image that names the version, the port of the
// service, and what a copy costs. Doing it again changes nothing.
func (w WorkloadSpec) effective() WorkloadSpec {
	if !w.Grouped() {
		return w
	}
	first := w.Containers[0]
	w.Image, w.Resources, w.GPU = first.Image, w.charge(), w.gpu()
	w.Port, _ = first.PortOf("")
	return w
}

// Effective returns the goal as the agents and the kernel work with it. It is never
// stored: what is in history is the document.
func (g Goal) Effective() Goal {
	g.Workload = g.Workload.effective()
	return g
}

// Digest identifies everything about a workload in the long form that a copy is made of.
// It is empty for the short form, whose parts a copy reports one by one.
//
// The version of a secret is part of it, so a rotated one replaces the copies. What says
// something about an image, about who may read a volume, or about how a volume is made the
// first time changes nothing in a copy that runs.
func (w WorkloadSpec) Digest() string {
	if !w.Grouped() {
		return ""
	}
	group := w.clone()
	for i := range group.Containers {
		group.Containers[i].Attestation, group.Containers[i].RollbackAttestation = nil, nil
	}
	for i := range group.Init {
		group.Init[i].Attestation, group.Init[i].RollbackAttestation = nil, nil
	}
	type mounted struct {
		Name     string `json:"name"`
		ReadOnly bool   `json:"read_only"`
		Shared   bool   `json:"shared"`
	}
	type held struct {
		Name    string `json:"name"`
		Version string `json:"version"`
		Format  string `json:"format"`
	}
	content := struct {
		Group   *ContainerGroup `json:"group"`
		Volumes []mounted       `json:"volumes"`
		Secrets []held          `json:"secrets"`
	}{Group: group}
	for _, ref := range w.Volumes {
		content.Volumes = append(content.Volumes, mounted{ref.Name, ref.ReadOnly, ref.Shared})
	}
	for _, ref := range w.Secrets {
		content.Secrets = append(content.Secrets, held{ref.Name, ref.Version, ref.Format})
	}
	raw, _ := json.Marshal(content)
	return "v1:" + digestOf(string(raw))
}

// initDigest identifies the steps of a workload in their order. A step that has to run
// once for every change is done once for each of these.
//
// The versions of secrets are left out: a new password is no reason to migrate again. So
// is what an attestation says. Everything else counts for all steps together, because a
// backup before a migration has to be made again when only the migration has changed.
func (g ContainerGroup) initDigest() string {
	steps := slices.Clone(g.Init)
	for i := range steps {
		steps[i].Attestation, steps[i].RollbackAttestation = nil, nil
	}
	raw, _ := json.Marshal(steps)
	return "v1:" + digestOf(string(raw))
}

// withImage returns the workload with one image in place of another in every container, for
// a rollback that an operator approved. It reports false for a workload of several images:
// which of them failed is not known, so its old goal has to be submitted again instead.
func (w WorkloadSpec) withImage(from, to string) (WorkloadSpec, bool) {
	if !w.Grouped() {
		w.Image, w.Attestation = to, w.RollbackAttestation
		return w, true
	}
	if images := w.images(); len(images) != 1 || images[0] != from {
		return w, false
	}
	group := *w.clone()
	for i := range group.Containers {
		group.Containers[i].Image, group.Containers[i].Attestation = to, group.Containers[i].RollbackAttestation
	}
	for i := range group.Init {
		group.Init[i].Image, group.Init[i].Attestation = to, group.Init[i].RollbackAttestation
	}
	w.ContainerGroup = group
	return w.effective(), true
}

// ownerFor is who a new volume is made for: whoever the goal names, or else the first
// container that writes to it.
func (w WorkloadSpec) ownerFor(ref VolumeRef) *VolumeOwner {
	if ref.Owner != nil || ref.Shared || !w.Grouped() {
		return ref.Owner
	}
	for _, container := range append(slices.Clone(w.Containers), w.all()...) {
		if container.User == nil || container.User.UID == nil || container.User.GID == nil {
			continue
		}
		for _, mount := range container.Mounts {
			if mount.Volume == ref.Name && !mount.ReadOnly {
				return &VolumeOwner{UID: *container.User.UID, GID: *container.User.GID}
			}
		}
	}
	return nil
}

// newVolume is the reference a volume is made from. The kernel works it out again, so an
// agent cannot give a volume to somebody else.
func (w WorkloadSpec) newVolume(ref VolumeRef) VolumeRef {
	ref.Owner = w.ownerFor(ref)
	return ref
}

// declaredProbe returns how a workload with containers wants to be asked whether it serves,
// in place of what is asked when it says nothing.
func (w WorkloadSpec) declaredProbe(target ProbeTarget) ProbeTarget {
	if !w.Grouped() || w.Engine != "" || w.Containers[0].Ready == nil {
		return target
	}
	ready := w.Containers[0].Ready
	target.Kind, target.Path, target.Headers = ready.Kind, ready.Path, slices.Clone(ready.Headers)
	if ready.Kind != ProbeProcess && ready.Kind != ProbeExec {
		target.Port, _ = w.Containers[0].PortOf(ready.Port)
	}
	target.TimeoutSeconds, target.Successes = ready.TimeoutSeconds, max(1, ready.Successes)
	target.Failures = DefaultProbeFailures
	if ready.Failures > 0 {
		target.Failures = ready.Failures
	}
	return target
}

// ContainerID is what one container of an allocation is called on its node.
func ContainerID(allocation, container string) string { return allocation + "." + container }

// joined is for messages.
func joined(names []string) string { return strings.Join(names, ", ") }
