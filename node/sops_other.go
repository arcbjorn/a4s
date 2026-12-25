//go:build !linux

package node

import "syscall"

func withoutNetwork() *syscall.SysProcAttr { return nil }
