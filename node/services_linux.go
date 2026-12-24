//go:build linux

package node

import (
	"encoding/binary"
	"errors"
	"fmt"
	"net/netip"

	"golang.org/x/sys/unix"
)

// takeLocally makes the host treat every address of a network as its own, as it
// does with 127.0.0.0/8. It is one entry in the kernel's own routing table and no
// address on any interface. Doing it again changes nothing.
func takeLocally(subnet netip.Prefix) error {
	socket, err := unix.Socket(unix.AF_NETLINK, unix.SOCK_RAW|unix.SOCK_CLOEXEC, unix.NETLINK_ROUTE)
	if err != nil {
		return fmt.Errorf("take %s locally: %w", subnet, err)
	}
	defer unix.Close(socket)

	order := binary.NativeEndian
	message := make([]byte, unix.NLMSG_HDRLEN, 64)
	message = append(message, unix.AF_INET, byte(subnet.Bits()), 0, 0,
		unix.RT_TABLE_LOCAL, unix.RTPROT_STATIC, unix.RT_SCOPE_HOST, unix.RTN_LOCAL, 0, 0, 0, 0)
	attribute := func(kind uint16, value []byte) {
		message = order.AppendUint16(message, uint16(unix.SizeofRtAttr+len(value)))
		message = order.AppendUint16(message, kind)
		message = append(message, value...)
	}
	network := subnet.Masked().Addr().As4()
	attribute(unix.RTA_DST, network[:])
	attribute(unix.RTA_OIF, order.AppendUint32(nil, loopbackIndex))
	order.PutUint32(message[0:], uint32(len(message)))
	order.PutUint16(message[4:], unix.RTM_NEWROUTE)
	order.PutUint16(message[6:], unix.NLM_F_REQUEST|unix.NLM_F_ACK|unix.NLM_F_CREATE|unix.NLM_F_EXCL)

	if err := unix.Sendto(socket, message, 0, &unix.SockaddrNetlink{Family: unix.AF_NETLINK}); err != nil {
		return fmt.Errorf("take %s locally: %w", subnet, err)
	}
	reply := make([]byte, 4096)
	n, _, err := unix.Recvfrom(socket, reply, 0)
	if err != nil {
		return fmt.Errorf("take %s locally: %w", subnet, err)
	}
	if n < unix.NLMSG_HDRLEN+4 || order.Uint16(reply[4:]) != unix.NLMSG_ERROR {
		return fmt.Errorf("take %s locally: the kernel gave no answer that makes sense", subnet)
	}
	if code := int32(order.Uint32(reply[unix.NLMSG_HDRLEN:])); code != 0 {
		if refused := unix.Errno(-code); !errors.Is(refused, unix.EEXIST) {
			return fmt.Errorf("take %s locally: %w", subnet, refused)
		}
	}
	return nil
}

// loopbackIndex is the interface index of lo, in every network namespace.
const loopbackIndex = 1
