//go:build linux

package node

import (
	"syscall"

	"golang.org/x/sys/unix"
)

// listenEarly lets a socket have an address that the host does not have yet. The address
// of the bridge comes with the first container, which would find nobody to ask otherwise.
func listenEarly(_, _ string, conn syscall.RawConn) error {
	var failed error
	if err := conn.Control(func(fd uintptr) {
		failed = unix.SetsockoptInt(int(fd), unix.SOL_IP, unix.IP_FREEBIND, 1)
	}); err != nil {
		return err
	}
	return failed
}
