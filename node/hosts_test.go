package node

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"net/netip"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/arcbjorn/a4s/control"
)

func hostPolicy(egress ...control.Opening) *control.CompiledPolicy {
	return &control.CompiledPolicy{Format: control.PolicyFormat, Node: "alpha",
		Workloads: []control.WorkloadRules{{Workload: "agent", Egress: egress}}}
}

func addrs(list ...string) []netip.Addr {
	var addresses []netip.Addr
	for _, each := range list {
		addresses = append(addresses, netip.MustParseAddr(each))
	}
	return addresses
}

// A name in the policy opens the addresses that it leads to, for whoever asked, on the port of
// the rule, and nothing else.
func TestAHostInThePolicyOpensItsAddresses(t *testing.T) {
	directory := t.TempDir()
	config := FirewallConfig{
		StatePath: filepath.Join(directory, "policy.json"), HostsPath: filepath.Join(directory, "hosts.json"),
		OwnResolver: "10.42.0.1", Resolvers: []string{"10.42.0.1", "9.9.9.9"},
	}
	f := newFilterFixture(t, config)
	f.allocations = []FilteredAllocation{
		{ID: "agent-0", Workload: "agent", Address: "10.42.0.5", Namespace: "/ns/agent-0"},
		{ID: "agent-1", Workload: "agent", Address: "10.42.0.6", Namespace: "/ns/agent-1"},
	}
	ctx, agent := context.Background(), netip.MustParseAddr("10.42.0.5")
	policy := hostPolicy(control.Opening{Host: "api.github.com", Port: 443}, control.Opening{Host: "*.example.com", Port: 8443})
	if _, err := f.Execute(ctx, applyAction(policy)); err != nil {
		t.Fatal(err)
	}
	rules := f.scripts["/ns/agent-0"]
	for _, want := range []string{
		"type ipv4_addr . inet_service; flags timeout;", "ip daddr . tcp dport @hosts ct mark set 0x", "ct state established ct mark 0x",
		"ip daddr { 10.42.0.1 } udp dport 53 accept", "flush set inet a4s hosts\n",
	} {
		if !strings.Contains(rules, want) {
			t.Errorf("missing %q in\n%s", want, rules)
		}
	}
	if strings.Contains(rules, "add element") || strings.Contains(rules, "9.9.9.9") {
		t.Errorf("open before anybody asked:\n%s", rules)
	}

	for name, want := range map[string]Verdict{
		"api.github.com": LookupAddresses, "API.GitHub.com.": LookupAddresses, "a.b.example.com": LookupAddresses,
		"github.com": LookupNothing, "example.com": LookupNothing, "notexample.com": LookupNothing, "api.github.com.evil.test": LookupNothing,
	} {
		if got := f.Asks(agent, name); got != want {
			t.Errorf("%s: %d, want %d", name, got, want)
		}
	}

	learn := func(name string, addresses ...string) {
		t.Helper()
		if err := f.Learn(ctx, agent, name, addrs(addresses...)); err != nil {
			t.Fatal(err)
		}
	}
	learn("api.github.com", "140.82.121.6")
	if got := f.scripts["/ns/agent-0"]; !strings.Contains(got, "add element inet a4s hosts { 140.82.121.6 . 443 timeout 7") {
		t.Errorf("not open:\n%s", got)
	}
	if strings.Contains(f.scripts["/ns/agent-1"], "140.82.121.6") {
		t.Error("open for a replica that did not ask")
	}
	learn("www.example.com", "93.184.215.14")
	if got := f.scripts["/ns/agent-0"]; !strings.Contains(got, "140.82.121.6 . 443") || !strings.Contains(got, "93.184.215.14 . 8443") || strings.Contains(got, "93.184.215.14 . 443") {
		t.Errorf("after a second name:\n%s", got)
	}

	// Nothing new, so there is nothing to do.
	writes := f.writes
	learn("api.github.com", "140.82.121.6")
	// A name that is not in the policy, and names that lead to the inside.
	learn("evil.test", "203.0.113.5")
	learn("api.github.com", "169.254.169.254", "10.0.0.1", "100.64.0.1", "127.0.0.1", "2001:db8::1")
	if f.writes != writes {
		t.Errorf("wrote rules for nothing:\n%s", f.scripts["/ns/agent-0"])
	}

	// A change that fails is made with the next lookup, and not taken for made.
	f.fail["/ns/agent-0"] = errors.New("nft is busy")
	if err := f.Learn(ctx, agent, "api.github.com", addrs("140.82.121.7")); err == nil {
		t.Error("a failure is not told")
	}
	delete(f.fail, "/ns/agent-0")
	learn("api.github.com", "140.82.121.7")
	if got := f.scripts["/ns/agent-0"]; !strings.Contains(got, "140.82.121.7 . 443") || !strings.Contains(got, "140.82.121.6 . 443") {
		t.Errorf("after a failure:\n%s", got)
	}

	// The node agent starts again. The workload has its answer from before and does not ask.
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	allocations := f.allocations
	f = newFilterFixture(t, config)
	f.allocations = allocations
	if err := f.Restore("alpha"); err != nil {
		t.Fatal(err)
	}
	if err := f.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	if got := f.scripts["/ns/agent-0"]; !strings.Contains(got, "140.82.121.6 . 443") {
		t.Errorf("after a restart:\n%s", got)
	}
	writes = f.writes
	if err := f.Sync(ctx); err != nil || f.writes != writes {
		t.Errorf("rules are written again and again: %v", err)
	}

	// The rule goes, and the way with it. Connections from before have another mark.
	before := markIn(f.scripts["/ns/agent-0"])
	if _, err := f.Execute(ctx, applyAction(hostPolicy(control.Opening{Host: "*.example.com", Port: 8443}))); err != nil {
		t.Fatal(err)
	}
	if got := f.scripts["/ns/agent-0"]; strings.Contains(got, "140.82.121.6") || !strings.Contains(got, "93.184.215.14 . 8443") || markIn(got) == before {
		t.Errorf("after the rule is gone:\n%s", got)
	}
	f.allocations = f.allocations[1:]
	if err := f.Sync(ctx); err != nil || len(f.learned) != 0 {
		t.Errorf("addresses of a replica that is gone stay: %v %v", f.learned, err)
	}
}

// Whoever asks for one new name after the other waits for itself. What others have open already
// does not wait at all.
func TestLookupsOfOneReplicaDoNotDelayOthers(t *testing.T) {
	f := newFilterFixture(t, FirewallConfig{OwnResolver: "10.42.0.1"})
	f.allocations = []FilteredAllocation{
		{ID: "agent-0", Workload: "agent", Address: "10.42.0.5", Namespace: "/ns/agent-0"},
		{ID: "agent-1", Workload: "agent", Address: "10.42.0.6", Namespace: "/ns/agent-1"},
	}
	ctx := context.Background()
	if _, err := f.Execute(ctx, applyAction(hostPolicy(control.Opening{Host: "*.example.com", Port: 443}))); err != nil {
		t.Fatal(err)
	}
	loud, quiet := netip.MustParseAddr("10.42.0.5"), netip.MustParseAddr("10.42.0.6")
	if err := f.Learn(ctx, quiet, "www.example.com", addrs("93.184.215.14")); err != nil {
		t.Fatal(err)
	}
	enter, blocked, proceed := f.enter, make(chan struct{}, 100), make(chan struct{})
	f.enter = func(namespace string, run func() error) error {
		blocked <- struct{}{}
		<-proceed
		return enter(namespace, run)
	}
	var wait sync.WaitGroup
	for i := range 20 {
		wait.Add(1)
		go func() {
			defer wait.Done()
			_ = f.Learn(ctx, loud, fmt.Sprintf("n%d.example.com", i), addrs("93.184.215.15"))
		}()
	}
	<-blocked
	done := make(chan error, 1)
	go func() { done <- f.Learn(ctx, quiet, "www.example.com", addrs("93.184.215.14")) }()
	select {
	case err := <-done:
		if err != nil {
			t.Error(err)
		}
	case <-time.After(5 * time.Second):
		t.Error("a name that is open waits for those of others")
	}
	// One that gives up does so in time.
	short, cancel := context.WithTimeout(ctx, 20*time.Millisecond)
	defer cancel()
	if err := f.Learn(short, loud, "late.example.com", addrs("93.184.215.16")); err == nil {
		t.Error("a lookup without time left is a success")
	}
	close(proceed)
	wait.Wait()
}

func markIn(script string) string {
	_, rest, _ := strings.Cut(script, "ct mark set ")
	mark, _, _ := strings.Cut(rest, " ")
	return mark
}

// Together with a range, a workload may look up every name, and still only through this node.
func TestAHostBesideARange(t *testing.T) {
	f := newFilterFixture(t, FirewallConfig{OwnResolver: "10.42.0.1", Resolvers: []string{"10.42.0.1", "9.9.9.9"}})
	f.allocations = []FilteredAllocation{{ID: "agent-0", Workload: "agent", Address: "10.42.0.5", Namespace: "/ns/agent-0"}}
	policy := hostPolicy(control.Opening{Host: "api.github.com", Port: 443}, control.Opening{CIDR: "192.0.2.0/24", Port: 25})
	if _, err := f.Execute(context.Background(), applyAction(policy)); err != nil {
		t.Fatal(err)
	}
	if got := f.scripts["/ns/agent-0"]; strings.Contains(got, "9.9.9.9") || !strings.Contains(got, "192.0.2.0/24") {
		t.Errorf("rules:\n%s", got)
	}
	if got := f.Asks(netip.MustParseAddr("10.42.0.5"), "anything.test"); got != LookupAll {
		t.Errorf("verdict %d", got)
	}
}

// Without the DNS server of the node nobody would ever see an answer. The workload is not
// started, instead of finding every host closed.
func TestAHostNeedsTheNameServerOfTheNode(t *testing.T) {
	f := newFilterFixture(t, FirewallConfig{Resolvers: []string{"9.9.9.9"}})
	f.allocations = []FilteredAllocation{{ID: "agent-0", Workload: "agent", Address: "10.42.0.5", Namespace: "/ns/agent-0"}}
	if _, err := f.Execute(context.Background(), applyAction(hostPolicy(control.Opening{Host: "api.github.com", Port: 443}))); err == nil || !strings.Contains(err.Error(), "--dns") {
		t.Errorf("got %v", err)
	}
}

// Only a workload with models may reach the gateway, on its port alone.
func TestTheWayToTheModelGateway(t *testing.T) {
	f := newFilterFixture(t, FirewallConfig{Models: netip.MustParseAddrPort("10.42.0.1:7470")})
	f.allocations = []FilteredAllocation{
		{ID: "agent-0", Workload: "agent", Address: "10.42.0.5", Namespace: "/ns/agent-0", Models: true},
		{ID: "web-0", Workload: "web", Address: "10.42.0.6", Namespace: "/ns/web-0"},
	}
	policy := hostPolicy()
	policy.Workloads = append(policy.Workloads, control.WorkloadRules{Workload: "web"})
	if _, err := f.Execute(context.Background(), applyAction(policy)); err != nil {
		t.Fatal(err)
	}
	const way = "ip daddr 10.42.0.1 tcp dport 7470 accept"
	if !strings.Contains(f.scripts["/ns/agent-0"], way) || strings.Contains(f.scripts["/ns/web-0"], way) {
		t.Errorf("agent:\n%s\nweb:\n%s", f.scripts["/ns/agent-0"], f.scripts["/ns/web-0"])
	}
}

// The resolver opens the way before the client has the answer, and says nothing but addresses.
func TestTheResolverLearnsHosts(t *testing.T) {
	resolver := NewResolver("alpha")
	resolver.Clients = netip.MustParsePrefix("10.42.0.0/24")
	resolver.Upstreams = []netip.AddrPort{netip.MustParseAddrPort("192.0.2.1:53")}
	resolver.Outside = func(_ netip.Addr, name string) Verdict {
		if name == "api.github.com" {
			return LookupAddresses
		}
		return LookupNothing
	}
	client := netip.MustParseAddr("10.42.0.5")
	for _, each := range []struct {
		name   string
		kind   byte
		passed bool
		code   byte
	}{{"api.github.com", 1, true, 5}, {"api.github.com", 28, true, 5}, {"api.github.com", 16, false, 0}, {"api.github.com", 65, false, 0}, {"evil.test", 1, false, 3}} {
		response, err := resolver.answer(buildQuery(t, each.name, each.kind))
		if err != nil {
			t.Fatal(err)
		}
		if passed := resolver.beyond(response, client); passed != each.passed || response[3]&0x0f != each.code {
			t.Errorf("%s, type %d: passed on %t, code %d", each.name, each.kind, passed, response[3]&0x0f)
		}
	}
	resolver.Models = netip.MustParseAddr("10.42.0.1")
	if got := resolver.Lookup("Models.Node.a4s.internal."); !slices.Equal(got, []string{"10.42.0.1"}) {
		t.Errorf("the model gateway is at %v", got)
	}
}

// Addresses at the end of a chain of names count, and a broken message has none.
func TestAddressesInAnAnswer(t *testing.T) {
	record := func(message []byte, kind uint16, data ...byte) []byte {
		message = append(message, 0xC0, 12)
		message = binary.BigEndian.AppendUint16(message, kind)
		message = append(message, 0, 1, 0, 0, 0, 60)
		message = binary.BigEndian.AppendUint16(message, uint16(len(data)))
		return append(message, data...)
	}
	message := buildQuery(t, "www.example.com", 1)
	message[7] = 4
	message = record(message, 5, 3, 'c', 'd', 'n', 0xC0, 16)
	message = record(message, 1, 203, 0, 113, 5)
	message = record(message, 28, make([]byte, 16)...)
	message = record(message, 1, 203, 0, 113, 6)
	if got := addressesIn(message); !slices.Equal(got, addrs("203.0.113.5", "203.0.113.6")) {
		t.Errorf("found %v", got)
	}
	if again := addressesIn(message); len(again) != 2 {
		t.Errorf("found %v", again)
	}
	long := record(buildQuery(t, "www.example.com", 1), 1, 203, 0, 113, 5)
	long[7] = 1
	binary.BigEndian.PutUint32(long[len(long)-10:], 86400)
	addressesIn(long)
	if ttl := binary.BigEndian.Uint32(long[len(long)-10:]); ttl != 3600 {
		t.Errorf("a client may keep the answer for %d seconds", ttl)
	}
	for cut := range message {
		_ = addressesIn(message[:cut])
	}
}

func FuzzAddressesIn(f *testing.F) {
	f.Add([]byte{0, 0, 0x81, 0x80, 0, 1, 0, 1, 0, 0, 0, 0, 1, 'a', 0, 0, 1, 0, 1, 0xC0, 12, 0, 1, 0, 1, 0, 0, 0, 60, 0, 4, 1, 2, 3, 4})
	f.Fuzz(func(_ *testing.T, message []byte) { addressesIn(message) })
}

func TestTheSetOfHostsForgets(t *testing.T) {
	now := time.Now()
	rules := control.WorkloadRules{Egress: []control.Opening{{Host: "a.test.example", Port: 443}, {Host: "*.test.example", Port: 443}, {Host: "a.test.example", Port: 80}}}
	learned := []learnedAddress{
		{"a.test.example", netip.MustParseAddr("203.0.113.5"), now.Add(time.Minute)}, {"b.test.example", netip.MustParseAddr("203.0.113.5"), now.Add(time.Hour)},
		{"a.test.example", netip.MustParseAddr("203.0.113.6"), now.Add(-time.Second)},
	}
	// One address in the set twice would be refused, and the later end counts.
	if got := hostElements(rules, learned, now); got != "203.0.113.5 . 443 timeout 3600s, 203.0.113.5 . 80 timeout 60s" {
		t.Errorf("elements %q", got)
	}
}
