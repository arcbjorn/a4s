package control

import (
	"fmt"
	"path"
	"regexp"
	"slices"
	"strings"
)

// Bounds on a workload with containers. A group travels in one signed envelope and is kept
// by the node as one line, so all of it together stays far below what either can hold.
const (
	maxContainers     = 8
	maxInitSteps      = 8
	maxMounts         = 32
	maxConfigs        = 128
	maxMountedFiles   = 128
	maxConfigBytes    = 64 << 10
	maxConfigTotal    = 192 << 10
	maxArguments      = 64
	maxArgumentBytes  = 4 << 10
	maxScratchMB      = 1024
	maxShmMB          = 4096
	maxReaders        = 8
	maxUserGroups     = 16
	maxUserID         = 1<<31 - 2
	maxTermination    = 110
	maxInitAttempts   = 10
	maxInitTimeout    = 86400
	maxProbeTimeout   = 30
	maxProbeFailures  = 120
	maxProbeSuccesses = 10
	maxProbeHeaders   = 8
	maxServices       = 16
	maxServicePorts   = 32
	maxSearchDomains  = 6
	maxRevision       = 256
	// maxContainerID is the longest name that containerd takes.
	maxContainerID = 76
)

var (
	containerNamePattern = regexp.MustCompile(`^[a-z0-9]+(?:-[a-z0-9]+)*$`)
	volumeModePattern    = regexp.MustCompile(`^0?[0-7]{3,4}$`)
	domainPattern        = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?(\.[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?)*$`)
	headerPattern        = regexp.MustCompile("^[A-Za-z0-9!#$%&'*+.^_`|~-]{1,128}$")
)

// validateReplace checks how a workload wants to be updated, in either form.
func validateReplace(w WorkloadSpec) error {
	switch w.Replace {
	case "", ReplaceStopFirst, ReplaceStartFirst:
	default:
		return fmt.Errorf("replace must be %q or %q, not %q", ReplaceStopFirst, ReplaceStartFirst, w.Replace)
	}
	if w.Replace == ReplaceStartFirst && w.HasDurableData() {
		return fmt.Errorf("replace %q is not for a workload with volumes: only one copy at a time can write to them", ReplaceStartFirst)
	}
	return nil
}

// validateForms keeps the short and the long form of a workload apart. A goal that says
// something in both would leave open which one counts.
func validateForms(w WorkloadSpec) error {
	if !w.Grouped() {
		switch {
		case len(w.Init) > 0, len(w.Configs) > 0, len(w.Scratch) > 0, len(w.HostPaths) > 0, w.DNS != nil, w.TerminationSeconds != 0,
			len(w.Services) > 0, w.Revision != "", w.Models != nil:
			return fmt.Errorf("init, configs, scratch, host_paths, dns, services, models, revision, and termination_seconds are for a workload with containers")
		}
		for _, ref := range w.Volumes {
			if ref.Owner != nil {
				return fmt.Errorf("volume %q has an owner, which is for a workload with containers; otherwise it is the user of the workload", ref.Name)
			}
		}
		for _, ref := range w.Secrets {
			if ref.Format != "" {
				return fmt.Errorf("secret %q has a format, which is for a workload with containers", ref.Name)
			}
		}
		return nil
	}
	switch {
	case w.Image != "", w.Port != 0, w.Resources != (Resources{}), !w.LaunchSpec.IsZero(), w.Attestation != nil, w.RollbackAttestation != nil:
		return fmt.Errorf("a workload with containers has its image, port, resources, launch settings, and attestations in them, and not beside them")
	case w.Engine != "" && len(w.Containers) != 1:
		return fmt.Errorf("a %s database has exactly one container", w.Engine)
	}
	return nil
}

// validateGroup enforces what a workload with containers may declare.
func validateGroup(w WorkloadSpec) error {
	if !w.Grouped() {
		return nil
	}
	if err := checkSupported(w); err != nil {
		return err
	}
	if len(w.Containers) > maxContainers || len(w.Init) > maxInitSteps {
		return fmt.Errorf("a workload has at most %d containers and %d init steps", maxContainers, maxInitSteps)
	}
	if w.TerminationSeconds < 0 || w.TerminationSeconds > maxTermination {
		return fmt.Errorf("termination_seconds must be between 1 and %d", maxTermination)
	}
	has, err := declaredSources(w)
	if err != nil {
		return err
	}
	if err := validateServices(w); err != nil {
		return err
	}
	if w.DNS != nil {
		if len(w.DNS.Search) > maxSearchDomains {
			return fmt.Errorf("dns has more than %d search domains", maxSearchDomains)
		}
		for _, domain := range w.DNS.Search {
			if len(domain) > 253 || !domainPattern.MatchString(domain) {
				return fmt.Errorf("dns search %q is not a domain", domain)
			}
		}
	}
	if err := plainText(w.Revision); err != nil || len(w.Revision) > maxRevision {
		return fmt.Errorf("revision must be plain text of at most %d bytes", maxRevision)
	}
	names, ports := make(map[string]bool), make(map[int]string)
	longest := AllocationID(w.Name, max(w.Replicas, 1))
	for _, container := range w.all() {
		if !containerNamePattern.MatchString(container.Name) {
			return fmt.Errorf("container name %q must be lowercase letters and digits, with single dashes between them", container.Name)
		}
		if names[container.Name] {
			return fmt.Errorf("two containers or init steps are called %q", container.Name)
		}
		names[container.Name] = true
		if id := ContainerID(longest, container.Name); len(id) > maxContainerID {
			return fmt.Errorf("container name %q is too long: with that of the workload it makes %d characters, and %d are possible",
				container.Name, len(id), maxContainerID)
		}
		if err := validateContainer(w, container, has); err != nil {
			return fmt.Errorf("container %q: %w", container.Name, err)
		}
	}
	for _, container := range w.Containers {
		for _, port := range container.Ports {
			// They share one address.
			if other, taken := ports[port.Port]; taken {
				return fmt.Errorf("containers %q and %q both listen on port %d", other, container.Name, port.Port)
			}
			ports[port.Port] = container.Name
		}
	}
	for _, step := range w.Init {
		if err := validateInitStep(step); err != nil {
			return fmt.Errorf("init step %q: %w", step.Name, err)
		}
	}
	for index, container := range w.Containers {
		if index > 0 && container.Ready != nil {
			return fmt.Errorf("container %q: ready is for the first container, which is the one that is asked for", container.Name)
		}
	}
	if err := validateModels(w, has); err != nil {
		return err
	}
	return checkUsed(w, has)
}

// sources is what a workload has that a container can mount.
type sources struct {
	volumes   map[string]VolumeRef
	configs   map[string]bool
	secrets   map[string]SecretRef
	scratch   map[string]ScratchVolume
	hostPaths map[string]HostPath
	used      map[string]string
}

func declaredSources(w WorkloadSpec) (sources, error) {
	has := sources{
		volumes: make(map[string]VolumeRef), configs: make(map[string]bool), secrets: make(map[string]SecretRef),
		scratch: make(map[string]ScratchVolume), hostPaths: make(map[string]HostPath), used: make(map[string]string),
	}
	for _, ref := range w.Volumes {
		if ref.MountPath != "" {
			return has, fmt.Errorf("volume %q has a mount path, which each container says for itself", ref.Name)
		}
		if owner := ref.Owner; owner != nil {
			if ref.Shared {
				return has, fmt.Errorf("volume %q belongs to another workload, so its owner is not decided here", ref.Name)
			}
			if err := validateID(owner.UID); err != nil {
				return has, fmt.Errorf("volume %q owner: %w", ref.Name, err)
			}
			if err := validateID(owner.GID); err != nil {
				return has, fmt.Errorf("volume %q owner: %w", ref.Name, err)
			}
			if owner.Mode != "" && !volumeModePattern.MatchString(owner.Mode) {
				return has, fmt.Errorf("volume %q mode must be in octal like \"0750\", not %q", ref.Name, owner.Mode)
			}
		}
		has.volumes[ref.Name] = ref
	}
	for _, ref := range w.Secrets {
		if ref.MountPath != "" || ref.Key != "" || len(ref.Env) > 0 {
			return has, fmt.Errorf("secret %q has a path, key, or env, which each container says for itself", ref.Name)
		}
		switch ref.Format {
		case "", SecretRaw:
			if IsSecretFile(ref.Version) {
				return has, fmt.Errorf("secret %q is an encrypted file, so its format is %q", ref.Name, SecretMap)
			}
		case SecretMap:
		default:
			return has, fmt.Errorf("secret %q format must be %q or %q, not %q", ref.Name, SecretRaw, SecretMap, ref.Format)
		}
		has.secrets[ref.Name] = ref
	}
	if len(w.Configs) > maxConfigs {
		return has, fmt.Errorf("a workload has at most %d configs", maxConfigs)
	}
	total := 0
	for _, config := range w.Configs {
		if !namePattern.MatchString(config.Name) || has.configs[config.Name] {
			return has, fmt.Errorf("config name %q must be lowercase DNS-style text and used once", config.Name)
		}
		if len(config.Content) > maxConfigBytes {
			return has, fmt.Errorf("config %q is over %d bytes; put it into the image or on a volume", config.Name, maxConfigBytes)
		}
		if err := plainText(config.Content); err != nil {
			return has, fmt.Errorf("config %q %w", config.Name, err)
		}
		if total += len(config.Content); total > maxConfigTotal {
			return has, fmt.Errorf("the configs hold over %d bytes together", maxConfigTotal)
		}
		has.configs[config.Name] = true
	}
	for _, scratch := range w.Scratch {
		if _, twice := has.scratch[scratch.Name]; twice || !namePattern.MatchString(scratch.Name) {
			return has, fmt.Errorf("scratch name %q must be lowercase DNS-style text and used once", scratch.Name)
		}
		switch {
		case scratch.OnDisk && scratch.SizeMB != 0:
			// Saying a size would read as if somebody kept to it.
			return has, fmt.Errorf("scratch %q is on the disk, where nothing holds it to a size_mb", scratch.Name)
		case !scratch.OnDisk && (scratch.SizeMB < 1 || scratch.SizeMB > maxScratchMB):
			return has, fmt.Errorf("scratch %q must have a size_mb between 1 and %d", scratch.Name, maxScratchMB)
		}
		has.scratch[scratch.Name] = scratch
	}
	for _, host := range w.HostPaths {
		if _, twice := has.hostPaths[host.Name]; twice || !namePattern.MatchString(host.Name) {
			return has, fmt.Errorf("host path name %q must be lowercase DNS-style text and used once", host.Name)
		}
		if err := ValidateHostPath(host.Path); err != nil {
			return has, err
		}
		has.hostPaths[host.Name] = host
	}
	return has, nil
}

func validateContainer(w WorkloadSpec, c WorkloadContainer, has sources) error {
	if !digestPattern.MatchString(c.Image) {
		return fmt.Errorf("image must be pinned by sha256 digest")
	}
	for _, list := range []struct {
		name    string
		entries []string
	}{{"command", c.Command}, {"args", c.Args}} {
		if len(list.entries) > maxArguments {
			return fmt.Errorf("%s has more than %d entries", list.name, maxArguments)
		}
		for i, entry := range list.entries {
			if len(entry) > maxArgumentBytes {
				return fmt.Errorf("%s entry %d is over %d bytes", list.name, i, maxArgumentBytes)
			}
			if err := plainText(entry); err != nil {
				return fmt.Errorf("%s entry %d %w", list.name, i, err)
			}
		}
	}
	if len(c.Command) > 0 && c.Command[0] == "" {
		return fmt.Errorf("command must name a program")
	}
	if c.WorkDir != "" && (!strings.HasPrefix(c.WorkDir, "/") || path.Clean(c.WorkDir) != c.WorkDir || strings.ContainsRune(c.WorkDir, 0)) {
		return fmt.Errorf("workdir %q must be absolute and clean", c.WorkDir)
	}
	if err := validateContainerEnv(c.Env, has); err != nil {
		return err
	}
	if err := validateContainerMounts(c, has); err != nil {
		return err
	}
	names := make(map[string]bool)
	for _, port := range c.Ports {
		if port.Port < 1 || port.Port > 65535 {
			return fmt.Errorf("port must be between 1 and 65535, not %d", port.Port)
		}
		if port.Name != "" && (!namePattern.MatchString(port.Name) || names[port.Name]) {
			return fmt.Errorf("port name %q must be lowercase DNS-style text and used once", port.Name)
		}
		names[port.Name] = port.Name != ""
	}
	if c.Requests.CPUMillis < 1 || c.Requests.MemoryMB < 1 {
		return fmt.Errorf("requests must name cpu_millis and memory_mb")
	}
	if usable := c.UsableResources(); !c.Requests.Fits(usable) {
		return fmt.Errorf("limits must be at least what it requests, in both cpu_millis and memory_mb")
	}
	if c.User == nil || c.User.UID == nil || c.User.GID == nil {
		return fmt.Errorf("user must name a uid and a gid: the image may say root, and nobody sees that before it runs")
	}
	if len(c.User.Groups) > maxUserGroups {
		return fmt.Errorf("user has more than %d groups", maxUserGroups)
	}
	for _, id := range append([]int{*c.User.UID, *c.User.GID}, c.User.Groups...) {
		if err := validateID(id); err != nil {
			return fmt.Errorf("user: %w", err)
		}
	}
	if err := ValidateCapabilities(c.AddCapabilities); err != nil {
		return err
	}
	if c.ShmMB < 0 || c.ShmMB > maxShmMB {
		return fmt.Errorf("shm_mb must be between 1 and %d", maxShmMB)
	}
	switch c.StopSignal {
	case "", "TERM", "INT", "QUIT":
	default:
		return fmt.Errorf("stop_signal must be TERM, INT, or QUIT, not %q", c.StopSignal)
	}
	if c.Ready != nil {
		if err := validateProbe(*c.Ready, c); err != nil {
			return fmt.Errorf("ready: %w", err)
		}
		if w.Engine != "" {
			return fmt.Errorf("ready: a %s database is asked whether it accepts connections", w.Engine)
		}
	}
	return nil
}

func validateID(id int) error {
	if id < 0 || id > maxUserID {
		return fmt.Errorf("id %d must be between 0 and %d", id, maxUserID)
	}
	return nil
}

func validateContainerEnv(env []ContainerEnv, has sources) error {
	if len(env) > maxLaunchEntries {
		return fmt.Errorf("env has more than %d entries", maxLaunchEntries)
	}
	names := make(map[string]bool, len(env))
	for _, variable := range env {
		if !envNamePattern.MatchString(variable.Name) {
			return fmt.Errorf("env name %q must be letters, digits, and underscores", variable.Name)
		}
		if names[variable.Name] {
			return fmt.Errorf("env %q is set twice", variable.Name)
		}
		names[variable.Name] = true
		given := 0
		for _, set := range []bool{variable.Value != "", variable.Secret != nil, variable.From != ""} {
			if set {
				given++
			}
		}
		if given != 1 {
			return fmt.Errorf("env %q needs either a value, or a secret, or a from", variable.Name)
		}
		switch variable.From {
		case "":
		case EnvFromCopy, EnvFromAddress, EnvFromNode, EnvFromNothing:
			if variable.Live && variable.From != EnvFromNothing {
				return fmt.Errorf("variable %q is live, which is for a value", variable.Name)
			}
			continue
		default:
			return fmt.Errorf("env %q: from must be %q, %q, %q or %q, not %q",
				variable.Name, EnvFromCopy, EnvFromAddress, EnvFromNode, EnvFromNothing, variable.From)
		}
		if variable.Secret != nil {
			if err := has.takeSecret(variable.Secret.Name, variable.Secret.Key); err != nil {
				return fmt.Errorf("env %q: %w", variable.Name, err)
			}
			continue
		}
		if namesCredential(variable.Name) && !variable.Live {
			return fmt.Errorf("env %q looks like a credential, and goals are kept in plain text; take it from a secret", variable.Name)
		}
		if len(variable.Value) > maxArgumentBytes {
			return fmt.Errorf("env %q is over %d bytes", variable.Name, maxArgumentBytes)
		}
		if err := plainText(variable.Value); err != nil {
			return fmt.Errorf("env %q %w", variable.Name, err)
		}
	}
	return nil
}

// takeSecret checks a use of a secret against how the workload declares it.
func (s sources) takeSecret(name, key string) error {
	ref, declared := s.secrets[name]
	if !declared {
		return fmt.Errorf("secret %q is not among the secrets of the workload", name)
	}
	if ref.Format == SecretMap {
		if !secretKeyPattern.MatchString(key) {
			return fmt.Errorf("secret %q has several entries, so a key has to name one", name)
		}
	} else if key != "" {
		return fmt.Errorf("secret %q is one value, so there is no key %q in it", name, key)
	}
	s.used["secret "+name] = name
	return nil
}

func validateContainerMounts(c WorkloadContainer, has sources) error {
	if len(c.Mounts) > maxMounts {
		return fmt.Errorf("it has more than %d mounts", maxMounts)
	}
	taken := make(map[string]bool)
	for _, mount := range c.Mounts {
		if err := validateFilePath(mount.Path); err != nil {
			return err
		}
		if reservedForNode(mount.Path) {
			return fmt.Errorf("mount path %q belongs to a4s", mount.Path)
		}
		if taken[mount.Path] {
			return fmt.Errorf("two mounts share path %q", mount.Path)
		}
		taken[mount.Path] = true
		named := 0
		for _, source := range []string{mount.Volume, mount.Config, mount.Secret, mount.Scratch, mount.HostPath} {
			if source != "" {
				named++
			}
		}
		if len(mount.Files) > 0 {
			named++
		}
		if named != 1 {
			return fmt.Errorf("the mount at %q must name exactly one volume, config, secret, scratch, or host_path, or files", mount.Path)
		}
		if mount.Key != "" && mount.Secret == "" {
			return fmt.Errorf("the mount at %q has a key, which is for a secret", mount.Path)
		}
		if mount.Executable && mount.Secret == "" {
			return fmt.Errorf("the mount at %q is executable, which is for a secret; a config says that for itself", mount.Path)
		}
		if err := validateSubPath(mount, has); err != nil {
			return fmt.Errorf("the mount at %q: %w", mount.Path, err)
		}
		switch {
		case len(mount.Files) > 0:
			if err := validateMountedFiles(c, mount, has); err != nil {
				return fmt.Errorf("the mount at %q: %w", mount.Path, err)
			}
		case mount.Volume != "":
			ref, declared := has.volumes[mount.Volume]
			if !declared {
				return fmt.Errorf("volume %q is not among the volumes of the workload", mount.Volume)
			}
			if (ref.Shared || ref.ReadOnly) && !mount.ReadOnly {
				return fmt.Errorf("volume %q is read-only for this workload, so its mount at %q has to say read_only", mount.Volume, mount.Path)
			}
			has.used["volume "+mount.Volume] = c.Name
		case mount.Config != "":
			if !has.configs[mount.Config] {
				return fmt.Errorf("config %q is not among the configs of the workload", mount.Config)
			}
			has.used["config "+mount.Config] = c.Name
		case mount.Secret != "":
			if err := has.takeSecret(mount.Secret, mount.Key); err != nil {
				return err
			}
		case mount.Scratch != "":
			scratch, declared := has.scratch[mount.Scratch]
			if !declared {
				return fmt.Errorf("scratch %q is not among the scratch volumes of the workload", mount.Scratch)
			}
			if scratch.OnDisk {
				has.used["scratch "+mount.Scratch] = c.Name
				break
			}
			// It is made anew with the container that has it, so two would not see the
			// same files, and what a step wrote would be gone before anybody read it.
			if other := has.used["scratch "+mount.Scratch]; other != "" {
				return fmt.Errorf("scratch %q belongs to %q already; use one with on_disk for what containers share", mount.Scratch, other)
			}
			has.used["scratch "+mount.Scratch] = c.Name
		case mount.HostPath != "":
			host, declared := has.hostPaths[mount.HostPath]
			if !declared {
				return fmt.Errorf("host path %q is not among those of the workload", mount.HostPath)
			}
			if !host.Write && !mount.ReadOnly {
				return fmt.Errorf("host path %q is only read, so its mount at %q has to say read_only", mount.HostPath, mount.Path)
			}
			has.used["host path "+mount.HostPath] = c.Name
		}
	}
	return nil
}

// validateMountedFiles checks a directory that is put together from configs and secrets.
func validateMountedFiles(c WorkloadContainer, mount ContainerMount, has sources) error {
	if len(mount.Files) > maxMountedFiles {
		return fmt.Errorf("it has more than %d files", maxMountedFiles)
	}
	taken := make(map[string]bool)
	for _, file := range mount.Files {
		clean := path.Clean(file.Name)
		if clean != file.Name || clean == "." || strings.HasPrefix(clean, "/") || strings.HasPrefix(clean, "..") || len(clean) > 512 || strings.ContainsRune(clean, 0) {
			return fmt.Errorf("file name %q must be clean, relative, and not begin with two dots", file.Name)
		}
		for other := range taken {
			if other == clean || strings.HasPrefix(clean, other+"/") || strings.HasPrefix(other, clean+"/") {
				return fmt.Errorf("files %q and %q cannot both be there", other, clean)
			}
		}
		taken[clean] = true
		switch {
		case (file.Config == "") == (file.Secret == ""):
			return fmt.Errorf("file %q must be either a config or a secret", file.Name)
		case file.Secret != "":
			if err := has.takeSecret(file.Secret, file.Key); err != nil {
				return err
			}
		case !has.configs[file.Config]:
			return fmt.Errorf("config %q is not among the configs of the workload", file.Config)
		case file.Key != "" || file.Executable:
			return fmt.Errorf("file %q has a key or is executable, which is for a secret; a config says that for itself", file.Name)
		default:
			has.used["config "+file.Config] = c.Name
		}
	}
	return nil
}

// validateSubPath keeps a mount inside of what it names. The node looks again when it
// mounts, because what is in there can have changed.
func validateSubPath(mount ContainerMount, has sources) error {
	if mount.SubPath == "" {
		return nil
	}
	if mount.Volume == "" && !has.scratch[mount.Scratch].OnDisk {
		return fmt.Errorf("sub_path is for a volume, or for scratch on the disk")
	}
	clean := path.Clean(mount.SubPath)
	if clean != mount.SubPath || clean == "." || clean == ".." || strings.HasPrefix(clean, "/") || strings.HasPrefix(clean, "../") ||
		len(clean) > 1024 || strings.ContainsRune(clean, 0) {
		return fmt.Errorf("sub_path %q must be clean, relative, and inside", mount.SubPath)
	}
	return nil
}

// validateServices checks the further names of a workload.
func validateServices(w WorkloadSpec) error {
	if len(w.Services) == 0 {
		return nil
	}
	if len(w.Services) > maxServices {
		return fmt.Errorf("a workload has at most %d services", maxServices)
	}
	own := make(map[int]bool)
	for _, container := range w.Containers {
		for _, port := range container.Ports {
			own[port.Port] = true
		}
	}
	names, leads := make(map[string]bool), make(map[int]int)
	for _, service := range w.Services {
		if service.Replicas != "" && (!w.ownVolumes() || w.Placement != nil && w.Placement.EveryNode) {
			return fmt.Errorf("service %q has replicas, which is for a workload with several replicas and a volume for each", service.Name)
		}
		if name := service.Replicas; name != "" && !namePattern.MatchString(AllocationID(name, maxReplicaNumber)) {
			return fmt.Errorf("service %q calls its replicas %q, which with a number behind it is no name", service.Name, name)
		}
		if len(service.Name) > 253 || !domainPattern.MatchString(service.Name) || !strings.HasSuffix(service.Name, "."+ClusterDomain) {
			return fmt.Errorf("service name %q must be a name below %s", service.Name, ClusterDomain)
		}
		if names[service.Name] {
			return fmt.Errorf("two services are called %q", service.Name)
		}
		names[service.Name] = true
		if slices.ContainsFunc(w.Services, func(other ServiceAlias) bool { return other.names(w.Name, service.Name) }) {
			return fmt.Errorf("service %q has the name of a single replica", service.Name)
		}
		if len(service.Ports) > maxServicePorts {
			return fmt.Errorf("service %q has more than %d ports", service.Name, maxServicePorts)
		}
		for _, port := range service.Ports {
			if port.Port < 1 || port.Port > 65535 || port.To < 1 || port.To > 65535 {
				return fmt.Errorf("service %q has a port outside of 1 to 65535", service.Name)
			}
			if port.Port == port.To {
				continue
			}
			// All names of a copy have one address, so a port can mean only one thing.
			if own[port.Port] {
				return fmt.Errorf("service %q leads port %d to %d, and a container listens on %d itself", service.Name, port.Port, port.To, port.Port)
			}
			if to, taken := leads[port.Port]; taken && to != port.To {
				return fmt.Errorf("port %d leads to %d and to %d", port.Port, to, port.To)
			}
			leads[port.Port] = port.To
		}
	}
	return nil
}

// Redirects lists the ports that lead to another one, each once and in order.
func (g *ContainerGroup) Redirects() []ServicePort {
	if g == nil {
		return nil
	}
	var leads []ServicePort
	for _, service := range g.Services {
		for _, port := range service.Ports {
			if port.Port != port.To && !slices.Contains(leads, port) {
				leads = append(leads, port)
			}
		}
	}
	slices.SortFunc(leads, func(a, b ServicePort) int { return a.Port - b.Port })
	return leads
}

func validateInitStep(step InitStep) error {
	if step.Run != "" && step.Run != RunPerAllocation && step.Run != RunPerChange {
		return fmt.Errorf("run must be %q or %q, not %q", RunPerAllocation, RunPerChange, step.Run)
	}
	if step.Rerun != "" && step.Rerun != RerunAsk && step.Rerun != RerunAllowed {
		return fmt.Errorf("rerun must be %q or %q, not %q", RerunAsk, RerunAllowed, step.Rerun)
	}
	if step.MaxAttempts < 0 || step.MaxAttempts > maxInitAttempts {
		return fmt.Errorf("max_attempts must be between 1 and %d", maxInitAttempts)
	}
	if step.MaxAttempts > 1 && !step.mayRunAgain() {
		return fmt.Errorf("max_attempts is for a step with rerun %q", RerunAllowed)
	}
	if step.TimeoutSeconds < 0 || step.TimeoutSeconds > maxInitTimeout {
		return fmt.Errorf("timeout_seconds must be between 1 and %d", maxInitTimeout)
	}
	if len(step.Ports) > 0 || step.Ready != nil {
		return fmt.Errorf("a step has no ports and no probe: it is over before anybody could ask")
	}
	return nil
}

func validateProbe(probe ProbeSpec, c WorkloadContainer) error {
	switch probe.Kind {
	case ProbeHTTP, ProbeHTTPS, ProbeTCP:
		if _, found := c.PortOf(probe.Port); !found {
			return fmt.Errorf("the container has no port %q", probe.Port)
		}
	case ProbeProcess:
		if probe.Port != "" {
			return fmt.Errorf("a process probe has no port")
		}
	case ProbeExec:
		if probe.Port != "" {
			return fmt.Errorf("an exec probe has no port")
		}
		if len(probe.Command) == 0 || probe.Command[0] == "" || len(probe.Command) > maxArguments {
			return fmt.Errorf("an exec probe has a command of 1 to %d entries", maxArguments)
		}
		for i, entry := range probe.Command {
			if err := plainText(entry); err != nil || len(entry) > maxArgumentBytes {
				return fmt.Errorf("command entry %d must be plain text of at most %d bytes", i, maxArgumentBytes)
			}
		}
	default:
		return fmt.Errorf("kind must be http, https, tcp, process, or exec, not %q", probe.Kind)
	}
	overHTTP := probe.Kind == ProbeHTTP || probe.Kind == ProbeHTTPS
	if len(probe.Command) > 0 && probe.Kind != ProbeExec {
		return fmt.Errorf("a command is for a probe of the kind exec")
	}
	if len(probe.Headers) > 0 && !overHTTP || len(probe.Headers) > maxProbeHeaders {
		return fmt.Errorf("headers are for http, and there are at most %d", maxProbeHeaders)
	}
	for _, header := range probe.Headers {
		if !headerPattern.MatchString(header.Name) || len(header.Value) > 1024 || strings.ContainsAny(header.Value, "\r\n\x00") {
			return fmt.Errorf("header %q is not one that http knows", header.Name)
		}
		if namesCredential(header.Name) {
			return fmt.Errorf("header %q looks like a credential, and goals are kept in plain text", header.Name)
		}
	}
	if probe.Path != "" && (!overHTTP || !strings.HasPrefix(probe.Path, "/")) {
		return fmt.Errorf("path %q must be absolute and is for http", probe.Path)
	}
	if probe.TimeoutSeconds < 0 || probe.TimeoutSeconds > maxProbeTimeout {
		return fmt.Errorf("timeout_seconds must be between 1 and %d", maxProbeTimeout)
	}
	if probe.Failures < 0 || probe.Failures > maxProbeFailures || probe.Successes < 0 || probe.Successes > maxProbeSuccesses {
		return fmt.Errorf("failures must be between 1 and %d, and successes between 1 and %d", maxProbeFailures, maxProbeSuccesses)
	}
	return nil
}

// checkUsed refuses what is declared and never used. Usually a name is misspelled, and the
// workload would come up without what it was meant to have.
func checkUsed(w WorkloadSpec, has sources) error {
	unused := func(kind, name string) error {
		if has.used[kind+" "+name] == "" {
			return fmt.Errorf("%s %q is used by no container", kind, name)
		}
		return nil
	}
	for _, name := range sortedNames(has.volumes) {
		if err := unused("volume", name); err != nil {
			return err
		}
	}
	for _, name := range sortedNames(has.configs) {
		if err := unused("config", name); err != nil {
			return err
		}
	}
	for _, name := range sortedNames(has.secrets) {
		if err := unused("secret", name); err != nil {
			return err
		}
	}
	for _, name := range sortedNames(has.scratch) {
		if err := unused("scratch", name); err != nil {
			return err
		}
	}
	for _, name := range sortedNames(has.hostPaths) {
		if err := unused("host path", name); err != nil {
			return err
		}
	}
	return nil
}
