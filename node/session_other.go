//go:build !linux

package node

import (
	"net"
	"time"
)

// setUnackedLimit is only available on Linux, where a4s runs in production.
// Elsewhere a stalled request is bounded by its answer limit alone.
func setUnackedLimit(*net.TCPConn, time.Duration) error { return nil }
