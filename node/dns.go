package node

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/arcbjorn/a4s/control"
)

// DNSPort is the conventional port a node's resolver listens on.
const DNSPort = 53

// maxDNSMessage bounds a UDP DNS message.
//
// 512 bytes is the classic limit; anything larger is refused rather than
// buffered, so a caller cannot make the resolver allocate arbitrary memory.
const maxDNSMessage = 512

// dnsTTL is how long a resolver answer may be cached, in seconds.
//
// It is deliberately short. Endpoints come from readiness evidence that itself
// expires, and a client caching an answer past the point where a4s stopped
// observing the instance as ready would send traffic somewhere the control
// plane no longer vouches for.
const dnsTTL = 5

// Resolver answers a4s service names for workloads on this node.
//
// It is the only name server containers are given, so it has the last word about a name.
// With a second one beside it, musl, the libc of Alpine images, asks both at once, and
// "no such name" from the outside wins whenever it comes first. So names outside the
// service zone are passed on to the name servers of the host. Names inside never are: a
// typo in a service name must not become a question to a stranger.
type Resolver struct {
	// Upstreams are asked for names outside the service zone. Without any, those are
	// refused, which sends a client on to the next server in its resolv.conf.
	Upstreams []netip.AddrPort
	// Clients are the addresses that may ask for such names.
	Clients netip.Prefix
	// Outside says about which names they do. Nil means all, see Firewall.Asks.
	Outside func(client netip.Addr, name string) Verdict
	// Learn is told where a name leads before the client is, see Firewall.Learn. Optional.
	Learn func(ctx context.Context, client netip.Addr, name string, addresses []netip.Addr) error
	// Models is the address of the model gateway of this node, and invalid without one.
	Models netip.Addr
	// learnReport is when a failure of Learn was last logged.
	learnReport atomic.Int64
	// Logger is told when no upstream answers. Optional.
	Logger *slog.Logger
	// StatePath, when set, is where the zone is kept across a restart. The
	// node brings its workloads back without the server, and they need to find
	// each other just as they did before. The server sends the current zone as
	// soon as it is back.
	StatePath string
	// Services tells where workloads here reach a service that runs on other
	// nodes. Nil means that they cannot, and such a name has no address.
	Services func(workload string) (netip.AddrPort, bool)

	mu       sync.RWMutex
	zone     control.ServiceZone
	conn     net.PacketConn
	listener net.Listener
	// reported is when an outage of the upstreams was last logged.
	reported time.Time
	// preferred is the upstream that answered last. One that is down then costs a wait
	// once and not with every name.
	preferred atomic.Int32
	intake    intake
}

// NewResolver builds a resolver holding an initially empty zone.
func NewResolver(nodeID string) *Resolver {
	return &Resolver{zone: control.ServiceZone{
		Node: nodeID, Records: map[string][]control.ResolvedEndpoint{},
	}}
}

// Apply replaces the served zone.
//
// Like the gateway, the resolver receives a complete zone and replaces its own;
// it never merges. A name the control plane did not publish cannot survive in
// the resolver through incremental drift.
func (r *Resolver) Apply(zone control.ServiceZone) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.StatePath != "" {
		raw, err := json.Marshal(zone)
		if err != nil {
			return fmt.Errorf("encode service zone: %w", err)
		}
		if err := writeAtomic(r.StatePath, raw); err != nil {
			return fmt.Errorf("keep service zone: %w", err)
		}
	}
	r.zone = zone
	return nil
}

// Restore serves the zone this node last accepted. Having none is normal for a
// new node. A damaged one is reported and not served.
func (r *Resolver) Restore() error {
	raw, err := os.ReadFile(r.StatePath)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read service zone: %w", err)
	}
	var zone control.ServiceZone
	if err := json.Unmarshal(raw, &zone); err != nil {
		return fmt.Errorf("decode service zone %s: %w", r.StatePath, err)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if zone.Node != r.zone.Node {
		return fmt.Errorf("service zone %s was built for node %q", r.StatePath, zone.Node)
	}
	r.zone = zone
	return nil
}

// Zone returns the currently served zone.
func (r *Resolver) Zone() control.ServiceZone {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.zone
}

// Lookup resolves one name to the addresses a caller on this node should dial.
//
// Those are the copies on this node while there are any. They are the nearest,
// and there is nothing between them and the caller. Otherwise it is the one
// address behind which this node passes connections on.
func (r *Resolver) Lookup(name string) []string {
	if strings.TrimSuffix(strings.ToLower(name), ".") == ModelGatewayName && r.Models.IsValid() {
		return []string{r.Models.String()}
	}
	r.mu.RLock()
	plain := strings.TrimSuffix(strings.ToLower(name), ".")
	workload, ok := r.zone.Aliases[plain]
	shared := r.zone.Records[plain]
	r.mu.RUnlock()
	if !ok && len(shared) > 0 && strings.HasSuffix(plain, "."+control.ClusterDomain) {
		// A name that several workloads have together.
		addresses := make([]string, len(shared))
		for i, endpoint := range shared {
			addresses[i] = endpoint.Address
		}
		return addresses
	}
	if !ok {
		if workload, ok = control.ParseServiceName(name); !ok {
			return nil
		}
	}
	r.mu.RLock()
	endpoints := r.zone.Records[control.ServiceName(workload)]
	r.mu.RUnlock()
	var addresses []string
	for _, endpoint := range endpoints {
		if endpoint.Local {
			addresses = append(addresses, endpoint.Address)
		}
	}
	if len(addresses) == 0 && len(endpoints) > 0 && r.Services != nil {
		if service, ok := r.Services(workload); ok {
			addresses = append(addresses, service.Addr().String())
		}
	}
	return addresses
}

// ListenEarly listens on a TCP address that the host may only get later, as the one of the bridge.
func ListenEarly(ctx context.Context, address string) (net.Listener, error) {
	return (&net.ListenConfig{Control: listenEarly}).Listen(ctx, "tcp4", address)
}

// ListenAndServe answers queries on the given address, over UDP and TCP, until closed.
func (r *Resolver) ListenAndServe(address string) error {
	var config net.ListenConfig
	// An address of the containers' network is the bridge's, which is still to come on a
	// host that has just started. Any other one has to be there.
	if own, err := netip.ParseAddrPort(address); err == nil && r.Clients.IsValid() && r.Clients.Contains(own.Addr()) {
		config.Control = listenEarly
	}
	conn, err := config.ListenPacket(context.Background(), "udp", address)
	if err != nil {
		return fmt.Errorf("listen for dns queries: %w", err)
	}
	listener, err := config.Listen(context.Background(), "tcp", conn.LocalAddr().String())
	if err != nil {
		conn.Close()
		return fmt.Errorf("listen for dns queries: %w", err)
	}
	r.mu.Lock()
	r.conn, r.listener = conn, listener
	r.mu.Unlock()
	// Both or none: a client that is told to come back over TCP has to find somebody.
	ended := make(chan error, 2)
	go func() { ended <- r.serve(conn) }()
	go func() { ended <- r.serveStream(listener) }()
	err = <-ended
	conn.Close()
	listener.Close()
	<-ended
	return err
}

func (r *Resolver) serve(conn net.PacketConn) error {
	// One extra byte distinguishes an oversized datagram from an exact fit.
	buffer := make([]byte, maxDNSMessage+1)
	for {
		read, from, err := conn.ReadFrom(buffer)
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return nil
			}
			return fmt.Errorf("read dns query: %w", err)
		}
		response, err := r.answer(buffer[:read])
		if err != nil {
			// A malformed query is dropped rather than answered. There is no
			// useful reply to a message whose header could not be parsed.
			continue
		}
		if client := clientAddress(from); r.beyond(response, client) {
			if !r.intake.enter(client) {
				continue
			}
			query := append([]byte(nil), buffer[:read]...)
			go func() {
				defer r.intake.leave(client)
				_, _ = conn.WriteTo(r.passOn("udp", query, client), from)
			}()
			continue
		}
		if _, err := conn.WriteTo(response, from); err != nil {
			if errors.Is(err, net.ErrClosed) {
				return nil
			}
		}
	}
}

// Close stops the resolver.
func (r *Resolver) Close() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	var failed error
	if r.conn != nil {
		failed = r.conn.Close()
	}
	if r.listener != nil {
		failed = errors.Join(failed, r.listener.Close())
	}
	r.conn, r.listener = nil, nil
	return failed
}

// answer builds a response that fits a datagram.
func (r *Resolver) answer(query []byte) ([]byte, error) { return r.reply(query, maxDNSMessage) }

// refused reports whether an answer of this resolver says that a name is not its own.
func refused(response []byte) bool { return response[3]&0x0f == 5 }

// reply builds a response for one query message, of at most limit bytes.
//
// Only the internal zone is answered. A name outside it is refused. Whether it is passed
// on instead depends on who asks.
func (r *Resolver) reply(query []byte, limit int) ([]byte, error) {
	header, question, name, qtype, err := parseQuery(query)
	if err != nil {
		return nil, err
	}
	// Only standard queries get an answer. A message with the response bit set
	// is someone else's answer: replying to it lets two resolvers, or one
	// resolver and a spoofed source, bounce datagrams between each other
	// forever. A non-zero opcode is a notify, update, or status request this
	// resolver does not implement.
	if header[2]&0x80 != 0 {
		return nil, fmt.Errorf("message is a response, not a query")
	}
	if opcode := (header[2] >> 3) & 0x0f; opcode != 0 {
		return nil, fmt.Errorf("unsupported dns opcode %d", opcode)
	}

	// Header: same id, response bit.
	response := make([]byte, 0, maxDNSMessage)
	response = append(response, header[0], header[1])
	flags := uint16(0x8000) // QR
	if header[2]&0x01 != 0 {
		// Echo the recursion-desired bit. header[2] is the first flags byte, whose low
		// bit is RD.
		flags |= 0x0100
	}

	var answers []string
	addresses := r.Lookup(name)
	switch {
	case !inServiceZone(name):
		flags |= 0x0005 // REFUSED
	case len(addresses) == 0:
		flags |= 0x0400 | 0x0003 // AA + NXDOMAIN
	default:
		// The name exists, and that is the answer whatever type was asked for.
		// "No such name" to an AAAA query makes musl drop the address it got
		// for the A query it sent beside it.
		flags |= 0x0400 // AA
		if qtype == 1 { // A
			answers = addresses
		}
	}

	response = binary.BigEndian.AppendUint16(response, flags)
	response = binary.BigEndian.AppendUint16(response, 1) // QDCOUNT
	response = binary.BigEndian.AppendUint16(response, 0) // ANCOUNT filled after encoding
	response = binary.BigEndian.AppendUint16(response, 0) // NSCOUNT
	response = binary.BigEndian.AppendUint16(response, 0) // ARCOUNT
	response = append(response, question...)

	// A compressed A record uses two bytes for the pointer, ten for
	// type, class, TTL and data length, and four for the address.
	const recordSize = 16
	var count uint16
	for _, answer := range answers {
		address := net.ParseIP(answer).To4()
		if address == nil {
			continue
		}
		if len(response)+recordSize > limit {
			response[2] |= 0x02 // TC
			break
		}
		response = append(response, 0xC0, 0x0C)
		response = binary.BigEndian.AppendUint16(response, 1) // A
		response = binary.BigEndian.AppendUint16(response, 1) // IN
		response = binary.BigEndian.AppendUint32(response, dnsTTL)
		response = binary.BigEndian.AppendUint16(response, 4)
		response = append(response, address...)
		count++
	}
	binary.BigEndian.PutUint16(response[6:8], count)
	return response, nil
}

// inServiceZone reports whether a name is this resolver's to answer for: a bare
// workload name, or anything under the service domain.
func inServiceZone(name string) bool {
	if _, ok := control.ParseServiceName(name); ok {
		return true
	}
	name = strings.TrimSuffix(strings.ToLower(name), ".")
	for _, domain := range []string{control.ServiceDomain, control.ClusterDomain} {
		if name == domain || strings.HasSuffix(name, "."+domain) {
			return true
		}
	}
	return false
}

// parseQuery extracts the header, raw question, name, and type from a query.
func parseQuery(query []byte) (header []byte, question []byte, name string, qtype uint16, err error) {
	if len(query) > maxDNSMessage {
		return nil, nil, "", 0, fmt.Errorf("dns query exceeds %d bytes", maxDNSMessage)
	}
	return parseQuestion(query)
}

// parseQuestion does the same for a message of any length.
func parseQuestion(query []byte) (header []byte, question []byte, name string, qtype uint16, err error) {
	if len(query) < 12 {
		return nil, nil, "", 0, fmt.Errorf("dns query is too short")
	}
	if binary.BigEndian.Uint16(query[4:6]) != 1 {
		// Exactly one question. Multi-question queries are not used in
		// practice and supporting them would complicate the parser for nothing.
		return nil, nil, "", 0, fmt.Errorf("dns query must carry exactly one question")
	}

	var labels []string
	offset := 12
	for offset < len(query) {
		length := int(query[offset])
		if length == 0 {
			offset++
			break
		}
		if length&0xC0 != 0 {
			// Compression pointers are not valid in a question section.
			return nil, nil, "", 0, fmt.Errorf("dns question uses compression")
		}
		offset++
		if offset+length > len(query) {
			return nil, nil, "", 0, fmt.Errorf("dns label runs past the message")
		}
		labels = append(labels, string(query[offset:offset+length]))
		offset += length
	}
	if offset+4 > len(query) {
		return nil, nil, "", 0, fmt.Errorf("dns question is truncated")
	}
	qtype = binary.BigEndian.Uint16(query[offset : offset+2])
	offset += 4

	return query[:4], query[12:offset], strings.Join(labels, "."), qtype, nil
}
