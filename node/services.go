package node

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"log/slog"
	"maps"
	"math/big"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/netip"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/arcbjorn/a4s/control"
)

// ServicesConfig describes how this node exchanges connections with others.
type ServicesConfig struct {
	NodeID string
	// Identity is the key this node enrolled with. The others know it as this
	// node's, so it is what a connection between nodes is authenticated with.
	Identity ed25519.PrivateKey
	// Subnet is where services that run elsewhere get an address on this node.
	// It must not be used by anything the node has to reach.
	Subnet netip.Prefix
	// StatePath, when set, is where those addresses are kept. A workload may
	// hold on to one, so a service keeps its own.
	StatePath string
	// Allocations lists what this node runs. A caller is known by its address,
	// and a connection is passed only to a copy that is really here.
	Allocations func() []FilteredAllocation
	// Admits says whether a workload on another node may open a connection to
	// one on this node. Nil admits everybody.
	Admits func(caller, from, workload string, port int) error
	// Prepare makes the host take connections to the whole subnet. Nil uses the
	// host's routing table.
	Prepare func(netip.Prefix) error
	Logger  *slog.Logger
}

// Services carries connections to services whose copies run on other nodes.
//
// An allocation's address means nothing on another node, and its port says
// nothing about which service is meant. So a service that runs elsewhere has an
// address on the caller's node. Behind it, this node opens a stream to a node
// that has a ready copy, and says which service it is for and which workload is
// calling. That node checks the caller against the network policy of the callee
// and opens the last part of the way to the copy.
//
// All streams between two nodes share one TLS connection, on which both prove to
// hold the key they enrolled with. A workload can reach the port as well, but it
// has no such key and cannot speak for a node.
type Services struct {
	config      ServicesConfig
	certificate tls.Certificate

	mu   sync.Mutex
	zone control.ServiceZone
	// addresses are given to services by name, and never to another one while
	// there are unused ones left.
	addresses map[string]netip.Addr
	// listeners take the connections of workloads here, by service.
	listeners map[string]*serviceListener
	// inbound takes the connections of other nodes.
	inbound *http.Server
	bound   netip.AddrPort
	peers   map[string]*servicePeer
	// beyond are the same nodes, with connections of their own for the gateway here.
	beyond map[string]*servicePeer
	// streams are the connections of other nodes to copies here.
	streams map[*serviceStream]struct{}
	next    int
	// reported holds what was logged already, so that a fault that repeats with
	// every connection is said once.
	reported map[string]bool
	closed   bool
}

type serviceListener struct {
	net.Listener
	address netip.AddrPort
}

// servicePeer is the client side of the connection to one node.
type servicePeer struct {
	control.ServicePeer
	client *http.Transport
	// failedAt is when it could not be reached. It is tried last for a while.
	failedAt time.Time
}

// serviceCall says what a connection to another node is for.
type serviceCall struct {
	workload string
	port     int
	// caller is the workload that connects. For a request that the gateway passes on
	// it is empty, and route is the host that was asked for.
	caller, route string
	// allocation is the one copy that is meant. Empty leaves the choice to its node.
	allocation string
}

// serviceStream is one connection from another node to a copy here.
type serviceStream struct {
	serviceCall
	key string
	end context.CancelCauseFunc
}

const (
	serviceDialTimeout = 3 * time.Second
	// servicePeerPause is how long a node that did not answer is tried last.
	servicePeerPause = 15 * time.Second
	// A peer that is silent this long is asked for a sign of life, and has a few
	// seconds to give one. After that its connections are ended, so a workload is
	// told instead of waiting on a machine that is gone.
	servicePingAfter   = 10 * time.Second
	servicePingTimeout = 5 * time.Second
	// Requests of the gateway do not wait as long, and lose less when they are cut
	// off for nothing: a visitor asks again, and many a workload does not connect again.
	gatewayPingAfter   = 2 * time.Second
	gatewayPingTimeout = 3 * time.Second
	// How much one slow reader, and all of them together, may leave waiting here.
	serviceStreamBuffer = 1 << 20
	servicePeerBuffer   = 32 << 20

	serviceStreams = 1000
	serviceRetry   = 5 * time.Second

	servicePath    = "/connect"
	workloadHeader = "A4s-Workload"
	portHeader     = "A4s-Port"
	callerHeader   = "A4s-Caller"
	routeHeader    = "A4s-Route"
	copyHeader     = "A4s-Allocation"
)

func NewServices(config ServicesConfig) (*Services, error) {
	if len(config.Identity) != ed25519.PrivateKeySize {
		return nil, fmt.Errorf("services on other nodes need this node's identity key")
	}
	if !config.Subnet.IsValid() || !config.Subnet.Addr().Is4() || config.Subnet.Bits() > 30 {
		return nil, fmt.Errorf("%s is not an IPv4 network for services", config.Subnet)
	}
	if !control.IsPrivateRange(config.Subnet) {
		// A policy that opens the internet leaves private ranges out. Anywhere
		// else, it would open every service too.
		return nil, fmt.Errorf("the service subnet %s is not a private network", config.Subnet)
	}
	if config.Logger == nil {
		config.Logger = slog.New(slog.DiscardHandler)
	}
	if config.Prepare == nil {
		config.Prepare = takeLocally
	}
	config.Subnet = config.Subnet.Masked()
	certificate, err := nodeCertificate(config.NodeID, config.Identity)
	if err != nil {
		return nil, err
	}
	services := &Services{
		config: config, certificate: certificate,
		addresses: map[string]netip.Addr{}, listeners: map[string]*serviceListener{},
		peers: map[string]*servicePeer{}, beyond: map[string]*servicePeer{}, streams: map[*serviceStream]struct{}{},
		reported: map[string]bool{},
	}
	return services, services.restore()
}

// nodeCertificate wraps the identity key, because TLS wants a certificate. What
// counts is the key in it; nobody reads the rest.
func nodeCertificate(nodeID string, key ed25519.PrivateKey) (tls.Certificate, error) {
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: nodeID},
		NotBefore: time.Unix(0, 0), NotAfter: time.Date(9999, 1, 1, 0, 0, 0, 0, time.UTC),
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, key.Public(), key)
	if err != nil {
		return tls.Certificate{}, fmt.Errorf("make the node's certificate: %w", err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, nil
}

// peerKey returns the identity a peer proved to hold.
func peerKey(state tls.ConnectionState) string {
	if len(state.PeerCertificates) == 0 {
		return ""
	}
	key, ok := state.PeerCertificates[0].PublicKey.(ed25519.PublicKey)
	if !ok {
		return ""
	}
	return base64.StdEncoding.EncodeToString(key)
}

// restore reads the addresses given out before. A damaged file costs nothing but
// new addresses, which callers learn with their next lookup.
func (s *Services) restore() error {
	if s.config.StatePath == "" {
		return nil
	}
	raw, err := os.ReadFile(s.config.StatePath)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read service addresses: %w", err)
	}
	kept := map[string]netip.Addr{}
	if err := json.Unmarshal(raw, &kept); err != nil {
		s.config.Logger.Warn("giving services new addresses", slog.Any("error", err))
		return nil
	}
	used := map[netip.Addr]bool{}
	for _, workload := range slices.Sorted(maps.Keys(kept)) {
		// The subnet may have been changed since.
		if address := kept[workload]; s.config.Subnet.Contains(address) && !used[address] {
			s.addresses[workload], used[address] = address, true
		}
	}
	return nil
}

// Apply takes up a zone: which services run elsewhere, and which nodes there are.
func (s *Services) Apply(zone control.ServiceZone) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	s.zone = zone
	clear(s.reported)
	if err := s.assign(); err != nil {
		return err
	}
	for _, peers := range []map[string]*servicePeer{s.peers, s.beyond} {
		for id, peer := range peers {
			if zone.Peers[id] != peer.ServicePeer {
				peer.client.CloseIdleConnections()
				delete(peers, id)
			}
		}
	}
	s.judge()
	s.listen()
	return nil
}

// remote returns the copies of a service on other nodes, and its port.
func (s *Services) remote(workload string) (endpoints []control.ResolvedEndpoint, port int) {
	for _, endpoint := range s.zone.Records[control.ServiceName(workload)] {
		if !endpoint.Local && endpoint.ServicePort > 0 {
			endpoints, port = append(endpoints, endpoint), endpoint.ServicePort
		}
	}
	return endpoints, port
}

// remoteServices lists the services with a copy on another node.
func (s *Services) remoteServices() []string {
	var workloads []string
	for name := range s.zone.Records {
		if workload, ok := control.ParseServiceName(name); ok {
			if _, port := s.remote(workload); port > 0 {
				workloads = append(workloads, workload)
			}
		}
	}
	slices.Sort(workloads)
	return workloads
}

// assign gives every service that runs elsewhere an address.
func (s *Services) assign() error {
	wanted := s.remoteServices()
	missing := slices.DeleteFunc(slices.Clone(wanted), func(workload string) bool {
		_, held := s.addresses[workload]
		return held
	})
	if len(missing) == 0 {
		return nil
	}
	next := maps.Clone(s.addresses)
	free := s.unused(next)
	if len(free) < len(missing) {
		// Only now are the addresses of services that are gone given away.
		maps.DeleteFunc(next, func(workload string, _ netip.Addr) bool { return !slices.Contains(wanted, workload) })
		if free = s.unused(next); len(free) < len(missing) {
			return fmt.Errorf("the service subnet %s has no address left for %q", s.config.Subnet, missing[len(free)])
		}
	}
	for i, workload := range missing {
		next[workload] = free[i]
	}
	if s.config.StatePath != "" {
		raw, err := json.Marshal(next)
		if err != nil {
			return fmt.Errorf("encode service addresses: %w", err)
		}
		if err := writeAtomic(s.config.StatePath, raw); err != nil {
			return fmt.Errorf("keep service addresses: %w", err)
		}
	}
	s.addresses = next
	return nil
}

func (s *Services) unused(addresses map[string]netip.Addr) []netip.Addr {
	used := map[netip.Addr]bool{}
	for _, address := range addresses {
		used[address] = true
	}
	var free []netip.Addr
	// The first address names the network and the last one is its broadcast.
	for address := s.config.Subnet.Addr().Next(); s.config.Subnet.Contains(address.Next()); address = address.Next() {
		if !used[address] {
			free = append(free, address)
		}
	}
	return free
}

// Addresses returns where workloads on this node reach a workload that runs on others, and each of
// its copies that has a name of its own.
func (s *Services) Addresses(workload string) []netip.AddrPort {
	s.mu.Lock()
	defer s.mu.Unlock()
	var found []netip.AddrPort
	for _, service := range s.remoteServices() {
		if of, _, _ := control.SplitReplicaName(service); of == workload {
			if address, ok := s.address(service); ok {
				found = append(found, address)
			}
		}
	}
	return found
}

// Address returns where workloads on this node reach a service that runs on
// others. It has no address while it runs on none.
func (s *Services) Address(workload string) (netip.AddrPort, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.address(workload)
}

func (s *Services) address(workload string) (netip.AddrPort, bool) {
	address, held := s.addresses[workload]
	_, port := s.remote(workload)
	if !held || port <= 0 || port > 65535 {
		return netip.AddrPort{}, false
	}
	return netip.AddrPortFrom(address, uint16(port)), true
}

// Maintain keeps listening. The address other nodes connect to may not exist yet
// when the host starts, and somebody may clear the routing table.
func (s *Services) Maintain(ctx context.Context) {
	ticker := time.NewTicker(serviceRetry)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.mu.Lock()
			if !s.closed {
				s.listen()
			}
			s.mu.Unlock()
		}
	}
}

func (s *Services) report(message string, err error) {
	if key := message + err.Error(); !s.reported[key] {
		s.reported[key] = true
		s.config.Logger.Warn(message, slog.Any("error", err))
	}
}

// listen brings the listeners in line with the zone. What fails is reported and
// tried again.
func (s *Services) listen() {
	wanted := map[string]netip.AddrPort{}
	for _, workload := range s.remoteServices() {
		if address, ok := s.address(workload); ok {
			wanted[workload] = address
		}
	}
	for workload, listener := range s.listeners {
		if wanted[workload] != listener.address {
			_ = listener.Close()
			delete(s.listeners, workload)
		}
	}
	if len(wanted) > 0 {
		if err := s.config.Prepare(s.config.Subnet); err != nil {
			s.report("services on other nodes cannot be reached", err)
			return
		}
	}
	for workload, address := range wanted {
		if s.listeners[workload] != nil {
			continue
		}
		listener, err := net.Listen("tcp4", address.String())
		if err != nil {
			s.report("a service on another node cannot be reached", err)
			continue
		}
		s.listeners[workload] = &serviceListener{Listener: listener, address: address}
		go s.accept(listener, workload)
	}
	s.listenForPeers()
}

// listenForPeers takes connections of other nodes at the address the inventory
// has for this one.
func (s *Services) listenForPeers() {
	own := s.zone.Peers[s.config.NodeID]
	var wanted netip.AddrPort
	if address, err := netip.ParseAddr(own.Address); err == nil && own.Port > 0 && own.Port <= 65535 {
		wanted = netip.AddrPortFrom(address, uint16(own.Port))
	}
	if s.inbound != nil && s.bound == wanted {
		return
	}
	if s.inbound != nil {
		_ = s.inbound.Close()
		s.inbound, s.bound = nil, netip.AddrPort{}
	}
	if !wanted.IsValid() {
		return
	}
	listener, err := net.Listen("tcp", wanted.String())
	if err != nil {
		s.report("not taking connections of other nodes", err)
		return
	}
	protocols := new(http.Protocols)
	protocols.SetHTTP2(true)
	server := &http.Server{
		Handler:           http.HandlerFunc(s.serve),
		Protocols:         protocols,
		ReadHeaderTimeout: serviceDialTimeout * 2,
		ErrorLog:          log.New(io.Discard, "", 0),
		HTTP2: &http.HTTP2Config{
			MaxConcurrentStreams: serviceStreams,
			SendPingTimeout:      servicePingAfter, PingTimeout: servicePingTimeout,
			MaxReceiveBufferPerStream: serviceStreamBuffer, MaxReceiveBufferPerConnection: servicePeerBuffer,
		},
		TLSConfig: &tls.Config{
			MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{s.certificate},
			// There is no authority to ask. The key itself is compared.
			ClientAuth: tls.RequireAnyClientCert,
			VerifyConnection: func(state tls.ConnectionState) error {
				s.mu.Lock()
				defer s.mu.Unlock()
				if s.peerNamed(peerKey(state)) == "" {
					return errors.New("not a node of this cluster")
				}
				return nil
			},
		},
	}
	s.inbound, s.bound = server, wanted
	s.config.Logger.Info("taking connections of other nodes", slog.String("addr", wanted.String()))
	go func() { _ = server.ServeTLS(listener, "", "") }()
}

func (s *Services) peerNamed(key string) string {
	if key == "" {
		return ""
	}
	for id, peer := range s.zone.Peers {
		if peer.Identity == key && id != s.config.NodeID {
			return id
		}
	}
	return ""
}

// Close ends every connection.
func (s *Services) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	for _, listener := range s.listeners {
		_ = listener.Close()
	}
	for _, peers := range []map[string]*servicePeer{s.peers, s.beyond} {
		for _, peer := range peers {
			peer.client.CloseIdleConnections()
		}
	}
	for stream := range s.streams {
		stream.end(errors.New("the node is stopping"))
	}
	if s.inbound != nil {
		return s.inbound.Close()
	}
	return nil
}

// ---- the caller's side

func (s *Services) accept(listener net.Listener, workload string) {
	for {
		conn, err := listener.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return
			}
			// Out of file descriptors, for example. It passes.
			time.Sleep(100 * time.Millisecond)
			continue
		}
		go s.carry(conn.(*net.TCPConn), workload)
	}
}

// caller tells which workload an address on this node belongs to.
func (s *Services) caller(address net.Addr) string {
	from, err := netip.ParseAddrPort(address.String())
	if err != nil {
		return ""
	}
	for _, allocation := range s.config.Allocations() {
		if allocation.Address == from.Addr().Unmap().String() {
			return allocation.Workload
		}
	}
	return ""
}

// callFor says what a connection to a service is for. The service is a workload, or one copy of it
// under its own name.
func (s *Services) callFor(service, caller string) serviceCall {
	workload, allocation, _ := control.SplitReplicaName(service)
	s.mu.Lock()
	defer s.mu.Unlock()
	_, port := s.remote(service)
	return serviceCall{workload: workload, allocation: allocation, port: port, caller: caller}
}

// carry connects one caller to a copy of a service on another node.
func (s *Services) carry(conn *net.TCPConn, workload string) {
	defer conn.Close()
	caller := s.caller(conn.RemoteAddr())
	if caller == "" {
		// Only workloads of this node are given these addresses. Nobody else can
		// be named to the other side, and so nobody else is let through.
		reset(conn)
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	call := s.callFor(workload, caller)

	var failures []error
	for _, id := range s.candidates(workload) {
		stream, err := s.open(ctx, id, call, conn)
		if err != nil {
			failures = append(failures, fmt.Errorf("node %q: %w", id, err))
			continue
		}
		defer stream.Close()
		if _, err := io.Copy(conn, stream); err != nil {
			// Cut short. The caller has to see that, and not a normal end.
			reset(conn)
		}
		return
	}
	reset(conn)
	if len(failures) == 0 {
		failures = append(failures, errors.New("no node has a copy that is ready"))
	}
	s.mu.Lock()
	s.report(fmt.Sprintf("%s could not be connected to %s", caller, workload), errors.Join(failures...))
	s.mu.Unlock()
}

// reset makes the close of a connection look like the failure it is.
func reset(conn *net.TCPConn) { _ = conn.SetLinger(0) }

// candidates lists the nodes with a copy of a service, in the order to try them.
// They take turns, and one that did not answer lately comes last.
func (s *Services) candidates(workload string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	endpoints, _ := s.remote(workload)
	// A node with more copies gets more of the connections.
	var nodes []string
	for i := range endpoints {
		nodes = append(nodes, endpoints[(i+s.next)%len(endpoints)].Node)
	}
	s.next++
	var ready, failed []string
	for _, id := range nodes {
		switch {
		case slices.Contains(ready, id) || slices.Contains(failed, id):
		case s.peers[id] != nil && time.Since(s.peers[id].failedAt) < servicePeerPause:
			failed = append(failed, id)
		default:
			ready = append(ready, id)
		}
	}
	return append(ready, failed...)
}

// connections are where the ones for a call are kept.
func (s *Services) connections(call serviceCall) map[string]*servicePeer {
	if call.route != "" {
		return s.beyond
	}
	return s.peers
}

func (s *Services) peer(id string, call serviceCall) (*servicePeer, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	known, ok := s.zone.Peers[id]
	if !ok || known.Address == "" || known.Port <= 0 {
		return nil, errors.New("nobody said where it is")
	}
	peers := s.connections(call)
	if peers[id] == nil {
		peers[id] = s.newPeer(id, known, call)
	}
	return peers[id], nil
}

func (s *Services) newPeer(id string, known control.ServicePeer, call serviceCall) *servicePeer {
	pingAfter, pingTimeout := servicePingAfter, servicePingTimeout
	if call.route != "" {
		pingAfter, pingTimeout = gatewayPingAfter, gatewayPingTimeout
	}
	protocols := new(http.Protocols)
	protocols.SetHTTP2(true)
	peer := &servicePeer{ServicePeer: known}
	peer.client = &http.Transport{
		Protocols:           protocols,
		DialContext:         (&net.Dialer{Timeout: serviceDialTimeout}).DialContext,
		TLSHandshakeTimeout: serviceDialTimeout,
		IdleConnTimeout:     2 * time.Minute,
		DisableCompression:  true,
		HTTP2: &http.HTTP2Config{
			SendPingTimeout: pingAfter, PingTimeout: pingTimeout,
			MaxReceiveBufferPerStream: serviceStreamBuffer, MaxReceiveBufferPerConnection: servicePeerBuffer,
		},
		TLSClientConfig: selfSignedPeer(id, known, s.certificate),
	}
	return peer
}

// selfSignedPeer is how this node connects to another one. There is no authority in a cluster, and every
// node has a certificate that it signed itself, so the usual check has nothing to go by and is turned off.
// What is checked instead is the key: the server says which one the other node has, and TLS makes it prove
// that it holds it.
func selfSignedPeer(id string, known control.ServicePeer, own tls.Certificate) *tls.Config {
	return &tls.Config{
		MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{own},
		InsecureSkipVerify: true,
		VerifyConnection: func(state tls.ConnectionState) error {
			// A key of another kind reads as none, and none is no key that anybody could be known by.
			if key := peerKey(state); key == "" || key != known.Identity {
				return fmt.Errorf("what answers at %s is not node %q", known.Address, id)
			}
			return nil
		},
	}
}

// refusal is an answer of the other node, which is there and says no.
type refusal struct{ reason string }

func (r *refusal) Error() string { return r.reason }

// open asks another node for a connection to a service and returns what comes
// back from it. Nothing of what the caller sends is read before the node has
// agreed, so a refusal costs nothing and the next node can be asked.
func (s *Services) open(ctx context.Context, id string, call serviceCall, conn callerConn) (io.ReadCloser, error) {
	peer, err := s.peer(id, call)
	if err != nil {
		return nil, err
	}
	begun := time.Now()
	stream, reused, err := s.request(ctx, peer, call, conn)
	var refused *refusal
	if err != nil && reused && !errors.As(err, &refused) && time.Since(begun) < serviceDialTimeout {
		// The connection was from before and may have died since, as it does when
		// the other node restarts. That says nothing about the node now. A node that
		// was silent for longer would only make the caller wait once more.
		stream, _, err = s.request(ctx, peer, call, conn)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err == nil || errors.As(err, &refused) {
		peer.failedAt = time.Time{}
	} else {
		peer.failedAt = time.Now()
		if peers := s.connections(call); peers[id] == peer {
			// Whoever comes next starts with a connection of its own, and not on
			// the one that got no answer. Streams that are on it stay there until
			// it is found dead.
			peers[id] = s.newPeer(id, peer.ServicePeer, call)
			peers[id].failedAt = peer.failedAt
			peer.client.CloseIdleConnections()
		}
	}
	return stream, err
}

// request makes one attempt, and reports whether it was on a connection that was
// there already.
func (s *Services) request(ctx context.Context, peer *servicePeer, call serviceCall,
	conn callerConn) (stream io.ReadCloser, reused bool, err error) {

	ctx, cancel := context.WithCancel(httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		GotConn: func(got httptrace.GotConnInfo) { reused = got.Reused },
	}))
	upload := &gated{conn: conn, open: make(chan bool, 1)}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost,
		"https://"+net.JoinHostPort(peer.Address, strconv.Itoa(peer.Port))+servicePath, upload)
	if err != nil {
		cancel()
		return nil, false, err
	}
	request.Header.Set(workloadHeader, call.workload)
	request.Header.Set(portHeader, strconv.Itoa(call.port))
	for header, value := range map[string]string{
		callerHeader: call.caller, routeHeader: call.route, copyHeader: call.allocation,
	} {
		if value != "" {
			request.Header.Set(header, value)
		}
	}

	// The other node has to answer in time as well, not only to be there.
	limit := time.AfterFunc(2*serviceDialTimeout, cancel)
	response, err := peer.client.RoundTrip(request)
	if !limit.Stop() {
		if err == nil {
			_ = response.Body.Close()
		}
		err = errors.New("no answer in time")
	}
	if err == nil && response.StatusCode != http.StatusOK {
		reason, _ := io.ReadAll(io.LimitReader(response.Body, 512))
		_ = response.Body.Close()
		err = &refusal{reason: strings.TrimSpace(string(reason))}
	}
	if err != nil {
		upload.refuse()
		cancel()
		return nil, reused, err
	}
	upload.accepted.Store(true)
	upload.open <- true
	return &download{ReadCloser: response.Body, cancel: cancel}, reused, nil
}

// callerConn is what is needed of a connection whose bytes are sent to another node.
type callerConn interface {
	io.Reader
	SetReadDeadline(time.Time) error
}

// gated is a request body that is read only once the request was accepted.
type gated struct {
	conn     callerConn
	open     chan bool
	ready    bool
	accepted atomic.Bool
}

func (g *gated) Read(buffer []byte) (int, error) {
	if !g.ready {
		if g.ready = <-g.open; !g.ready {
			return 0, io.ErrUnexpectedEOF
		}
	}
	return g.conn.Read(buffer)
}

// Close is called when nobody wants the rest. The other side has finished then,
// or is gone, and a caller that says nothing more must not hold that up.
func (g *gated) Close() error {
	if g.accepted.Load() {
		return g.conn.SetReadDeadline(time.Unix(1, 0))
	}
	g.refuse()
	return nil
}

func (g *gated) refuse() {
	select {
	case g.open <- false:
	default:
	}
}

type download struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (d *download) Close() error {
	defer d.cancel()
	return d.ReadCloser.Close()
}

// ---- the callee's side

// serve takes one connection of another node to a copy here.
func (s *Services) serve(writer http.ResponseWriter, request *http.Request) {
	port, _ := strconv.Atoi(request.Header.Get(portHeader))
	ctx, end := context.WithCancelCause(request.Context())
	defer end(nil)
	stream := &serviceStream{key: peerKey(*request.TLS), end: end, serviceCall: serviceCall{
		workload: request.Header.Get(workloadHeader), port: port,
		caller: request.Header.Get(callerHeader), route: request.Header.Get(routeHeader),
		allocation: request.Header.Get(copyHeader),
	}}
	if request.Method != http.MethodPost || request.URL.Path != servicePath ||
		(stream.caller == "") == (stream.route == "") {
		http.Error(writer, "not a connection to a service", http.StatusBadRequest)
		return
	}
	// Judged and registered in one step, so that a permission taken away in this
	// very moment is not missed.
	s.mu.Lock()
	err := s.permitted(stream)
	if err == nil {
		s.streams[stream] = struct{}{}
	}
	if err != nil {
		s.report("refused a connection", err)
	}
	s.mu.Unlock()
	if err != nil {
		http.Error(writer, err.Error(), http.StatusForbidden)
		return
	}
	defer func() {
		s.mu.Lock()
		delete(s.streams, stream)
		s.mu.Unlock()
	}()

	conn, err := s.dialCopy(ctx, stream)
	if err != nil {
		http.Error(writer, err.Error(), http.StatusServiceUnavailable)
		return
	}
	defer conn.Close()
	// Ends both directions below, whichever side gave up.
	defer context.AfterFunc(ctx, func() { reset(conn); _ = conn.Close() })()

	response := http.NewResponseController(writer)
	writer.WriteHeader(http.StatusOK)
	if response.Flush() != nil {
		panic(http.ErrAbortHandler)
	}
	go func() {
		if _, err := io.Copy(conn, request.Body); err != nil {
			end(errors.New("the caller is gone"))
			return
		}
		// The caller has said everything and still waits for the answer.
		_ = conn.CloseWrite()
	}()
	// When the copy has said everything the whole connection ends. HTTP/2 cannot
	// close only this direction, and next to nothing depends on the other then.
	if _, err := io.Copy(&flushed{writer, response}, conn); err != nil || ctx.Err() != nil {
		// The caller must not take a broken connection for a finished one.
		panic(http.ErrAbortHandler)
	}
}

type flushed struct {
	io.Writer
	response *http.ResponseController
}

func (f *flushed) Write(data []byte) (int, error) {
	n, err := f.Writer.Write(data)
	if err == nil {
		err = f.response.Flush()
	}
	return n, err
}

// permitted reports why a connection may not be there.
func (s *Services) permitted(stream *serviceStream) error {
	from := s.peerNamed(stream.key)
	if from == "" {
		return errors.New("the caller's node is not part of this cluster any more")
	}
	if stream.route != "" {
		// As on the gateway's own node, no policy is asked about its requests. What
		// lets them in is a route to this workload that was given to that node.
		if !slices.Contains(s.zone.Gateways[stream.workload], from) {
			return fmt.Errorf("the gateway of node %q serves no route to %s", from, stream.workload)
		}
		return nil
	}
	if s.config.Admits == nil {
		return nil
	}
	return s.config.Admits(stream.caller, s.zone.Peers[from].Address, stream.workload, stream.port)
}

// judge ends the connections that would not be let in any more.
func (s *Services) judge() {
	for stream := range s.streams {
		if err := s.permitted(stream); err != nil {
			stream.end(err)
		}
	}
}

// Rejudge is told that the network policy has changed.
func (s *Services) Rejudge() {
	s.mu.Lock()
	defer s.mu.Unlock()
	clear(s.reported)
	s.judge()
}

// dialCopy connects to a ready copy on this node. The server says which ones are
// ready, and the node checks that they are here: an address may have been given
// to another workload since.
func (s *Services) dialCopy(ctx context.Context, stream *serviceStream) (*net.TCPConn, error) {
	var addresses []string
	here := map[string]string{}
	for _, allocation := range s.config.Allocations() {
		if allocation.Workload != stream.workload || allocation.Address == "" {
			continue
		}
		here[allocation.ID] = allocation.Address
		// The gateway was told which copies are ready, and passes on to the one it
		// names. As for a copy on its own node, being here is enough.
		if allocation.ID == stream.allocation && allocation.Port == stream.port {
			addresses = append(addresses, net.JoinHostPort(allocation.Address, strconv.Itoa(allocation.Port)))
		}
	}
	s.mu.Lock()
	for _, endpoint := range s.zone.Records[control.ServiceName(stream.workload)] {
		if stream.allocation == "" && endpoint.Local && endpoint.Port == stream.port &&
			here[endpoint.Allocation] == endpoint.Address {
			addresses = append(addresses, endpoint.HostPort())
		}
	}
	first := s.next
	s.next++
	s.mu.Unlock()

	err := fmt.Errorf("no copy of %s is ready here", stream.workload)
	if stream.allocation != "" {
		err = fmt.Errorf("%s is not here, or not on port %d", stream.allocation, stream.port)
	}
	for i := range addresses {
		var conn net.Conn
		dialer := net.Dialer{Timeout: serviceDialTimeout / 2}
		if conn, err = dialer.DialContext(ctx, "tcp4", addresses[(first+i)%len(addresses)]); err == nil {
			return conn.(*net.TCPConn), nil
		}
	}
	return nil, err
}
