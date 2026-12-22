//go:build linux

package node

import (
	"fmt"
	"net"
	"syscall"
	"time"
)

// tcpUserTimeout is TCP_USER_TIMEOUT, which the syscall package does not name.
const tcpUserTimeout = 0x12

// setUnackedLimit bounds how long sent data may stay unacknowledged.
//
// Linux sends no keepalives while data is outstanding. It retransmits instead,
// for about fifteen minutes by default, so without this the most likely way to
// lose a node, just after asking it for something, is also the slowest to
// notice.
func setUnackedLimit(conn *net.TCPConn, limit time.Duration) error {
	raw, err := conn.SyscallConn()
	if err != nil {
		return fmt.Errorf("bound unacknowledged data: %w", err)
	}
	var optionErr error
	if err := raw.Control(func(fd uintptr) {
		optionErr = syscall.SetsockoptInt(int(fd), syscall.IPPROTO_TCP,
			tcpUserTimeout, int(limit.Milliseconds()))
	}); err != nil {
		return fmt.Errorf("bound unacknowledged data: %w", err)
	}
	if optionErr != nil {
		return fmt.Errorf("bound unacknowledged data: %w", optionErr)
	}
	return nil
}
