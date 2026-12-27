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
	// Selects the long form: the 1 to 8 containers that run side by side in each replica.
	// They share one address. The first port of the first container is the port of the
	// workload.
	Containers []WorkloadContainer `json:"containers,omitempty"`
	// Steps that run in order before the containers start, at most 8. Each must exit with
	// code 0. Requires `containers`, and is rejected for a job.
	Init []InitStep `json:"init,omitempty"`
	// Text files that containers can mount, at most 128, with at most 64 KiB each and 192 KiB
	// together. Requires `containers`.
	Configs []Config `json:"configs,omitempty"`
	// Temporary directories that start empty: in memory for one container, or on disk for the
	// whole replica. Requires `containers`.
	Scratch []ScratchVolume `json:"scratch,omitempty"`
	// Directories and files of the node that containers can mount. Each needs a grant in the
	// workload policy of the server and in the container ceiling of the node. Requires
	// `containers`. See WorkloadPolicy.
	HostPaths []HostPath `json:"host_paths,omitempty"`
	// Additional settings for name resolution. Requires `containers`.
	DNS *DNSConfig `json:"dns,omitempty"`
	// Additional names of the workload below `cluster.local`, at most 16, for applications
	// that were written for Kubernetes. Requires `containers`.
	Services []ServiceAlias `json:"services,omitempty"`
	// Language models that the containers can call through the model gateway of the node, which
	// holds the API keys and enforces a budget. Requires `containers`.
	Models *ModelAccess `json:"models,omitempty"`
	// Arbitrary text of at most 256 bytes. Changing it replaces the replicas even if nothing
	// else has changed. Requires `containers`.
	Revision string `json:"revision,omitempty"`
	// Time that the containers have to exit after the stop signal, in seconds, 1 to 110.
	// Default: 30. Requires `containers`.
	TerminationSeconds int `json:"termination_seconds,omitempty"`
}

// WorkloadContainer is one container of the long form.
type WorkloadContainer struct {
	// Required. Unique among the containers and init steps, and used in logs and metrics.
	// Lowercase letters, digits and single dashes.
	Name string `json:"name"`
	// Required. Container image pinned by digest, as in
	// `registry.example/app:1.4@sha256:DIGEST`. The tag is informational.
	Image string `json:"image"`
	// Signed statement of the builder that it produced the image, verified before the image
	// is pulled. Required on a server with `--require-signed-images`, the default in
	// production.
	Attestation *SignedAttestation `json:"attestation,omitempty"`
	// Signed statement for the image that an approved rollback returns to.
	RollbackAttestation *SignedAttestation `json:"rollback_attestation,omitempty"`
	// Replaces the entrypoint of the image and drops its default arguments. At most 64
	// entries of 4 KiB each.
	Command []string `json:"command,omitempty"`
	// Replaces the default arguments of the image. At most 64 entries of 4 KiB each.
	Args []string `json:"args,omitempty"`
	// Working directory, as an absolute path. Default: that of the image.
	WorkDir string `json:"workdir,omitempty"`
	// Environment variables, at most 128. They extend and override those of the image.
	Env []ContainerEnv `json:"env,omitempty"`
	// TCP ports that the container listens on, each unique within the workload.
	Ports []ContainerPort `json:"ports,omitempty"`
	// Required. Numeric user and group that the process runs as.
	User *ContainerUser `json:"user,omitempty"`
	// Volumes, configs, secrets, scratch directories and host paths to mount, at most 32.
	Mounts []ContainerMount `json:"mounts,omitempty"`
	// Required. CPU and memory that a4s reserves on the node.
	Requests Resources `json:"requests"`
	// Maximum CPU and memory that the container can use. Both values must be at least those
	// of Requests. Default: the same as Requests.
	Limits Resources `json:"limits,omitzero"`
	// GPUs that the container uses. Allowed on one container of a workload, and on no init
	// step.
	GPU *GPURequest `json:"gpu,omitempty"`
	// Allows writes to the file system of the image. They are lost with the container.
	// Default: `false`, read-only.
	WritableRoot bool `json:"writable_root,omitempty"`
	// Linux capabilities to add. Each needs a grant. Allowed: `CHOWN`, `DAC_OVERRIDE`,
	// `DAC_READ_SEARCH`, `FOWNER`, `KILL`, `NET_BIND_SERVICE`, `NET_RAW`, `SETGID` and
	// `SETUID`.
	AddCapabilities []string `json:"add_capabilities,omitempty"`
	// Size of `/dev/shm` in MiB, 1 to 4096. It counts toward the memory limit. Default: 64.
	ShmMB int `json:"shm_mb,omitempty"`
	// Signal that asks the process to exit: `TERM`, `INT` or `QUIT`. Default: `TERM`.
	StopSignal string `json:"stop_signal,omitempty"`
	// Not supported yet. A goal that sets it is rejected.
	PreStopSeconds int `json:"pre_stop_seconds,omitempty"`
	// Readiness probe. Allowed on the first container only, and not for a job. Default: a TCP
	// connection to the first port, or a running process if there is no port.
	Ready *ProbeSpec `json:"ready,omitempty"`
	// Not supported yet. A goal that sets it is rejected.
	Startup *ProbeSpec `json:"startup,omitempty"`
	// Not supported yet. A goal that sets it is rejected.
	Live *ProbeSpec `json:"live,omitempty"`
}

// InitStep is a container that must exit with code 0 before the containers of the workload
// start. It has the fields of a container, except that `ports`, `ready` and `gpu` are
// rejected.
type InitStep struct {
	WorkloadContainer
	// When the step runs. `per_allocation` (default): once for each replica. `per_change`:
	// once for each version of the init steps, such as a migration. `per_change` requires a
	// workload with one replica.
	Run string `json:"run,omitempty"`
	// Action when an attempt fails or its result is unknown. `ask` (default): the goal is
	// blocked until an operator decides. `allowed`: the step can run again without a
	// decision.
	Rerun string `json:"rerun,omitempty"`
	// Maximum number of attempts, 1 to 10. More than 1 requires `rerun` to be `allowed`.
	// Default: 1.
	MaxAttempts int `json:"max_attempts,omitempty"`
	// Time limit of one attempt, in seconds, 1 to 86400. Default: 600.
	TimeoutSeconds int `json:"timeout_seconds,omitempty"`
}

// ServiceAlias is an additional DNS name of a workload.
//
// Only names below ClusterDomain are accepted, so that no goal can take a name that belongs
// to somebody else in public DNS.
type ServiceAlias struct {
	// Required. Full name below `cluster.local`, such as `store.shop.svc.cluster.local`. It
	// can belong to only one goal.
	Name string `json:"name"`
	// Port mappings, at most 32.
	Ports []ServicePort `json:"ports,omitempty"`
	// Also gives each replica a name below this one: with `db`, replica 1 is `db-1.NAME`. The
	// same works with the name of the workload. Requires volumes with `each`.
	Replicas string `json:"replicas,omitempty"`
}

// ServicePort maps a port that clients use to a port that a container listens on. All names
// of a workload share one address, so a port can lead to only one container port.
type ServicePort struct {
	// Required. TCP port that clients connect to, 1 to 65535.
	Port int `json:"port"`
	// Required. TCP port that a container listens on, 1 to 65535.
	To int `json:"to"`
}

// ContainerEnv is an environment variable. Exactly one of `value`, `secret` and `from` is
// required.
type ContainerEnv struct {
	// Required. Letters, digits and underscores, not starting with a digit, at most 128
	// characters.
	Name string `json:"name"`
	// Literal value, at most 4 KiB. Stored in plain text in the goal and the event log.
	// Rejected for a name that indicates a credential, such as `DB_PASSWORD`: use Secret.
	Value string `json:"value,omitempty"`
	// Reads the value from a secret.
	Secret *SecretKey `json:"secret,omitempty"`
	// Reads the value from the replica: `copy` is its name, `address` its IP address, `node`
	// the identifier of its node, `nothing` an empty string.
	From string `json:"from,omitempty"`
	// A change of Value does not replace replicas that run. New replicas get the new value. Such
	// a value is public, whatever the variable is called. Default: `false`.
	Live bool `json:"live,omitempty"`
}

// SecretKey selects a value from one of the `secrets` of the workload.
type SecretKey struct {
	// Required. The `name` of an entry in `secrets` of the workload.
	Name string `json:"name"`
	// Entry of the secret. Required if its `format` is `map`, rejected if it is `raw`.
	Key string `json:"key,omitempty"`
}

// ContainerPort is a TCP port that a container listens on.
type ContainerPort struct {
	// Identifier for use in a probe, unique within the container. Lowercase letters, digits
	// and dashes, at most 63 characters.
	Name string `json:"name,omitempty"`
	// Required. TCP port, 1 to 65535.
	Port int `json:"port"`
}

// ContainerUser is the numeric identity of a process. It is required because an image can run
// as root by default.
type ContainerUser struct {
	// Required. User ID, 0 to 2147483646. 0 is root and needs a grant.
	UID *int `json:"uid"`
	// Required. Primary group ID, 0 to 2147483646.
	GID *int `json:"gid"`
	// Supplementary group IDs, at most 16.
	Groups []int `json:"groups,omitempty"`
}

// ContainerMount mounts one source at a path. Exactly one of `volume`, `config`, `secret`,
// `scratch`, `host_path` and `files` is required.
type ContainerMount struct {
	// The `name` of an entry in `volumes` of the workload.
	Volume string `json:"volume,omitempty"`
	// The `name` of an entry in `configs` of the workload. Mounted read-only.
	Config string `json:"config,omitempty"`
	// The `name` of an entry in `secrets` of the workload. Mounted read-only.
	Secret string `json:"secret,omitempty"`
	// The `name` of an entry in `scratch` of the workload.
	Scratch string `json:"scratch,omitempty"`
	// The `name` of an entry in `host_paths` of the workload.
	HostPath string `json:"host_path,omitempty"`
	// Entry of the secret. Required if its `format` is `map`, rejected if it is `raw`.
	Key string `json:"key,omitempty"`
	// Required. Absolute path in the container. Rejected: `/`, `/etc/hosts`,
	// `/etc/resolv.conf`, and paths in `/proc`, `/sys`, `/dev` and `/.a4s`.
	Path string `json:"path"`
	// Relative path of a directory or file inside a volume or an on-disk scratch directory,
	// mounted instead of the whole. Created as a directory if it does not exist.
	SubPath string `json:"sub_path,omitempty"`
	// Makes a file from a secret executable. Rejected for other sources: a config has its own
	// `executable`.
	Executable bool `json:"executable,omitempty"`
	// Mounts a volume or a host path without write access. Required if the source is
	// read-only. Default: `false`.
	ReadOnly bool `json:"read_only,omitempty"`
	// Builds a directory from configs and secrets, at most 128 files. It hides what the image
	// has at this path.
	Files []MountedFile `json:"files,omitempty"`
}

// MountedFile is one file of a directory that is built from configs and secrets. Exactly one
// of `config` and `secret` is required.
type MountedFile struct {
	// Required. File path relative to the path of the mount.
	Name string `json:"name"`
	// The `name` of an entry in `configs` of the workload.
	Config string `json:"config,omitempty"`
	// The `name` of an entry in `secrets` of the workload.
	Secret string `json:"secret,omitempty"`
	// Entry of the secret. Required if its `format` is `map`, rejected if it is `raw`.
	Key string `json:"key,omitempty"`
	// Makes a file from a secret executable. Rejected for a config, which has its own
	// `executable`.
	Executable bool `json:"executable,omitempty"`
}

// Config is a text file that containers can mount.
type Config struct {
	// Required. Identifier that mounts refer to. Lowercase letters, digits and dashes, at
	// most 63 characters.
	Name string `json:"name"`
	// Text of the file, at most 64 KiB. Stored in plain text in the goal and the event log.
	Content string `json:"content"`
	// File beside the goal document that holds the text, as a path relative to the document.
	// Replaces Content, see Goal.Inlined.
	From string `json:"from,omitempty"`
	// Makes the file executable. Default: `false`.
	Executable bool `json:"executable,omitempty"`
}

// ScratchVolume is a temporary directory that starts empty.
type ScratchVolume struct {
	// Required. Identifier that mounts refer to. Lowercase letters, digits and dashes, at
	// most 63 characters.
	Name string `json:"name"`
	// Size limit of a directory in memory, in MiB, 1 to 1024. It counts toward the memory
	// limit of the container. Required unless OnDisk is set, which has no size limit and
	// rejects it.
	SizeMB int `json:"size_mb"`
	// Stores the directory on the disk of the node. All containers and init steps of a
	// replica can mount it, and it is kept until the replica is replaced. Default: `false`:
	// in memory, for one container, and empty at each start of it.
	OnDisk bool `json:"on_disk,omitempty"`
}

// HostPath is a directory or file of the node that containers can mount.
type HostPath struct {
	// Required. Identifier that mounts refer to. Lowercase letters, digits and dashes, at
	// most 63 characters.
	Name string `json:"name"`
	// Required. Absolute path on the node. The root directory and the directories of the
	// kernel, of containerd and of a4s are rejected.
	Path string `json:"path"`
	// Allows containers to write. Default: `false`, read-only.
	Write bool `json:"write,omitempty"`
}

// DNSConfig changes how containers resolve names.
type DNSConfig struct {
	// Not supported yet. A goal that sets it is rejected: containers use the name server of
	// the node.
	Servers []string `json:"servers,omitempty"`
	// Domains to append to a name with fewer than five dots, before the name itself is tried.
	// At most 6.
	Search []string `json:"search,omitempty"`
}

// VolumeOwner is the owner of a volume at its creation. It does not change an existing
// volume.
type VolumeOwner struct {
	// User ID, 0 to 2147483646.
	UID int `json:"uid"`
	// Group ID, 0 to 2147483646.
	GID int `json:"gid"`
	// Permissions in octal. Default: `0750`.
	Mode string `json:"mode,omitempty"`
}

// ProbeSpec describes how a4s determines whether a container serves.
type ProbeSpec struct {
	// Required. Condition for success. `http`: a GET request returns status 200 to 399.
	// `https`: the same over TLS, with any certificate. `tcp`: a connection opens. `exec`: a command exits with code 0. `process`: the process
	// runs.
	Kind string `json:"kind"`
	// The `name` of the container port, for `http`, `https` and `tcp`. Default: the first port.
	Port string `json:"port,omitempty"`
	// Absolute path of the request, for `http` and `https`. Default: `/`.
	Path string `json:"path,omitempty"`
	// Request headers, for `http` and `https`, at most 8.
	Headers []ProbeHeader `json:"headers,omitempty"`
	// Program and arguments, for `exec`, at most 64 entries. It runs in the container, as its
	// user and within its limits.
	//
	// It is part of what a replica is made of. The node takes it from there, and nobody can
	// send it another one.
	Command []string `json:"command,omitempty"`
	// Not supported yet. A goal that sets it is rejected: the server decides how often it
	// probes.
	PeriodSeconds int `json:"period_seconds,omitempty"`
	// Time limit of one probe, in seconds, 1 to 30. Default: 3.
	TimeoutSeconds int `json:"timeout_seconds,omitempty"`
	// Consecutive failures until a ready replica counts as not ready, 1 to 120. Default: 3. A
	// process that has ended counts at once.
	Failures int `json:"failures,omitempty"`
	// Consecutive successes until a replica counts as ready, 1 to 10. Default: 1.
	Successes int `json:"successes,omitempty"`
}

// ProbeHeader is a request header of an HTTP probe.
type ProbeHeader struct {
	// Required. Header name. One that indicates a credential is rejected.
	Name string `json:"name"`
	// Header value, at most 1024 bytes. Stored in plain text in the goal and the event log.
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
		group.Containers[i].Env = settled(group.Containers[i].Env)
	}
	for i := range group.Init {
		group.Init[i].Attestation, group.Init[i].RollbackAttestation = nil, nil
		group.Init[i].Env = settled(group.Init[i].Env)
	}
	group.Services = slices.Clone(group.Services)
	for i := range group.Services {
		// A name for others, of which a copy knows nothing.
		group.Services[i].Replicas = ""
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

// settled leaves out the values that may change while a copy runs.
func settled(env []ContainerEnv) []ContainerEnv {
	if !slices.ContainsFunc(env, func(variable ContainerEnv) bool { return variable.Live }) {
		return env
	}
	env = slices.Clone(env)
	for i := range env {
		if env[i].Live {
			env[i].Value, env[i].From = "", ""
		}
	}
	return env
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
		steps[i].Env = settled(steps[i].Env)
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
			if mount.Volume == ref.Declared() && !mount.ReadOnly {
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
	// What the goal calls it matters to whoever mounts it.
	ref.As = ""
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
