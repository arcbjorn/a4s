package node

import (
	"bufio"
	"fmt"
	"io/fs"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/arcbjorn/a4s/internal/fsutil"
)

// maxNameservers is how many resolvers libc reads from resolv.conf.
const maxNameservers = 3

// writeFiles writes what one container reads from the node: the goal's
// configuration files, and the resolver and hosts files every container needs.
//
// containerd adds neither of the last two, and an image normally ships without
// them. A process in such a container cannot look up any name, "localhost"
// included.
func (r *ContainerRuntime) writeFiles(entry DesiredAllocation) ([]FileMountSpec, error) {
	if r.FileRoot == "" {
		if entry.Launch != nil && len(entry.Launch.Files) > 0 {
			return nil, fmt.Errorf("it declares files, and this node has nowhere to write them")
		}
		return nil, nil
	}
	directory, err := r.fileDirectory(entry.ID)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(directory, 0o700); err != nil {
		return nil, fmt.Errorf("create file directory: %w", err)
	}
	var mounts []FileMountSpec
	// Every file is rewritten on every launch. The rename gives a new inode, so
	// a container still running keeps the one it was bound to.
	write := func(name, destination, content string) error {
		path := filepath.Join(directory, name)
		if err := fsutil.WriteFileAtomic(path, []byte(content), 0o444); err != nil {
			return fmt.Errorf("write %s: %w", destination, err)
		}
		mounts = append(mounts, FileMountSpec{Source: path, Destination: destination})
		return nil
	}

	hosts := "127.0.0.1\tlocalhost\n::1\tlocalhost\n"
	if entry.Address != "" {
		hosts += entry.Address + "\t" + entry.ID + "\n"
	}
	if err := write("hosts", "/etc/hosts", hosts); err != nil {
		return nil, err
	}
	if len(r.Nameservers) > 0 {
		var resolv strings.Builder
		for _, server := range r.Nameservers[:min(len(r.Nameservers), maxNameservers)] {
			resolv.WriteString("nameserver " + server + "\n")
		}
		if entry.Group != nil && entry.Group.DNS != nil && len(entry.Group.DNS.Search) > 0 {
			// As in Kubernetes, so that a name such as shop.svc is tried below these first.
			resolv.WriteString("search " + strings.Join(entry.Group.DNS.Search, " ") + "\noptions ndots:5\n")
		}
		if err := write("resolv.conf", "/etc/resolv.conf", resolv.String()); err != nil {
			return nil, err
		}
	}
	if entry.Launch != nil {
		for i, file := range entry.Launch.Files {
			// Named by position: the declared path is the workload's business and
			// never becomes part of a path on the host.
			if err := write(fmt.Sprintf("file-%d", i), file.Path, file.Content); err != nil {
				return nil, err
			}
		}
	}
	return mounts, nil
}

// writeConfigs writes the configs of an allocation with several containers and returns
// where each one is. They lie next to its other files and go with them.
func (r *ContainerRuntime) writeConfigs(entry DesiredAllocation) (map[string]string, error) {
	written := make(map[string]string)
	if entry.Group == nil || len(entry.Group.Configs) == 0 {
		return written, nil
	}
	if r.FileRoot == "" {
		return nil, fmt.Errorf("it has configs, and this node has nowhere to write them")
	}
	directory, err := r.fileDirectory(entry.ID)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(directory, 0o700); err != nil {
		return nil, fmt.Errorf("create file directory: %w", err)
	}
	for i, config := range entry.Group.Configs {
		// By position, for the reason the files above are.
		path := filepath.Join(directory, fmt.Sprintf("config-%d", i))
		mode := fs.FileMode(0o444)
		if config.Executable {
			mode = 0o555
		}
		if err := fsutil.WriteFileAtomic(path, []byte(config.Content), mode); err != nil {
			return nil, fmt.Errorf("write config %q: %w", config.Name, err)
		}
		written[config.Name] = path
	}
	return written, nil
}

func (r *ContainerRuntime) removeFiles(allocation string) error {
	if r.FileRoot == "" {
		return nil
	}
	directory, err := r.fileDirectory(allocation)
	if err != nil {
		return err
	}
	if err := os.RemoveAll(directory); err != nil {
		return fmt.Errorf("remove files of %q: %w", allocation, err)
	}
	return nil
}

// fileDirectory is where one allocation's files live. The kernel derives
// allocation names and the node still refuses one that is not a single path
// element, because this path is also removed recursively.
func (r *ContainerRuntime) fileDirectory(allocation string) (string, error) {
	if allocation == "" || allocation == "." || allocation == ".." || filepath.Base(allocation) != allocation {
		return "", fmt.Errorf("allocation id %q is not a single path element", allocation)
	}
	return filepath.Join(r.FileRoot, allocation), nil
}

// HostNameservers returns the host's own resolvers that an allocation can
// reach, which leaves out two kinds. A loopback address is the host's, and in
// an allocation it means the allocation itself: systemd-resolved listens on
// one, so its list of real upstreams is read instead. And allocations have no
// IPv6 address.
func HostNameservers() []string {
	return reachableNameservers("/etc/resolv.conf", "/run/systemd/resolve/resolv.conf")
}

func reachableNameservers(paths ...string) []string {
	for _, path := range paths {
		file, err := os.Open(path)
		if err != nil {
			continue
		}
		var servers []string
		scanner := bufio.NewScanner(file)
		for scanner.Scan() {
			fields := strings.Fields(scanner.Text())
			if len(fields) < 2 || fields[0] != "nameserver" {
				continue
			}
			address, err := netip.ParseAddr(fields[1])
			if err != nil || !address.Is4() || address.IsLoopback() || slices.Contains(servers, address.String()) {
				continue
			}
			servers = append(servers, address.String())
		}
		_ = file.Close()
		if len(servers) > 0 {
			return servers[:min(len(servers), maxNameservers)]
		}
	}
	return nil
}
