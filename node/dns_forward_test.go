package node

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/arcbjorn/a4s/control"
)

// upstream is a name server of the host, as far as a resolver can tell. Its reply says what
// is sent for a query, in how many messages and over what.
type upstream struct {
	address netip.AddrPort
	mu      sync.Mutex
	asked   []string
	ids     [][2]byte
}

func newUpstream(t *testing.T, reply func(network string, query []byte) [][]byte) *upstream {
	t.Helper()
	u := &upstream{}
	var conn net.PacketConn
	var listener net.Listener
	// The same port for both, which somebody else may have in between.
	for attempt := 0; ; attempt++ {
		var err error
		if conn, err = net.ListenPacket("udp", "127.0.0.1:0"); err != nil {
			t.Fatal(err)
		}
		if listener, err = net.Listen("tcp", conn.LocalAddr().String()); err == nil {
			break
		}
		conn.Close()
		if attempt > 20 {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() { conn.Close(); listener.Close() })
	u.address = netip.MustParseAddrPort(conn.LocalAddr().String())
	note := func(network string, query []byte) [][]byte {
		_, _, name, _, err := parseQuestion(query)
		if err != nil {
			t.Errorf("a name server was sent something else: %v", err)
			return nil
		}
		u.mu.Lock()
		u.asked = append(u.asked, network+" "+name)
		u.ids = append(u.ids, [2]byte(query))
		u.mu.Unlock()
		return reply(network, query)
	}
	go func() {
		buffer := make([]byte, 65535)
		for {
			n, from, err := conn.ReadFrom(buffer)
			if err != nil {
				return
			}
			for _, message := range note("udp", bytes.Clone(buffer[:n])) {
				_, _ = conn.WriteTo(message, from)
			}
		}
	}()
	go func() {
		for {
			stream, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				defer stream.Close()
				for {
					query, err := readDNSFrame(stream)
					if err != nil {
						return
					}
					for _, message := range note("tcp", query) {
						_ = writeDNSFrame(stream, message)
					}
				}
			}()
		}
	}()
	return u
}

func (u *upstream) names() []string {
	u.mu.Lock()
	defer u.mu.Unlock()
	return slices.Clone(u.asked)
}

// reply builds an answer with a code and as many addresses as asked for.
func replyTo(query []byte, code byte, addresses int) []byte {
	_, question, _, qtype, _ := parseQuestion(query)
	message := []byte{query[0], query[1], 0x81, 0x80 | code, 0, 1, 0, 0, 0, 0, 0, 0}
	message = append(message, question...)
	if qtype != 1 {
		return message
	}
	for i := range addresses {
		message = append(message, 0xC0, 0x0C, 0, 1, 0, 1, 0, 0, 0, 60, 0, 4, 203, 0, byte(i>>8), byte(i))
	}
	binary.BigEndian.PutUint16(message[6:], uint16(addresses))
	return message
}

func says(code byte, addresses int) func(string, []byte) [][]byte {
	return func(_ string, query []byte) [][]byte { return [][]byte{replyTo(query, code, addresses)} }
}

func silent(string, []byte) [][]byte { return nil }

// forwarding starts a resolver that knows api.a4s.internal and passes the rest on.
func forwarding(t *testing.T, logs *bytes.Buffer, upstreams ...netip.AddrPort) (*Resolver, *net.Resolver) {
	t.Helper()
	resolver := NewResolver("alpha")
	resolver.Upstreams = upstreams
	resolver.Clients = netip.MustParsePrefix("10.42.0.0/24")
	if logs != nil {
		resolver.Logger = slog.New(slog.NewTextHandler(logs, nil))
	}
	if err := resolver.Apply(control.ServiceZone{Node: "alpha", Records: map[string][]control.ResolvedEndpoint{
		"api.a4s.internal": {{Address: "10.42.0.5", Port: 8000, Allocation: "api-0", Node: "alpha", Local: true}},
	}}); err != nil {
		t.Fatal(err)
	}
	ended := make(chan error, 1)
	go func() { ended <- resolver.ListenAndServe("127.0.0.1:0") }()
	t.Cleanup(func() {
		_ = resolver.Close()
		if err := <-ended; err != nil {
			t.Errorf("a resolver that was closed says %v", err)
		}
	})
	var address string
	for address == "" {
		resolver.mu.RLock()
		if resolver.conn != nil {
			address = resolver.conn.LocalAddr().String()
		}
		resolver.mu.RUnlock()
		time.Sleep(time.Millisecond)
	}
	// Go's own client is an independent check of what is sent.
	return resolver, &net.Resolver{PreferGo: true, Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
		var dialer net.Dialer
		return dialer.DialContext(ctx, network, address)
	}}
}

func lookup(t *testing.T, client *net.Resolver, name string) ([]string, time.Duration, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	begun := time.Now()
	addresses, err := client.LookupHost(ctx, name+".")
	return addresses, time.Since(begun), err
}

func TestNamesOutsideArePassedOn(t *testing.T) {
	host := newUpstream(t, func(_ string, query []byte) [][]byte {
		if _, _, name, _, _ := parseQuestion(query); name == "gone.example" {
			return [][]byte{replyTo(query, 3, 0)}
		}
		return [][]byte{replyTo(query, 0, 2)}
	})
	_, client := forwarding(t, nil, host.address)
	if got, _, err := lookup(t, client, "example.com"); err != nil || !slices.Equal(got, []string{"203.0.0.0", "203.0.0.1"}) {
		t.Errorf("example.com: %q, %v", got, err)
	}
	var missing *net.DNSError
	if _, _, err := lookup(t, client, "gone.example"); !errors.As(err, &missing) || !missing.IsNotFound {
		t.Errorf("a name that does not exist: %v", err)
	}
	if got, _, err := lookup(t, client, "api.a4s.internal"); err != nil || !slices.Equal(got, []string{"10.42.0.5"}) {
		t.Errorf("a service: %q, %v", got, err)
	}
	// A typo stays here, whatever it looks like.
	for _, name := range []string{"apy.a4s.internal", "API2.A4S.Internal", "a.b.a4s.internal", "a4s.internal", "db"} {
		if _, _, err := lookup(t, client, name); !errors.As(err, &missing) || !missing.IsNotFound {
			t.Errorf("%s: %v", name, err)
		}
	}
	for _, name := range host.names() {
		if name != "udp example.com" && name != "udp gone.example" {
			t.Errorf("the host's name server was asked %q", name)
		}
	}
}

// One that is down costs a wait once.
func TestSlowNameServerIsPassedBy(t *testing.T) {
	t.Parallel() // it waits, and nothing else has to
	down, up := newUpstream(t, silent), newUpstream(t, says(0, 1))
	_, client := forwarding(t, nil, down.address, up.address)
	if _, took, err := lookup(t, client, "example.com"); err != nil || took < dnsPatience/2 || took > dnsPatience+2*time.Second {
		t.Errorf("the first time: %s, %v", took, err)
	}
	before := len(down.names())
	if _, took, err := lookup(t, client, "example.org"); err != nil || took > dnsPatience/2 {
		t.Errorf("the second time: %s, %v", took, err)
	}
	if after := len(down.names()); after != before {
		t.Errorf("the one that is down was asked first again")
	}
}

// One that cannot look a name up is not the last word while another can.
func TestNameServerThatDeclinesIsPassedBy(t *testing.T) {
	for _, code := range []byte{2, 5} {
		declines, helps := newUpstream(t, says(code, 0)), newUpstream(t, says(0, 1))
		_, client := forwarding(t, nil, declines.address, helps.address)
		if got, took, err := lookup(t, client, "example.com"); err != nil || len(got) != 1 || took > dnsPatience/2 {
			t.Errorf("code %d: %q after %s, %v", code, got, took, err)
		}
	}
	// "No such name" is an answer, and nobody else is asked.
	knows, other := newUpstream(t, says(3, 0)), newUpstream(t, says(0, 1))
	resolver, _ := forwarding(t, nil, knows.address, other.address)
	if answer := resolver.passOn("udp", buildQuery(t, "example.com", 1), netip.Addr{}); answer[3]&0x0f != 3 || len(other.names()) != 0 {
		t.Errorf("no such name: %v, and the other was asked %q", answer, other.names())
	}
	// If all decline, the client hears that and does not wait.
	declines := newUpstream(t, says(2, 0))
	resolver, _ = forwarding(t, nil, declines.address, declines.address)
	begun := time.Now()
	if answer := resolver.passOn("udp", buildQuery(t, "example.com", 1), netip.Addr{}); answer[3]&0x0f != 2 || time.Since(begun) > dnsPatience/2 {
		t.Errorf("all declined: %v after %s", answer, time.Since(begun))
	}
	if asked := len(declines.names()); asked != 2 {
		t.Errorf("two servers that decline were asked %d times", asked)
	}
}

func TestLostQuestionIsRepeated(t *testing.T) {
	t.Parallel() // it waits, and nothing else has to
	var once sync.Once
	host := newUpstream(t, func(_ string, query []byte) (replies [][]byte) {
		replies = [][]byte{replyTo(query, 0, 1)}
		once.Do(func() { replies = nil })
		return replies
	})
	resolver, _ := forwarding(t, nil, host.address)
	begun := time.Now()
	if answer := resolver.passOn("udp", buildQuery(t, "example.com", 1), netip.Addr{}); answerCount(answer) != 1 || time.Since(begun) > dnsPatience+time.Second {
		t.Errorf("%d answers after %s", answerCount(answer), time.Since(begun))
	}
}

func TestOutageOfTheNameServersIsSaid(t *testing.T) {
	unused, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	gone := netip.MustParseAddrPort(unused.LocalAddr().String())
	unused.Close()
	var logs bytes.Buffer
	resolver, client := forwarding(t, &logs, gone)
	query := buildQuery(t, "example.com", 28)
	for range 2 {
		answer := resolver.passOn("udp", query, netip.Addr{})
		// The client must not take it for "no such name".
		if len(answer) != len(query) || !bytes.Equal(answer[:2], query[:2]) || answer[2]&0x80 == 0 || answer[3]&0x0f != 2 || !bytes.Equal(answer[12:], query[12:]) {
			t.Fatalf("answer %v to %v", answer, query)
		}
	}
	if count := strings.Count(logs.String(), "no name server answers"); count != 1 || strings.Contains(logs.String(), "example.com") {
		t.Errorf("it is said %d times:\n%s", count, logs.String())
	}
	if got, _, err := lookup(t, client, "api.a4s.internal"); err != nil || len(got) != 1 {
		t.Errorf("services have no part in it: %q, %v", got, err)
	}
}

// An answer that does not fit a datagram is fetched over TCP, all the way.
func TestLongAnswersComeOverTCP(t *testing.T) {
	const many = 200
	host := newUpstream(t, func(network string, query []byte) [][]byte {
		if _, _, name, _, _ := parseQuestion(query); network == "udp" && name == "huge.example" {
			return [][]byte{replyTo(query, 0, 2*many)}
		}
		if network == "udp" {
			cut := replyTo(query, 0, 0)
			cut[2] |= 0x02
			return [][]byte{cut}
		}
		return [][]byte{replyTo(query, 0, many)}
	})
	resolver, client := forwarding(t, nil, host.address)
	// What is cut must not promise records that are not there.
	query := buildQuery(t, "huge.example", 1)
	if cut := resolver.passOn("udp", query, netip.Addr{}); len(cut) != len(query) || cut[2]&0x02 == 0 || answerCount(cut) != 0 {
		t.Errorf("a cut answer of %d bytes, flags %x, %d records", len(cut), cut[2:4], answerCount(cut))
	}
	// The second one comes in a datagram that is longer than what this node takes.
	for _, name := range []string{"big.example", "huge.example"} {
		if got, _, err := lookup(t, client, name); err != nil || len(got) != many {
			t.Errorf("%s: %d addresses, %v", name, len(got), err)
		}
	}
	if !slices.Contains(host.names(), "tcp big.example") {
		t.Errorf("the host's name server was asked %q", host.names())
	}
	overTCP := &net.Resolver{PreferGo: true, Dial: func(ctx context.Context, _, address string) (net.Conn, error) {
		return client.Dial(ctx, "tcp", address)
	}}
	if got, _, err := lookup(t, overTCP, "api.a4s.internal"); err != nil || !slices.Equal(got, []string{"10.42.0.5"}) {
		t.Errorf("a service over TCP: %q, %v", got, err)
	}
}

// Only an answer to the question is taken, and the client's id is told to nobody.
func TestForeignAnswersAreIgnored(t *testing.T) {
	host := newUpstream(t, func(_ string, query []byte) [][]byte {
		// The wrong ones have three addresses.
		id, name, kind, asks := replyTo(query, 0, 3), replyTo(query, 0, 3), replyTo(query, 0, 3), replyTo(query, 0, 3)
		id[1]++
		name[13]++
		kind[len(query)-3]++
		asks[2] &^= 0x80
		return [][]byte{{1}, id, name, kind, asks, query, replyTo(query, 0, 1)}
	})
	resolver, _ := forwarding(t, nil, host.address)
	for i := range 3 {
		query := buildQuery(t, "example.com", 1)
		query[0], query[1] = 7, byte(i)
		answer := resolver.passOn("udp", query, netip.Addr{})
		if answerCount(answer) != 1 || !bytes.Equal(answer[:2], query[:2]) {
			t.Errorf("answer %v to %v", answer, query)
		}
	}
	host.mu.Lock()
	defer host.mu.Unlock()
	if slices.Equal(host.ids[:3], [][2]byte{{7, 0}, {7, 1}, {7, 2}}) {
		t.Error("the ids of the client were used outside")
	}
}

func TestOnlyContainersMayAskForOutsideNames(t *testing.T) {
	resolver := NewResolver("alpha")
	resolver.Clients = netip.MustParsePrefix("10.42.0.0/24")
	question := buildQuery(t, "example.com", 1)
	passes := func(client netip.Addr) bool { return resolver.passes(question, client) == LookupAll }
	if passes(netip.MustParseAddr("10.42.0.7")) {
		t.Error("nothing is passed on without a name server")
	}
	resolver.Upstreams = []netip.AddrPort{netip.MustParseAddrPort("192.0.2.1:53")}
	for address, want := range map[string]bool{
		"10.42.0.7": true, "::ffff:10.42.0.7": true, "10.42.0.1": true, "127.0.0.1": true, "::1": true,
		"10.42.1.7": false, "203.0.113.9": false, "2001:db8::7": false,
	} {
		if got := passes(netip.MustParseAddr(address)); got != want {
			t.Errorf("%s: %t, want %t", address, got, want)
		}
	}
	if passes(netip.Addr{}) {
		t.Error("nobody in particular may ask")
	}
	locked := netip.MustParseAddr("10.42.0.7")
	resolver.Outside = func(client netip.Addr, _ string) Verdict {
		if client == locked {
			return LookupNothing
		}
		return LookupAll
	}
	if passes(locked) || !passes(netip.MustParseAddr("10.42.0.8")) || !passes(netip.MustParseAddr("127.0.0.1")) {
		t.Error("who may ask is not up to the network policy")
	}
	// What each of them hears, in the last four bits of the flags.
	for _, each := range []struct {
		client, name string
		passed       bool
		code         byte
	}{
		{"10.42.0.7", "example.com", false, 3}, {"::ffff:10.42.0.7", "example.com", false, 3}, {"10.42.0.8", "example.com", true, 5},
		{"203.0.113.9", "example.com", false, 5}, {"10.42.0.7", "nobody.a4s.internal", false, 3},
	} {
		response, err := resolver.answer(buildQuery(t, each.name, 1))
		if err != nil {
			t.Fatal(err)
		}
		if passed := resolver.beyond(response, netip.MustParseAddr(each.client)); passed != each.passed || response[3]&0x0f != each.code {
			t.Errorf("%s asks for %s: passed on %t, code %d", each.client, each.name, passed, response[3]&0x0f)
		}
	}
}

func TestOneContainerDoesNotKeepOthersFromAsking(t *testing.T) {
	var i intake
	loud, quiet := netip.MustParseAddr("10.42.0.7"), netip.MustParseAddr("10.42.0.8")
	for n := range maxDNSForwardsPerClient {
		if !i.enter(loud) {
			t.Fatalf("refused after %d", n)
		}
	}
	if i.enter(loud) || !i.enter(quiet) {
		t.Error("the loud one gets more, or the quiet one nothing")
	}
	i.leave(quiet)
	i.leave(loud)
	if !i.enter(loud) {
		t.Error("what has ended still counts")
	}
	for n := byte(0); i.total < maxDNSForwards; n++ {
		if other := netip.AddrFrom4([4]byte{10, 43, 0, n}); !i.enter(other) {
			t.Fatalf("refused at %d", i.total)
		}
	}
	if i.enter(quiet) {
		t.Error("there is no limit for all together")
	}
	if len(i.by) == 0 || i.by[quiet] != 0 {
		t.Errorf("counts are %v", i.by)
	}
}

// Many lookups at once, as an app makes them when it starts, with service names between.
func TestManyLookupsAtOnce(t *testing.T) {
	host := newUpstream(t, func(_ string, query []byte) [][]byte {
		time.Sleep(time.Millisecond)
		return [][]byte{replyTo(query, 0, 1)}
	})
	_, client := forwarding(t, nil, host.address)
	var group sync.WaitGroup
	for i := range 60 {
		group.Go(func() {
			name, want := fmt.Sprintf("n%d.example", i), "203.0.0.0"
			if i%2 == 0 {
				name, want = "api.a4s.internal", "10.42.0.5"
			}
			if got, _, err := lookup(t, client, name); err != nil || !slices.Equal(got, []string{want}) {
				t.Errorf("%s: %q, %v", name, got, err)
			}
		})
	}
	group.Wait()
}
