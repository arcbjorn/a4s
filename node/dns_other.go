//go:build !linux

package node

import "syscall"

func listenEarly(string, string, syscall.RawConn) error { return nil }
