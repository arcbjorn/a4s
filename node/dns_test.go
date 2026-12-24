package node

import (
	"context"
	"net"
	"net/netip"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/arcbjorn/a4s/control"
)

func servedResolver(t *testing.T, records map[string][]control.ResolvedEndpoint) string {
	t.Helper()
	resolver := NewResolver("alpha")
	resolver.Apply(control.ServiceZone{Node: "alpha", Records: records})

	conn, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	resolver.conn = conn
	go func() { _ = resolver.serve(conn) }()
	t.Cleanup(func() { _ = resolver.Close() })
	return conn.LocalAddr().String()
}

// Go's own resolver parses the response, which is an independent check on the
// hand-written wire encoding rather than a test of my parser against itself.
func TestResolverAnswersRealDNSQuery(t *testing.T) {
	address := servedResolver(t, map[string][]control.ResolvedEndpoint{
		"api.a4s.internal": {
			{Address: "10.42.0.5", Port: 8000, Allocation: "api-0", Node: "alpha", Local: true},
		},
	})

	resolver := &net.Resolver{
		PreferGo: true,
		Dial: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var dialer net.Dialer
			return dialer.DialContext(ctx, "udp", address)
		},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	addresses, err := resolver.LookupHost(ctx, "api.a4s.internal")
	if err != nil {
		t.Fatalf("lookup: %v", err)
	}
	if len(addresses) != 1 || addresses[0] != "10.42.0.5" {
		t.Fatalf("resolved to %v, want the allocation address", addresses)
	}
}

func TestResolverReturnsEveryEndpoint(t *testing.T) {
	address := servedResolver(t, map[string][]control.ResolvedEndpoint{
		"api.a4s.internal": {
			{Address: "10.42.0.5", Port: 8000, Allocation: "api-0", Node: "alpha", Local: true},
			{Address: "10.42.0.6", Port: 8000, Allocation: "api-1", Node: "alpha", Local: true},
		},
	})

	resolver := &net.Resolver{
		PreferGo: true,
		Dial: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var dialer net.Dialer
			return dialer.DialContext(ctx, "udp", address)
		},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	addresses, err := resolver.LookupHost(ctx, "api.a4s.internal")
	if err != nil {
		t.Fatalf("lookup: %v", err)
	}
	if len(addresses) != 2 {
		t.Fatalf("resolved to %v, want both endpoints", addresses)
	}
}

// An unknown name must be an authoritative NXDOMAIN, not a hang or a forward.
func TestResolverReturnsNameErrorForUnknownService(t *testing.T) {
	address := servedResolver(t, map[string][]control.ResolvedEndpoint{})

	resolver := &net.Resolver{
		PreferGo: true,
		Dial: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var dialer net.Dialer
			return dialer.DialContext(ctx, "udp", address)
		},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if _, err := resolver.LookupHost(ctx, "ghost.a4s.internal"); err == nil {
		t.Fatal("expected an unknown service to fail resolution")
	}
}

// The resolver must refuse names outside its zone rather than forwarding them.
// A resolver that forwarded would turn a typo into a request to a stranger.
func TestResolverRefusesForeignNames(t *testing.T) {
	address := servedResolver(t, map[string][]control.ResolvedEndpoint{
		"api.a4s.internal": {
			{Address: "10.42.0.5", Port: 8000, Allocation: "api-0", Node: "alpha", Local: true},
		},
	})

	resolver := &net.Resolver{
		PreferGo: true,
		Dial: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var dialer net.Dialer
			return dialer.DialContext(ctx, "udp", address)
		},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if _, err := resolver.LookupHost(ctx, "example.com"); err == nil {
		t.Fatal("the resolver answered for a name outside its zone")
	}
}

func TestLookupResolvesBareAndQualifiedNames(t *testing.T) {
	resolver := NewResolver("alpha")
	resolver.Apply(control.ServiceZone{
		Node: "alpha",
		Records: map[string][]control.ResolvedEndpoint{
			"api.a4s.internal": {{Address: "10.42.0.5", Port: 8000, Allocation: "api-0", Local: true}},
		},
	})

	for _, name := range []string{"api", "api.a4s.internal", "API.a4s.internal."} {
		if len(resolver.Lookup(name)) == 0 {
			t.Fatalf("lookup %q did not resolve", name)
		}
	}
	if len(resolver.Lookup("example.com")) > 0 {
		t.Fatal("resolved a name outside the zone")
	}
}

// The port of another node's gateway cannot be put in an answer, and its address
// alone leads nowhere. A caller gets the address this node has for the service,
// and only while there is no copy beside it.
func TestLookupOfAServiceOnAnotherNode(t *testing.T) {
	remote := control.ResolvedEndpoint{Address: "100.64.0.2", Port: 7443, Allocation: "api-1", Node: "beta", ServicePort: 8000}
	local := control.ResolvedEndpoint{Address: "10.42.0.5", Port: 8000, Allocation: "api-0", Node: "alpha", Local: true}
	resolver := NewResolver("alpha")
	expect := func(want ...string) {
		t.Helper()
		if got := resolver.Lookup("api"); !slices.Equal(got, want) {
			t.Fatalf("resolved to %v, want %v", got, want)
		}
	}
	resolver.Apply(control.ServiceZone{Node: "alpha", Records: map[string][]control.ResolvedEndpoint{"api.a4s.internal": {remote}}})
	expect()
	resolver.Services = func(string) (netip.AddrPort, bool) { return netip.MustParseAddrPort("10.43.0.1:8000"), true }
	expect("10.43.0.1")
	resolver.Apply(control.ServiceZone{Node: "alpha", Records: map[string][]control.ResolvedEndpoint{"api.a4s.internal": {local, remote}}})
	expect("10.42.0.5")
}

// Applying a zone replaces rather than merges, so a name the control plane
// stopped publishing cannot survive in the resolver.
func TestApplyReplacesTheZone(t *testing.T) {
	resolver := NewResolver("alpha")
	resolver.Apply(control.ServiceZone{
		Node: "alpha",
		Records: map[string][]control.ResolvedEndpoint{
			"old.a4s.internal": {{Address: "10.42.0.5", Port: 8000, Local: true}},
		},
	})
	resolver.Apply(control.ServiceZone{
		Node: "alpha",
		Records: map[string][]control.ResolvedEndpoint{
			"new.a4s.internal": {{Address: "10.42.0.6", Port: 8000, Local: true}},
		},
	})

	if len(resolver.Lookup("old")) > 0 {
		t.Fatal("a withdrawn name survived a zone replacement")
	}
	if len(resolver.Lookup("new")) == 0 {
		t.Fatal("the replacement zone was not applied")
	}
}

func TestResolverTruncatesOnlyBetweenRecords(t *testing.T) {
	resolver := NewResolver("alpha")
	const name = "api.a4s.internal"
	query := buildQuery(t, name, 1)
	capacity := (maxDNSMessage - len(query)) / 16
	for _, extra := range []int{0, 1, 1000} {
		endpoints := make([]control.ResolvedEndpoint, capacity+extra)
		for index := range endpoints {
			endpoints[index].Address, endpoints[index].Local = "10.0.0.1", true
		}
		endpoints = append(endpoints, control.ResolvedEndpoint{Address: "::1", Local: true})
		resolver.Apply(control.ServiceZone{Records: map[string][]control.ResolvedEndpoint{name: endpoints}})
		response, err := resolver.answer(query)
		if err != nil {
			t.Fatal(err)
		}
		if answerCount(response) != capacity || len(response) != len(query)+16*capacity {
			t.Fatalf("got %d answers in %d bytes", answerCount(response), len(response))
		}
		if truncated := response[2]&0x02 != 0; truncated != (extra > 0) {
			t.Fatalf("TC=%v with %d addresses beyond capacity", truncated, extra)
		}
	}
	query = append(query, make([]byte, maxDNSMessage-len(query))...)
	if _, err := resolver.answer(query); err != nil {
		t.Fatalf("exact fit: %v", err)
	}
	if _, err := resolver.answer(append(query, 0)); err == nil {
		t.Fatal("accepted oversized datagram")
	}
}

// A malformed query must be dropped rather than crashing the resolver.
func TestMalformedQueryIsRefused(t *testing.T) {
	resolver := NewResolver("alpha")
	for _, query := range [][]byte{
		{}, {0x00}, make([]byte, 11),
		// Claims two questions.
		{0, 1, 0, 0, 0, 2, 0, 0, 0, 0, 0, 0},
		// Label length runs past the message.
		{0, 1, 0, 0, 0, 1, 0, 0, 0, 0, 0, 0, 0x40, 'a'},
	} {
		if _, err := resolver.answer(query); err == nil {
			t.Fatalf("malformed query %v was accepted", query)
		}
	}
}

// A compression pointer in the question section is malformed and must not be
// followed, since following one is how a parser gets driven into a loop.
func TestCompressedQuestionIsRefused(t *testing.T) {
	resolver := NewResolver("alpha")
	query := []byte{0, 1, 0, 0, 0, 1, 0, 0, 0, 0, 0, 0, 0xC0, 0x0C}
	if _, err := resolver.answer(query); err == nil {
		t.Fatal("a compressed question was accepted")
	}
}

// Only A queries are answered; anything else gets a name error rather than a
// malformed record.
func TestNonAddressQueryIsNotAnswered(t *testing.T) {
	resolver := NewResolver("alpha")
	resolver.Apply(control.ServiceZone{
		Node: "alpha",
		Records: map[string][]control.ResolvedEndpoint{
			"api.a4s.internal": {{Address: "10.42.0.5", Port: 8000, Local: true}},
		},
	})
	// A TXT query (type 16) for a name that does exist.
	query := buildQuery(t, "api.a4s.internal", 16)
	response, err := resolver.answer(query)
	if err != nil {
		t.Fatal(err)
	}
	if answerCount(response) != 0 {
		t.Fatal("a non-address query was answered with records")
	}
}

// buildQuery encodes a minimal DNS question.
// The response code decides what the caller's libc does next, so each case has
// exactly one right answer.
func TestResponseCodes(t *testing.T) {
	resolver := NewResolver("alpha")
	resolver.Apply(control.ServiceZone{Node: "alpha", Records: map[string][]control.ResolvedEndpoint{
		"api.a4s.internal":  {{Address: "10.42.0.5", Port: 8000, Allocation: "api-0", Local: true}},
		"down.a4s.internal": {},
	}})
	const a, aaaa = 1, 28
	for _, test := range []struct {
		name          string
		qtype         byte
		code, answers int
		authoritative bool
	}{
		{"api.a4s.internal", a, 0, 1, true},
		// musl discards the A answer when the AAAA answer is a name error.
		{"api.a4s.internal", aaaa, 0, 0, true},
		{"ghost.a4s.internal", a, 3, 0, true},
		{"ghost.a4s.internal", aaaa, 3, 0, true},
		{"down.a4s.internal", a, 3, 0, true},
		{"a.b.a4s.internal", a, 3, 0, true},
		{"a4s.internal", a, 3, 0, true},
		// Refused, so libc asks the next server in resolv.conf.
		{"example.com", a, 5, 0, false},
		{"api.a4s.internal.example.com", a, 5, 0, false},
		{"nota4s.internal", a, 5, 0, false},
	} {
		response, err := resolver.answer(buildQuery(t, test.name, test.qtype))
		if err != nil {
			t.Fatalf("%s: %v", test.name, err)
		}
		if code := int(response[3] & 0x0f); code != test.code {
			t.Errorf("%s type %d: code %d, want %d", test.name, test.qtype, code, test.code)
		}
		if got := answerCount(response); got != test.answers {
			t.Errorf("%s type %d: %d answers, want %d", test.name, test.qtype, got, test.answers)
		}
		if got := response[2]&0x04 != 0; got != test.authoritative {
			t.Errorf("%s: authoritative %t, want %t", test.name, got, test.authoritative)
		}
	}
}

func buildQuery(t *testing.T, name string, qtype byte) []byte {
	t.Helper()
	query := []byte{0xAB, 0xCD, 0x01, 0x00, 0, 1, 0, 0, 0, 0, 0, 0}
	for _, label := range strings.Split(name, ".") {
		query = append(query, byte(len(label)))
		query = append(query, label...)
	}
	query = append(query, 0, 0, qtype, 0, 1)
	return query
}

func answerCount(response []byte) int {
	if len(response) < 8 {
		return 0
	}
	return int(response[6])<<8 | int(response[7])
}

// rawQuery builds a DNS message for name with the given header flags.
func rawQuery(name string, flags uint16) []byte {
	message := []byte{0x12, 0x34, byte(flags >> 8), byte(flags), 0, 1, 0, 0, 0, 0, 0, 0}
	for _, label := range strings.Split(name, ".") {
		message = append(message, byte(len(label)))
		message = append(message, label...)
	}
	return append(message, 0, 0, 1, 0, 1)
}

// A response must never be answered, or two resolvers bounce datagrams
// between each other indefinitely from one spoofed packet.
func TestResolverDoesNotAnswerResponses(t *testing.T) {
	resolver := NewResolver("alpha")
	resolver.Apply(control.ServiceZone{Node: "alpha", Records: map[string][]control.ResolvedEndpoint{
		control.ServiceName("web"): {{Address: "10.42.0.2", Port: 80}},
	}})
	if _, err := resolver.answer(rawQuery("web.a4s.internal", 0x8100)); err == nil {
		t.Fatal("a message with the response bit set was answered")
	}
	if _, err := resolver.answer(rawQuery("web.a4s.internal", 0x2100)); err == nil {
		t.Fatal("an update (opcode 5) was answered")
	}
	if _, err := resolver.answer(rawQuery("web.a4s.internal", 0x0100)); err != nil {
		t.Fatalf("a standard query was refused: %v", err)
	}
}

func TestTwoResolversDoNotLoop(t *testing.T) {
	rawA, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	rawB, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	a := &countingConn{PacketConn: rawA}
	b := &countingConn{PacketConn: rawB}
	go func() { _ = NewResolver("alpha").serve(a) }()
	go func() { _ = NewResolver("beta").serve(b) }()
	defer a.Close()
	defer b.Close()
	// A query that appears to come from resolver B reaches resolver A; A's
	// answer goes to B, which must drop it rather than answer the answer.
	if _, err := rawB.WriteTo(rawQuery("web.a4s.internal", 0x0100), rawA.LocalAddr()); err != nil {
		t.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond)
	if total := a.reads.Load() + b.reads.Load(); total > 4 {
		t.Fatalf("one packet produced %d datagrams between two resolvers", total)
	}
}

type countingConn struct {
	net.PacketConn
	reads atomic.Int64
}

func (c *countingConn) ReadFrom(buffer []byte) (int, net.Addr, error) {
	read, from, err := c.PacketConn.ReadFrom(buffer)
	if err == nil {
		c.reads.Add(1)
	}
	return read, from, err
}
