package node

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/arcbjorn/a4s/control"
)

// serviceNode is one side of a pair. Workloads are told apart by their loopback
// address, as they are by the address of their container on a real node.
type serviceNode struct {
	*Services
	id          string
	key         ed25519.PrivateKey
	peer        control.ServicePeer
	mu          sync.Mutex
	allocations []FilteredAllocation
	admits      func(caller, from, workload string, port int) error
}

func (n *serviceNode) start(t *testing.T) {
	t.Helper()
	services, err := NewServices(ServicesConfig{
		NodeID: n.id, Identity: n.key, Subnet: netip.MustParsePrefix("10.43.0.0/24"),
		Allocations: func() []FilteredAllocation {
			n.mu.Lock()
			defer n.mu.Unlock()
			return n.allocations
		},
		Admits: func(caller, from, workload string, port int) error {
			if n.admits == nil {
				return nil
			}
			return n.admits(caller, from, workload, port)
		},
		Prepare: func(netip.Prefix) error { return nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	// Loopback stands in for a network the host has taken.
	services.config.Subnet = netip.PrefixFrom(netip.AddrFrom4([4]byte{127, 77, n.id[0], 0}), 24)
	n.Services = services
	t.Cleanup(func() { _ = services.Close() })
}

// runs replaces what a node runs.
func (n *serviceNode) runs(allocations ...FilteredAllocation) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.allocations = allocations
}

func freePort(t *testing.T) int {
	t.Helper()
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	return listener.Addr().(*net.TCPAddr).Port
}

func newServiceNode(t *testing.T, id string) *serviceNode {
	t.Helper()
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	n := &serviceNode{id: id, key: private, peer: control.ServicePeer{
		Address: "127.0.0.1", Port: freePort(t), Identity: base64.StdEncoding.EncodeToString(public)}}
	n.start(t)
	return n
}

type servicePair struct {
	t           *testing.T
	alpha, beta *serviceNode
	port        int
	peers       map[string]control.ServicePeer
	gateways    map[string][]string
}

// newServicePair runs api on beta, and web and stranger on alpha.
func newServicePair(t *testing.T, serve func(*net.TCPConn)) *servicePair {
	t.Helper()
	if runtime.GOOS != "linux" {
		t.Skip("needs all of 127.0.0.0/8")
	}
	listener, err := net.Listen("tcp4", "127.0.0.50:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go serve(conn.(*net.TCPConn))
		}
	}()
	p := &servicePair{t: t, alpha: newServiceNode(t, "alpha"), beta: newServiceNode(t, "beta"),
		port: listener.Addr().(*net.TCPAddr).Port}
	p.alpha.allocations = []FilteredAllocation{
		{ID: "web-0", Workload: "web", Address: "127.0.0.2"}, {ID: "stranger-0", Workload: "stranger", Address: "127.0.0.3"}}
	p.beta.allocations = []FilteredAllocation{{ID: "api-0", Workload: "api", Address: "127.0.0.50"}}
	p.peers = map[string]control.ServicePeer{"alpha": p.alpha.peer, "beta": p.beta.peer}
	p.publish()
	return p
}

func (p *servicePair) publish() {
	p.t.Helper()
	name := control.ServiceName("api")
	for id, node := range map[string]*serviceNode{"alpha": p.alpha, "beta": p.beta} {
		zone := control.ServiceZone{Node: id, Peers: p.peers, Records: map[string][]control.ResolvedEndpoint{
			name: {{Address: "127.0.0.50", Port: p.port, Allocation: "api-0", Node: "beta", Local: true}}}}
		if id == "alpha" {
			zone.Records[name] = []control.ResolvedEndpoint{{Address: p.beta.peer.Address, Port: p.beta.peer.Port,
				Allocation: "api-0", Node: "beta", ServicePort: p.port}}
		}
		if id == "beta" {
			zone.Gateways = p.gateways
		}
		if err := node.Apply(zone); err != nil {
			p.t.Fatal(err)
		}
	}
}

func (p *servicePair) dial(from string) (*net.TCPConn, error) {
	p.t.Helper()
	address, ok := p.alpha.Address("api")
	if !ok {
		p.t.Fatal("api has no address on alpha")
	}
	dialer := net.Dialer{Timeout: 2 * time.Second, LocalAddr: &net.TCPAddr{IP: net.ParseIP(from)}}
	conn, err := dialer.Dial("tcp4", address.String())
	if err != nil {
		return nil, err
	}
	p.t.Cleanup(func() { conn.Close() })
	return conn.(*net.TCPConn), conn.SetDeadline(time.Now().Add(10 * time.Second))
}

const web, stranger = "127.0.0.2", "127.0.0.3"

// say reports whether a connection from an address carries data both ways.
func (p *servicePair) say(from string) error {
	p.t.Helper()
	conn, err := p.dial(from)
	if err != nil {
		return err
	}
	defer conn.Close()
	return exchange(conn)
}

// refused fails unless a caller is turned away, and at once: one that is left
// waiting cannot tell a refusal from a slow service.
func (p *servicePair) refused(from, who string) {
	p.t.Helper()
	begun := time.Now()
	if err := p.say(from); err == nil {
		p.t.Fatalf("%s got through", who)
	}
	if took := time.Since(begun); took > 5*time.Second {
		p.t.Fatalf("%s waited %s to be refused", who, took)
	}
}

// ends waits until a connection is cut. Another goroutine does that, a moment later.
func ends(t *testing.T, conn net.Conn, otherwise string) {
	t.Helper()
	for begin := time.Now(); exchange(conn) == nil; time.Sleep(time.Millisecond) {
		if time.Since(begin) > 2*time.Second {
			t.Fatal(otherwise)
		}
	}
}

func exchange(conn net.Conn) error {
	if _, err := conn.Write([]byte("ping")); err != nil {
		return err
	}
	_, err := io.ReadFull(conn, make([]byte, 4))
	return err
}

func echoServer(conn *net.TCPConn) { _, _ = io.Copy(conn, conn); conn.Close() }

// What arrives has to be what was sent, in both directions at once, also when
// the caller finishes first and waits.
func TestServiceOnAnotherNodeCarriesData(t *testing.T) {
	p := newServicePair(t, echoServer)
	sent := make([]byte, 5<<20)
	_, _ = rand.Read(sent)
	var group sync.WaitGroup
	for range 8 {
		group.Go(func() {
			conn, err := p.dial(web)
			if err != nil {
				t.Error(err)
				return
			}
			go func() { _, _ = conn.Write(sent); _ = conn.CloseWrite() }()
			got, err := io.ReadAll(conn)
			if err != nil || !bytes.Equal(got, sent) {
				t.Errorf("%d of %d bytes came back: %v", len(got), len(sent), err)
			}
		})
	}
	group.Wait()
}

// A service that sends first, as databases and mail servers do.
func TestServiceMaySpeakFirst(t *testing.T) {
	p := newServicePair(t, func(conn *net.TCPConn) { _, _ = conn.Write([]byte("hello")); conn.Close() })
	conn, err := p.dial(web)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := io.ReadAll(conn); err != nil || string(got) != "hello" {
		t.Fatalf("got %q, %v", got, err)
	}
}

// A connection that breaks on one side must not look finished on the other.
func TestBrokenServiceConnectionIsReported(t *testing.T) {
	p := newServicePair(t, func(conn *net.TCPConn) {
		_, _ = conn.Write([]byte("half"))
		time.Sleep(100 * time.Millisecond)
		_ = conn.SetLinger(0)
		conn.Close()
	})
	conn, err := p.dial(web)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := io.ReadAll(conn); err == nil {
		t.Fatalf("%q looks complete", got)
	}
}

func TestCallerOnAnotherNodeIsJudged(t *testing.T) {
	p := newServicePair(t, echoServer)
	var revoked atomic.Bool
	p.beta.admits = func(caller, from, workload string, port int) error {
		if caller == "web" && from == p.alpha.peer.Address && workload == "api" && port == p.port && !revoked.Load() {
			return nil
		}
		return errors.New("not permitted")
	}
	if err := p.say(web); err != nil {
		t.Fatalf("the permitted caller: %v", err)
	}
	p.refused(stranger, "a caller the policy does not name")
	p.refused("127.0.0.9", "something that is no workload")
	open, err := p.dial(web)
	if err != nil || exchange(open) != nil {
		t.Fatalf("open a connection: %v", err)
	}
	revoked.Store(true)
	p.beta.Rejudge()
	if err := exchange(open); err == nil {
		t.Fatal("a connection outlives its permission")
	}
}

// A workload can reach the port nodes use among themselves. It has no key.
func TestOnlyNodesSpeakForWorkloads(t *testing.T) {
	p := newServicePair(t, echoServer)
	intruder := newServiceNode(t, "intruder")
	for name, certificates := range map[string][]tls.Certificate{"no key": nil, "another key": {intruder.certificate}} {
		conn, err := tls.Dial("tcp", net.JoinHostPort(p.beta.peer.Address, netPort(p.beta.peer.Port)),
			&tls.Config{InsecureSkipVerify: true, Certificates: certificates, NextProtos: []string{"h2"}})
		if err == nil {
			// With TLS 1.3 the refusal arrives after the client is done.
			_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
			_, err = conn.Read(make([]byte, 1))
			conn.Close()
		}
		var timeout net.Error
		if err == nil || errors.As(err, &timeout) && timeout.Timeout() {
			t.Errorf("%s: was let in (%v)", name, err)
		}
	}

	// A key of another kind is none, and a node that nobody has said the key of is not known by that.
	other, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	for _, state := range []tls.ConnectionState{{}, {PeerCertificates: []*x509.Certificate{{PublicKey: other.Public()}}}} {
		if err := selfSignedPeer("beta", control.ServicePeer{}, intruder.certificate).VerifyConnection(state); err == nil {
			t.Error("somebody without a key is let in for a node without one")
		}
	}

	// The same holds the other way: who answers has to be beta.
	impostor := newServiceNode(t, "beta")
	if err := impostor.Apply(control.ServiceZone{Node: "beta", Records: map[string][]control.ResolvedEndpoint{},
		Peers: map[string]control.ServicePeer{"alpha": p.alpha.peer, "beta": impostor.peer}}); err != nil {
		t.Fatal(err)
	}
	moved := p.beta.peer
	moved.Port = impostor.peer.Port
	p.peers["beta"] = moved
	p.publish()
	p.refused(web, "a caller of an impostor")
}

func netPort(port int) string {
	return netip.AddrPortFrom(netip.IPv4Unspecified(), uint16(port)).String()[8:]
}

// The connection between two nodes is kept, and dies with a restart of either.
// The next caller must not pay for that.
func TestServiceSurvivesARestartOfTheOtherNode(t *testing.T) {
	p := newServicePair(t, echoServer)
	if err := p.say(web); err != nil {
		t.Fatal(err)
	}
	_ = p.beta.Close()
	p.refused(web, "a caller of a node that is gone")
	p.beta.start(t)
	p.publish()
	for range 3 {
		if err := p.say(web); err != nil {
			t.Fatalf("after the restart: %v", err)
		}
	}
}

// A retired node is no peer any more, and what it had open ends.
func TestRetiredNodeIsCutOff(t *testing.T) {
	p := newServicePair(t, echoServer)
	open, err := p.dial(web)
	if err != nil || exchange(open) != nil {
		t.Fatalf("open a connection: %v", err)
	}
	delete(p.peers, "alpha")
	p.publish()
	ends(t, open, "the connection of a retired node goes on")
	p.refused(web, "a retired node")
}

// An address may belong to another workload by the time a connection arrives.
func TestCopyThatIsNotHereIsNotDialed(t *testing.T) {
	p := newServicePair(t, echoServer)
	p.beta.allocations = []FilteredAllocation{{ID: "other-0", Workload: "other", Address: "127.0.0.50"}}
	p.refused(web, "a caller of a copy that is not here")
}

// The next node is asked before anything of the caller is used up.
// A cable that is cut says nothing. The caller has to be told in time all the
// same, and the next one must not wait on the connection that is dead.
func TestSilentNodeHoldsNobodyUp(t *testing.T) {
	t.Parallel() // it waits, and nothing else has to
	p := newServicePair(t, echoServer)
	cut := p.cable(false)
	if err := p.say(web); err != nil {
		t.Fatal(err)
	}

	cut.Store(true)
	begun := time.Now()
	if err := p.say(web); err == nil {
		t.Fatal("got through a dead connection")
	}
	if took := time.Since(begun); took > 8*time.Second {
		t.Fatalf("waited %s for a node that says nothing", took)
	}
	begun = time.Now()
	if err := p.say(web); err != nil || time.Since(begun) > 2*time.Second {
		t.Fatalf("the next caller, after %s: %v", time.Since(begun), err)
	}
}

func TestNodeThatIsGoneIsSkipped(t *testing.T) {
	p := newServicePair(t, echoServer)
	name := control.ServiceName("api")
	p.peers["gone"] = control.ServicePeer{Address: "127.0.0.1", Port: freePort(t), Identity: "x"}
	zone := p.alpha.zone
	zone.Peers = p.peers
	zone.Records = map[string][]control.ResolvedEndpoint{name: append([]control.ResolvedEndpoint{
		{Address: "127.0.0.1", Port: 1, Allocation: "api-9", Node: "gone", ServicePort: p.port}}, zone.Records[name]...)}
	if err := p.alpha.Apply(zone); err != nil {
		t.Fatal(err)
	}
	for range 4 {
		if err := p.say(web); err != nil {
			t.Fatal(err)
		}
	}
	if got := p.alpha.candidates("api"); len(got) != 2 || got[1] != "gone" {
		t.Fatalf("the node that does not answer is not tried last: %v", got)
	}
}

func TestServiceAddresses(t *testing.T) {
	path := filepath.Join(t.TempDir(), "addresses.json")
	open := func() *Services {
		t.Helper()
		_, key, _ := ed25519.GenerateKey(rand.Reader)
		services, err := NewServices(ServicesConfig{NodeID: "alpha", Identity: key, StatePath: path,
			Subnet: netip.MustParsePrefix("10.43.0.0/29"), Prepare: func(netip.Prefix) error { return errors.New("not here") }})
		if err != nil {
			t.Fatal(err)
		}
		return services
	}
	zone := func(names ...string) control.ServiceZone {
		records := map[string][]control.ResolvedEndpoint{}
		for _, name := range names {
			records[control.ServiceName(name)] = []control.ResolvedEndpoint{{Address: "x", Port: 1, Node: "beta", ServicePort: 80}}
		}
		records[control.ServiceName("here")] = []control.ResolvedEndpoint{{Address: "10.42.0.2", Port: 80, Node: "alpha", Local: true}}
		return control.ServiceZone{Node: "alpha", Records: records}
	}
	first := open()
	if err := first.Apply(zone("a", "b")); err != nil {
		t.Fatal(err)
	}
	b, ok := first.Address("b")
	if a, _ := first.Address("a"); !ok || a == b || b.Port() != 80 {
		t.Fatalf("a has %s and b has %s", a, b)
	}
	if address, ok := first.Address("here"); ok {
		t.Fatalf("a service that runs only here got %s", address)
	}
	// It is kept over a restart, and while the service is away.
	second := open()
	if err := second.Apply(zone("c")); err != nil {
		t.Fatal(err)
	}
	if _, ok := second.Address("b"); ok {
		t.Fatal("a service that runs nowhere has an address")
	}
	if err := second.Apply(zone("b", "c")); err != nil {
		t.Fatal(err)
	}
	if again, _ := second.Address("b"); again != b {
		t.Fatalf("b moved from %s to %s", b, again)
	}
	// Six addresses. Those of services that are gone are used when it is full.
	if err := second.Apply(zone("d", "e", "f", "g", "h", "i")); err != nil {
		t.Fatal(err)
	}
	if err := second.Apply(zone("d", "e", "f", "g", "h", "i", "j")); err == nil {
		t.Fatal("two services share an address")
	}
}

func TestServiceSubnetHasToBePrivate(t *testing.T) {
	_, key, _ := ed25519.GenerateKey(rand.Reader)
	for _, subnet := range []string{"8.8.8.0/24", "0.0.0.0/0", "fd00::/64", "10.43.0.0/31"} {
		if _, err := NewServices(ServicesConfig{NodeID: "a", Identity: key, Subnet: netip.MustParsePrefix(subnet)}); err == nil {
			t.Errorf("accepted %s", subnet)
		}
	}
}

func TestFirewallJudgesCallersOnOtherNodes(t *testing.T) {
	f := newFilterFixture(t, FirewallConfig{})
	if err := f.Admits("web", "100.64.0.1", "api", 8000); err != nil {
		t.Fatalf("without any policy: %v", err)
	}
	policy := apiPolicy()
	policy.Workloads[0].Ingress = append(policy.Workloads[0].Ingress, control.Opening{CIDR: "100.64.0.2/32", Port: 8000})
	if _, err := f.Execute(context.Background(), applyAction(policy)); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		caller, from, workload string
		port                   int
		want                   bool
	}{
		{"web", "100.64.0.1", "api", 8000, true},
		{"web", "100.64.0.1", "api", 8001, false},
		{"other", "100.64.0.1", "api", 8000, false},
		{"other", "100.64.0.2", "api", 8000, true},
		{"other", "100.64.0.1", "web", 80, true},
	} {
		if err := f.Admits(test.caller, test.from, test.workload, test.port); (err == nil) != test.want {
			t.Errorf("%+v: %v", test, err)
		}
	}
}

// A filtered workload may go to the address of a service it is allowed to call,
// on the port of that service. Any other port there is the node itself.
func TestRulesOpenServicesOnOtherNodes(t *testing.T) {
	services := map[string][]netip.AddrPort{"db": {netip.MustParseAddrPort("10.43.0.3:5432"), netip.MustParseAddrPort("10.43.0.5:5432")},
		"api": {netip.MustParseAddrPort("10.43.0.4:80")}}
	script, err := RenderRules(control.WorkloadRules{Workload: "web", Egress: []control.Opening{
		{Workload: "db"}, {Workload: "api", Port: 8080}, {CIDR: "192.0.2.0/24"}}}, RulePeers{Host: "10.42.0.1", Services: services})
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains([]byte(script), []byte("ip daddr 10.43.0.3 tcp dport 5432 accept")) ||
		!bytes.Contains([]byte(script), []byte("ip daddr 10.43.0.5 tcp dport 5432 accept")) || bytes.Contains([]byte(script), []byte("10.43.0.4")) {
		t.Fatal(script)
	}
}

// Two copies of a workload on another node have names of their own, and each name leads to its copy.
func TestANameLeadsToOneCopy(t *testing.T) {
	answer := func(word string) func(*net.TCPConn) {
		return func(conn *net.TCPConn) {
			_, _ = io.ReadFull(conn, make([]byte, 4))
			_, _ = conn.Write([]byte(word))
			conn.Close()
		}
	}
	p := newServicePair(t, answer("zero"))
	second, err := net.Listen("tcp4", fmt.Sprintf("127.0.0.51:%d", p.port))
	if err != nil {
		t.Skipf("the port is taken there: %v", err)
	}
	defer second.Close()
	go func() {
		for {
			conn, err := second.Accept()
			if err != nil {
				return
			}
			go answer("one!")(conn.(*net.TCPConn))
		}
	}()
	p.beta.allocations = []FilteredAllocation{{ID: "api-0", Workload: "api", Address: "127.0.0.50", Port: p.port}, {ID: "api-1", Workload: "api", Address: "127.0.0.51", Port: p.port}}
	asked := map[string]bool{}
	p.beta.config.Admits = func(caller, _, workload string, _ int) error {
		asked[caller+" "+workload] = true
		return nil
	}
	zone := control.ServiceZone{Node: "alpha", Peers: p.peers, Records: map[string][]control.ResolvedEndpoint{}}
	for _, copy := range []string{"api-0", "api-1"} {
		zone.Records[control.ServiceName(copy+".api")] = []control.ResolvedEndpoint{{
			Address: p.beta.peer.Address, Port: p.beta.peer.Port, Allocation: copy, Node: "beta", ServicePort: p.port}}
	}
	if err := p.alpha.Apply(zone); err != nil {
		t.Fatal(err)
	}
	if got := p.alpha.Addresses("api"); len(got) != 2 || got[0] == got[1] {
		t.Fatalf("addresses %v", got)
	}
	for copy, want := range map[string]string{"api-0": "zero", "api-1": "one!"} {
		address, ok := p.alpha.Address(copy + ".api")
		if !ok {
			t.Fatalf("%s has no address", copy)
		}
		for range 3 {
			dialer := net.Dialer{Timeout: 2 * time.Second, LocalAddr: &net.TCPAddr{IP: net.ParseIP(web)}}
			conn, err := dialer.Dial("tcp4", address.String())
			if err != nil {
				t.Fatal(err)
			}
			_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
			_, _ = conn.Write([]byte("ping"))
			got := make([]byte, 4)
			if _, err := io.ReadFull(conn, got); err != nil || string(got) != want {
				t.Fatalf("%s answers %q, %v", copy, got, err)
			}
			conn.Close()
		}
	}
	// The network policy is that of the workload, and not of a copy.
	if !maps.Equal(asked, map[string]bool{"web api": true}) {
		t.Errorf("asked about %v", asked)
	}
}

// What the node opens for a workload ends when it is closed, also while the other side says
// nothing, which is what a model does while it thinks.
func TestADialedServiceIsLetGo(t *testing.T) {
	arrived, left := make(chan struct{}, 1), make(chan struct{}, 1)
	pair := newServicePair(t, func(conn *net.TCPConn) {
		_, _ = io.ReadFull(conn, make([]byte, 4))
		arrived <- struct{}{}
		// A server that has read its request looks at nothing else until it is done.
		for {
			_ = conn.SetReadDeadline(time.Now().Add(10 * time.Millisecond))
			if _, err := conn.Read(make([]byte, 1)); err != nil && !errors.Is(err, os.ErrDeadlineExceeded) {
				left <- struct{}{}
				return
			}
		}
	})
	conn, err := pair.alpha.Dial(context.Background(), "web", "api")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Write([]byte("ping")); err != nil {
		t.Fatal(err)
	}
	<-arrived
	_ = conn.Close()
	select {
	case <-left:
	case <-time.After(5 * time.Second):
		t.Error("the connection to the service stays")
	}
	pair.beta.admits = func(caller, _, _ string, _ int) error { return errors.New(caller + " may not") }
	if _, err := pair.alpha.Dial(context.Background(), "stranger", "api"); err == nil || !strings.Contains(err.Error(), "stranger may not") {
		t.Errorf("got %v", err)
	}
	if _, err := pair.alpha.Dial(context.Background(), "web", "nobody"); err == nil {
		t.Error("connected to nobody")
	}
}
