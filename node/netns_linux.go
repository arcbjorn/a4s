//go:build linux

package node

import (
	"errors"
	"fmt"
	"os"
	"runtime"

	"golang.org/x/sys/unix"
)

// linuxNamespaces keeps each network namespace alive by binding it to a file.
//
// The bind is a mount, so it has to be made where containerd can see it. A
// service whose unit gives it a private mount namespace makes it where only the
// service can, and every container then fails to start. The shipped unit says
// which settings do that.
type linuxNamespaces struct{}

func (linuxNamespaces) Alive(path string) bool {
	var stat unix.Statfs_t
	if err := unix.Statfs(path, &stat); err != nil {
		return false
	}
	return stat.Type == unix.NSFS_MAGIC
}

func (n linuxNamespaces) Create(path string) error {
	if n.Alive(path) {
		return nil
	}
	file, err := os.OpenFile(path, os.O_RDONLY|os.O_CREATE, 0o444)
	if err != nil {
		return fmt.Errorf("create namespace file: %w", err)
	}
	if err := file.Close(); err != nil {
		return fmt.Errorf("create namespace file: %w", err)
	}

	done := make(chan error, 1)
	go func() {
		// This thread leaves the host's network for good, so it is never
		// unlocked: when the goroutine ends, the Go runtime discards the thread
		// instead of giving it other work inside the wrong network.
		runtime.LockOSThread()
		done <- func() error {
			if err := unix.Unshare(unix.CLONE_NEWNET); err != nil {
				return fmt.Errorf("create network namespace: %w", err)
			}
			if err := prepareNamespace(); err != nil {
				return err
			}
			if err := unix.Mount("/proc/thread-self/ns/net", path, "none", unix.MS_BIND, ""); err != nil {
				return fmt.Errorf("keep network namespace: %w", err)
			}
			return nil
		}()
	}()
	if err := <-done; err != nil {
		return errors.Join(err, os.Remove(path))
	}
	return nil
}

func (n linuxNamespaces) Remove(path string) error {
	if n.Alive(path) {
		if err := unix.Unmount(path, unix.MNT_DETACH); err != nil {
			return fmt.Errorf("release network namespace: %w", err)
		}
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove namespace file: %w", err)
	}
	return nil
}

// inNetworkNamespace runs a function, and any program it starts, inside the
// network namespace bound at path.
func inNetworkNamespace(path string, run func() error) error {
	done := make(chan error, 1)
	go func() {
		// Never unlocked, for the same reason as in Create.
		runtime.LockOSThread()
		done <- func() error {
			namespace, err := unix.Open(path, unix.O_RDONLY|unix.O_CLOEXEC, 0)
			if err != nil {
				return fmt.Errorf("open network namespace: %w", err)
			}
			defer unix.Close(namespace)
			if err := unix.Setns(namespace, unix.CLONE_NEWNET); err != nil {
				return fmt.Errorf("enter network namespace: %w", err)
			}
			return run()
		}()
	}()
	return <-done
}

// prepareNamespace finishes the calling thread's new namespace. It belongs to
// one allocation, so neither setting reaches the host or another workload.
func prepareNamespace() error {
	// Loopback exists and is down. A workload that talks to itself on 127.0.0.1
	// would fail in a way that looks like its own fault.
	socket, err := unix.Socket(unix.AF_INET, unix.SOCK_DGRAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("bring up loopback: %w", err)
	}
	defer unix.Close(socket)
	loopback, err := unix.NewIfreq("lo")
	if err != nil {
		return fmt.Errorf("bring up loopback: %w", err)
	}
	if err := unix.IoctlIfreq(socket, unix.SIOCGIFFLAGS, loopback); err != nil {
		return fmt.Errorf("bring up loopback: %w", err)
	}
	loopback.SetUint16(loopback.Uint16() | unix.IFF_UP)
	if err := unix.IoctlIfreq(socket, unix.SIOCSIFFLAGS, loopback); err != nil {
		return fmt.Errorf("bring up loopback: %w", err)
	}
	// Containers hold no capabilities, so without this none of them could
	// listen on port 80. The port is the allocation's own, not the host's.
	if err := os.WriteFile("/proc/sys/net/ipv4/ip_unprivileged_port_start", []byte("0"), 0o644); err != nil {
		return fmt.Errorf("allow low ports: %w", err)
	}
	return nil
}
