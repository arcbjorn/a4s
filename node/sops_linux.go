package node

import (
	"os"
	"syscall"
)

// withoutNetwork starts a program in a network namespace of its own, which has nothing
// in it. Only root can do that, and the node runs as root.
func withoutNetwork() *syscall.SysProcAttr {
	if os.Geteuid() != 0 {
		return nil
	}
	return &syscall.SysProcAttr{Cloneflags: syscall.CLONE_NEWNET}
}
