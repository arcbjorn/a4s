package control

import (
	"fmt"
	"path"
	"slices"
	"strings"
)

// WorkloadPolicy says which workloads may have what others are refused.
//
// It is a file of the server and no part of a goal. Whoever writes a goal asks, and
// whoever runs the server allows it, and those need not be the same people: a repository
// that can submit goals must not be able to hand out the host. It is not an approval
// either. An approval lapses after a day at most, and then nothing could restart.
//
// There is nothing in it by default. Each node has a ceiling of its own on top of this.
type WorkloadPolicy struct {
	Grants []WorkloadGrant `json:"grants"`
}

// WorkloadGrant is what one workload of one goal may have.
type WorkloadGrant struct {
	// Goal and Workload are names. One can end in "*" and then stands for all that begin
	// like it, which is for goals that come from Kubernetes with their namespace in front. A
	// grant that names a workload in full comes before one that does not.
	Goal     string `json:"goal"`
	Workload string `json:"workload"`
	// Root lets its containers run as user 0.
	Root bool `json:"root,omitempty"`
	// Capabilities are the ones that its containers may add.
	Capabilities []string `json:"capabilities,omitempty"`
	// HostPaths are the directories of the node that it may mount, or any below them.
	HostPaths []HostPathGrant `json:"host_paths,omitempty"`
	// ReplaceStateful lets an update replace a copy that holds durable data without an
	// approval for each one. The data stays: a copy lets go of its volumes before it is
	// deleted. Ending the workload is another matter, see EndStateful.
	ReplaceStateful bool `json:"replace_stateful,omitempty"`
	// EndStateful lets the workload end without an approval although it holds durable data,
	// when its goal is removed. The volumes stay on their node, and nothing here deletes them.
	EndStateful bool `json:"end_stateful,omitempty"`
}

// HostPathGrant is one directory of the node.
type HostPathGrant struct {
	Path  string `json:"path"`
	Write bool   `json:"write,omitempty"`
}

// Validate checks the file by itself, so that a mistake in it is found when the server
// starts and not when a goal is refused for it.
func (p *WorkloadPolicy) Validate() error {
	if p == nil {
		return nil
	}
	seen := make(map[string]bool)
	for _, grant := range p.Grants {
		if !grantName(grant.Goal) || !grantName(grant.Workload) {
			return fmt.Errorf("a grant must name a goal and a workload, not %q and %q", grant.Goal, grant.Workload)
		}
		key := grant.Goal + "/" + grant.Workload
		if seen[key] {
			return fmt.Errorf("workload %q of goal %q has two grants", grant.Workload, grant.Goal)
		}
		seen[key] = true
		if err := ValidateCapabilities(grant.Capabilities); err != nil {
			return fmt.Errorf("grant for workload %q: %w", grant.Workload, err)
		}
		for _, allowed := range grant.HostPaths {
			if err := ValidateHostPath(allowed.Path); err != nil {
				return fmt.Errorf("grant for workload %q: %w", grant.Workload, err)
			}
		}
	}
	return nil
}

// grantFor returns what a goal's workload may have, which is nothing if nobody said so.
func (p *WorkloadPolicy) grantFor(goal Goal) WorkloadGrant {
	if p != nil {
		for _, grant := range p.Grants {
			if grant.Goal == goal.ID && grant.Workload == goal.Workload.Name {
				return grant
			}
		}
		for _, grant := range p.Grants {
			if grantCovers(grant.Goal, goal.ID) && grantCovers(grant.Workload, goal.Workload.Name) {
				return grant
			}
		}
	}
	return WorkloadGrant{}
}

// grantName reports whether a grant can be for that: a name, or the beginning of names.
func grantName(name string) bool {
	begin, all := strings.CutSuffix(name, "*")
	return name == "*" || namePattern.MatchString(name) || all && namePattern.MatchString(strings.TrimSuffix(begin, "-"))
}

func grantCovers(granted, name string) bool {
	begin, all := strings.CutSuffix(granted, "*")
	return granted == name || all && strings.HasPrefix(name, begin)
}

// Check refuses a goal whose containers ask for more than they were granted. It is asked
// when a goal is submitted, and again for every plan that makes a copy: the file may have
// changed since.
func (p *WorkloadPolicy) Check(goal Goal) error {
	if !goal.Workload.Grouped() {
		return nil
	}
	grant := p.grantFor(goal)
	refuse := func(what, field string) error {
		return fmt.Errorf("%s, which workload %q of goal %q is not granted; the server's workload policy decides that under %q",
			what, goal.Workload.Name, goal.ID, field)
	}
	for _, container := range goal.Workload.all() {
		if container.User != nil && container.User.UID != nil && *container.User.UID == 0 && !grant.Root {
			return refuse(fmt.Sprintf("container %q runs as root", container.Name), "root")
		}
		for _, capability := range container.AddCapabilities {
			if !slices.Contains(grant.Capabilities, capability) {
				return refuse(fmt.Sprintf("container %q adds capability %s", container.Name, capability), "capabilities")
			}
		}
	}
	for _, wanted := range goal.Workload.HostPaths {
		if !AllowsHostPath(grant.HostPaths, wanted.Path, wanted.Write) {
			what := "reads"
			if wanted.Write {
				what = "writes to"
			}
			return refuse(fmt.Sprintf("it %s %q on the node", what, wanted.Path), "host_paths")
		}
	}
	return nil
}

// AllowsHostPath reports whether a path is one of those allowed, or below one.
func AllowsHostPath(allowed []HostPathGrant, wanted string, write bool) bool {
	return slices.ContainsFunc(allowed, func(grant HostPathGrant) bool {
		return (!write || grant.Write) &&
			(wanted == grant.Path || strings.HasPrefix(wanted, strings.TrimSuffix(grant.Path, "/")+"/"))
	})
}

// addableCapabilities are the ones a container can be given at all. What is not here takes
// the host over, or is a way to.
var addableCapabilities = []string{
	"CHOWN", "DAC_OVERRIDE", "DAC_READ_SEARCH", "FOWNER", "KILL", "NET_BIND_SERVICE", "NET_RAW", "SETGID", "SETUID",
}

// ValidateCapabilities checks names against the closed list.
func ValidateCapabilities(names []string) error {
	for i, name := range names {
		if !slices.Contains(addableCapabilities, name) {
			return fmt.Errorf("capability %q cannot be added; those that can are %s", name, joined(addableCapabilities))
		}
		if slices.Contains(names[:i], name) {
			return fmt.Errorf("capability %q is named twice", name)
		}
	}
	return nil
}

// ValidateHostPath checks that a path means the same to everybody who reads it.
func ValidateHostPath(name string) error {
	if !strings.HasPrefix(name, "/") || path.Clean(name) != name || name == "/" || strings.ContainsRune(name, 0) {
		return fmt.Errorf("host path %q must be absolute and clean, and not the root directory", name)
	}
	for _, reserved := range []string{
		"/proc", "/sys", "/dev", "/run/a4s", "/run/a4s-containerd", "/run/containerd", "/var/lib/a4s",
	} {
		if PathsOverlap(name, reserved) {
			return fmt.Errorf("host path %q belongs to the kernel or to a4s, or has %s in it", name, reserved)
		}
	}
	return nil
}

// PathsOverlap reports whether one of two clean paths is the other one or lies below it.
// Whoever has a directory has everything in it, so what must not be given away must not be
// anywhere below what is.
func PathsOverlap(a, b string) bool {
	below := func(path, directory string) bool {
		return path == directory || strings.HasPrefix(path, strings.TrimSuffix(directory, "/")+"/")
	}
	return below(a, b) || below(b, a)
}
