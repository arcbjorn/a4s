//go:build linux

package node

import (
	"net"
	"syscall"
	"testing"
)

// Without this option a request to a host that vanished is retransmitted for
// about fifteen minutes before the read fails.
func TestSessionBoundsUnacknowledgedData(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	conn, err := net.Dial("tcp", listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := configureSession(conn); err != nil {
		t.Fatal(err)
	}
	raw, err := conn.(*net.TCPConn).SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	var limit int
	var optionErr error
	if err := raw.Control(func(fd uintptr) {
		limit, optionErr = syscall.GetsockoptInt(int(fd), syscall.IPPROTO_TCP, tcpUserTimeout)
	}); err != nil {
		t.Fatal(err)
	}
	if optionErr != nil || limit != int(deadPeerLimit.Milliseconds()) {
		t.Fatalf("TCP_USER_TIMEOUT is %d ms (%v), want %s", limit, optionErr, deadPeerLimit)
	}
}
