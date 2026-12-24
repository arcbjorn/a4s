//go:build !linux

package node

import (
	"errors"
	"net/netip"
)

func takeLocally(netip.Prefix) error {
	return errors.New("services on other nodes need Linux")
}
