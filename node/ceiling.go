package node

import (
	"fmt"
	"path/filepath"
	"slices"

	"github.com/arcbjorn/a4s/control"
)

// Ceiling is what this node lets any container have, at most.
//
// The server decides which workload may run as root or mount a directory of the host. This
// is the same question answered by whoever runs the machine: a server that is mistaken, or
// not what it was, still gets nothing here that the machine does not give. Nothing is the
// default, and an action has no way to ask for more.
//
// It is for workloads with containers, which say what they want. One in the short form runs
// as its image says, without capabilities and without anything of the host, as ever.
type Ceiling struct {
	Root         bool                    `json:"root,omitempty"`
	Capabilities []string                `json:"capabilities,omitempty"`
	HostPaths    []control.HostPathGrant `json:"host_paths,omitempty"`

	// protected are the paths of this node's own keys, secrets, and records.
	protected []string
}

// Protecting returns the ceiling with paths that no container gets, whatever is allowed. The
// node knows where its keys are, and whoever writes the file may not think of them.
func (c Ceiling) Protecting(paths ...string) Ceiling {
	c.protected = slices.Clone(c.protected)
	for _, path := range paths {
		if path == "" {
			continue
		}
		c.protected = append(c.protected, filepath.Clean(path))
		// The same place under its real name, such as /run for /var/run.
		if real, err := filepath.EvalSymlinks(path); err == nil {
			c.protected = append(c.protected, real)
		}
	}
	return c
}

// Validate checks the ceiling itself.
func (c Ceiling) Validate() error {
	if err := control.ValidateCapabilities(c.Capabilities); err != nil {
		return err
	}
	for _, allowed := range c.HostPaths {
		if err := control.ValidateHostPath(allowed.Path); err != nil {
			return err
		}
	}
	return nil
}

// admit refuses one container that asks for more than the ceiling.
func (c Ceiling) admit(container control.WorkloadContainer) error {
	user := container.User
	if user == nil || user.UID == nil || user.GID == nil {
		return fmt.Errorf("container %q does not say who it runs as", container.Name)
	}
	if *user.UID == 0 && !c.Root {
		return fmt.Errorf("container %q runs as root, which this node does not allow", container.Name)
	}
	for _, capability := range container.AddCapabilities {
		if !slices.Contains(c.Capabilities, capability) {
			return fmt.Errorf("container %q adds capability %s, which this node does not allow", container.Name, capability)
		}
	}
	return nil
}

// admitPath returns the directory that a host path leads to.
//
// A symbolic link anywhere on the way would let whoever can write there choose what is
// mounted, so a path has to be what it says. It is looked at when the container is built,
// which is right before it is mounted.
func (c Ceiling) admitPath(host control.HostPath) (string, error) {
	if err := control.ValidateHostPath(host.Path); err != nil {
		return "", err
	}
	if !control.AllowsHostPath(c.HostPaths, host.Path, host.Write) {
		return "", fmt.Errorf("host path %q is not one that this node gives to containers in this way", host.Path)
	}
	for _, own := range c.protected {
		if control.PathsOverlap(host.Path, own) {
			return "", fmt.Errorf("host path %q leads to %q, which is this node's own", host.Path, own)
		}
	}
	real, err := filepath.EvalSymlinks(host.Path)
	if err != nil {
		return "", fmt.Errorf("host path %q: %w", host.Path, err)
	}
	if real != host.Path {
		return "", fmt.Errorf("host path %q is a link to %q, or leads through one", host.Path, real)
	}
	return real, nil
}
