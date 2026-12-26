//go:build linux

package node

import (
	"net/netip"
	"testing"
	"time"
)

// The bridge gets its address with the first container, and that one asks at once.
func TestResolverListensBeforeTheBridgeIsThere(t *testing.T) {
	early := NewResolver("alpha")
	early.Clients = netip.MustParsePrefix("198.51.100.0/24")
	ended := make(chan error, 1)
	go func() { ended <- early.ListenAndServe("198.51.100.1:0") }()
	select {
	case err := <-ended:
		t.Fatalf("it does not wait for the address: %v", err)
	case <-time.After(200 * time.Millisecond):
	}
	_ = early.Close()
	if err := <-ended; err != nil {
		t.Errorf("closed: %v", err)
	}
	// A wrong address is not mistaken for one that is still to come.
	go func() { ended <- early.ListenAndServe("203.0.113.1:0") }()
	select {
	case err := <-ended:
		if err == nil {
			t.Error("an address of nobody is accepted")
		}
	case <-time.After(5 * time.Second):
		_ = early.Close()
		t.Error("it waits for an address of nobody")
	}
}
