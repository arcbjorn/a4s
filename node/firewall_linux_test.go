//go:build linux

package node

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/arcbjorn/a4s/control"
)

// lab is a bridge with three containers' worth of network namespaces on it, in
// a network of its own. scripts/check-nftables.sh provides that network.
type lab struct {
	t           *testing.T
	allocations []FilteredAllocation
}

const labHost = "10.77.0.1"

func newLab(t *testing.T) *lab {
	if os.Getenv("A4S_NETNS_TEST") == "" {
		t.Skip("needs root in a network namespace of its own: run scripts/check-nftables.sh")
	}
	l := &lab{t: t}
	l.ip("link", "set", "lo", "up")
	l.ip("link", "add", "a4s0", "type", "bridge")
	l.ip("addr", "add", labHost+"/24", "dev", "a4s0")
	l.ip("link", "set", "a4s0", "up")
	dir := t.TempDir()
	for name, address := range map[string]string{"api": "10.77.0.5", "web": "10.77.0.9", "other": "10.77.0.7"} {
		path := filepath.Join(dir, name)
		if err := (linuxNamespaces{}).Create(path); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = linuxNamespaces{}.Remove(path) })
		l.allocations = append(l.allocations, FilteredAllocation{ID: name + "-0", Workload: name, Address: address, Namespace: path})
		l.ip("link", "add", "v"+name, "type", "veth", "peer", "name", "eth0")
		l.ip("link", "set", "eth0", "netns", path)
		l.ip("link", "set", "v"+name, "master", "a4s0", "up")
		l.in(name, func() error {
			l.ip("addr", "add", address+"/24", "dev", "eth0")
			l.ip("link", "set", "eth0", "up")
			l.ip("route", "add", "default", "via", labHost)
			return nil
		})
	}
	return l
}

func (l *lab) ip(args ...string) {
	l.t.Helper()
	if out, err := exec.Command("ip", args...).CombinedOutput(); err != nil {
		l.t.Errorf("ip %s: %v: %s", strings.Join(args, " "), err, out)
	}
}

// in runs a function as a workload would, or on the host for "host".
func (l *lab) in(name string, run func() error) error {
	for _, allocation := range l.allocations {
		if allocation.Workload == name {
			return inNetworkNamespace(allocation.Namespace, run)
		}
	}
	return run()
}

// serve echoes on a port until the test ends.
func (l *lab) serve(name, address string) {
	l.t.Helper()
	if err := l.in(name, func() error {
		listener, err := net.Listen("tcp", address)
		if err != nil {
			return err
		}
		l.t.Cleanup(func() { listener.Close() })
		go func() {
			for {
				conn, err := listener.Accept()
				if err != nil {
					return
				}
				go func() { _, _ = io.Copy(conn, conn); conn.Close() }()
			}
		}()
		return nil
	}); err != nil {
		l.t.Fatal(err)
	}
}

func (l *lab) dial(from, network, address string) (net.Conn, error) {
	var conn net.Conn
	err := l.in(from, func() (err error) {
		conn, err = net.DialTimeout(network, address, 2*time.Second)
		return err
	})
	return conn, err
}

// echo tells whether a connection still carries data both ways.
func echo(conn net.Conn) error {
	_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
	if _, err := conn.Write([]byte("ping")); err != nil {
		return err
	}
	_, err := io.ReadFull(conn, make([]byte, 4))
	return err
}

func (l *lab) expect(when string, want bool, from, network, address string) time.Duration {
	l.t.Helper()
	begun := time.Now()
	conn, err := l.dial(from, network, address)
	if err == nil {
		err = echo(conn)
		conn.Close()
	}
	if (err == nil) != want {
		l.t.Errorf("%s: %s to %s %s: open is %t, want %t (%v)", when, from, network, address, err == nil, want, err)
	}
	return time.Since(begun)
}

// The rules decide about real packets, on a bridge whose traffic the host's own
// firewall hooks do not see.
func TestFirewallFiltersContainerTraffic(t *testing.T) {
	l := newLab(t)
	for _, port := range []string{"8000", "8001"} {
		l.serve("api", ":"+port)
	}
	l.serve("web", ":80")
	l.serve("other", ":80")
	l.serve("host", labHost+":53")
	l.serve("host", labHost+":443")
	names, err := net.ListenPacket("udp", labHost+":53")
	if err != nil {
		t.Fatal(err)
	}
	defer names.Close()
	go func() {
		buffer := make([]byte, 64)
		for {
			n, from, err := names.ReadFrom(buffer)
			if err != nil {
				return
			}
			_, _ = names.WriteTo(buffer[:n], from)
		}
	}()
	// Every container has a link-local IPv6 address that nobody handed out.
	var linkLocal string
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(200 * time.Millisecond) {
		_ = l.in("api", func() error {
			out, _ := exec.Command("ip", "-6", "-o", "addr", "show", "dev", "eth0", "scope", "link", "-tentative").Output()
			if fields := strings.Fields(string(out)); len(fields) > 3 {
				address, _, _ := strings.Cut(fields[3], "/")
				linkLocal = "[" + address + "%eth0]:8000"
			}
			return nil
		})
		if linkLocal != "" {
			if conn, err := l.dial("other", "tcp6", linkLocal); err == nil {
				conn.Close()
				break
			}
		}
		if time.Now().After(deadline) {
			t.Log("no IPv6 here, so that part is not tested")
			linkLocal = ""
			break
		}
	}

	// db runs on another node, so this host answers for it.
	db, services := netip.MustParseAddrPort("10.78.0.3:5432"), netip.MustParsePrefix("10.78.0.0/24")
	for range 2 {
		if err := takeLocally(services); err != nil {
			t.Fatal(err)
		}
	}
	l.serve("host", db.String())
	l.serve("host", ":2222")

	const before = "without a policy"
	l.expect(before, true, "other", "tcp", db.String())
	l.expect(before, true, "other", "tcp", "10.77.0.5:8000")
	l.expect(before, true, "api", "tcp", labHost+":443")
	kept, err := l.dial("web", "tcp", "10.77.0.5:8000")
	if err != nil {
		t.Fatal(err)
	}
	defer kept.Close()

	// The DNS server of the node is on another address than the ones of the host.
	l.serve("host", "10.78.0.53:53")
	firewall := NewFirewall(FirewallConfig{Resolvers: []string{labHost, "10.78.0.53"}, OwnResolver: "10.78.0.53",
		Allocations: func() []FilteredAllocation { return l.allocations },
		Services: func(workload string) []netip.AddrPort {
			if workload != "db" {
				return nil
			}
			return []netip.AddrPort{db}
		}})
	apply := func(policies ...control.NetworkPolicy) {
		t.Helper()
		compiled, err := control.CompilePolicies(control.World{}, map[string]int{"api": 8000}, policies, "alpha")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := firewall.Execute(context.Background(), applyAction(&compiled)); err != nil {
			t.Fatal(err)
		}
	}
	apply(control.NetworkPolicy{Workload: "api",
		Ingress: []control.IngressRule{{FromWorkload: "web"}},
		Egress:  []control.EgressRule{{ToWorkload: "other", Port: 80}, {ToWorkload: "db"}, {ToCIDR: "0.0.0.0/0", Port: 443}}})

	const with = "with the policy"
	l.expect(with, true, "web", "tcp", "10.77.0.5:8000")
	l.expect(with, false, "web", "tcp", "10.77.0.5:8001")
	l.expect(with, false, "other", "tcp", "10.77.0.5:8000")
	if linkLocal != "" {
		l.expect(with, false, "other", "tcp6", linkLocal)
	}
	l.expect(with, true, "host", "tcp", "10.77.0.5:8001") // a probe
	l.expect(with, true, "api", "tcp", "127.0.0.1:8001")
	l.expect(with, true, "api", "tcp", "10.77.0.5:8001")
	l.expect(with, true, "api", "tcp", "10.77.0.7:80")
	l.expect(with, false, "api", "tcp", "10.77.0.9:80")
	l.expect(with, true, "api", "tcp", labHost+":53")
	l.expect(with, true, "api", "udp", labHost+":53")
	l.expect(with, true, "api", "tcp", db.String())
	// Whatever else the host listens on is on that address too.
	l.expect(with, false, "api", "tcp", "10.78.0.3:2222")
	if took := l.expect(with, false, "api", "tcp", labHost+":443"); took > time.Second {
		t.Errorf("a refused connection took %s to say so", took)
	}
	// The others are as they were, and so is the host.
	l.expect(with, true, "other", "tcp", "10.77.0.9:80")
	l.expect(with, true, "other", "tcp", labHost+":443")
	if err := echo(kept); err != nil {
		t.Errorf("a permitted connection from before the policy broke: %v", err)
	}

	apply(control.NetworkPolicy{Workload: "api"})
	const revoked = "after the permission was taken away"
	l.expect(revoked, true, "api", "tcp", "10.78.0.53:53")
	l.expect(revoked, false, "api", "tcp", labHost+":53")
	l.expect(revoked, false, "api", "udp", labHost+":53")
	l.expect(revoked, false, "web", "tcp", "10.77.0.5:8000")
	if err := echo(kept); err == nil {
		t.Error("a connection outlives the permission it was opened with")
	}
	l.expect(revoked, true, "host", "tcp", "10.77.0.5:8000")

	// With the internet comes nothing of what is around: not the network of the host, not where
	// a cloud provider hands out credentials, and of the host itself only its websites.
	l.ip("addr", "add", "203.0.113.7/32", "dev", "a4s0")
	l.ip("addr", "add", "169.254.169.254/32", "dev", "a4s0")
	l.serve("host", "203.0.113.7:80")
	l.in("other", func() error {
		l.ip("addr", "add", "198.51.100.9/32", "dev", "eth0")
		return nil
	})
	l.in("api", func() error {
		l.ip("route", "add", "198.51.100.9/32", "via", "10.77.0.7")
		return nil
	})
	apply(control.NetworkPolicy{Workload: "api", Egress: []control.EgressRule{{ToCIDR: "0.0.0.0/0", AnyPort: true}}})
	const open = "open to the internet"
	l.expect(open, true, "api", "tcp", "198.51.100.9:80")
	l.expect(open, true, "api", "udp", labHost+":53")
	l.expect(open, true, "api", "tcp", "203.0.113.7:80")
	l.expect(open, true, "host", "tcp", "203.0.113.7:2222")
	l.expect(open, false, "api", "tcp", "203.0.113.7:2222")
	l.expect(open, false, "api", "tcp", "169.254.169.254:2222")
	l.expect(open, false, "api", "tcp", labHost+":2222")
	l.expect(open, false, "api", "tcp", "10.77.0.7:80")

	// The other containers do not include the host, which has an address among them.
	apply(control.NetworkPolicy{Workload: "api", Egress: []control.EgressRule{{ToCIDR: "10.77.0.0/24"}}})
	l.expect("open to its neighbours", true, "api", "tcp", "10.77.0.7:80")
	l.expect("open to its neighbours", false, "api", "tcp", labHost+":2222")
	apply(control.NetworkPolicy{Workload: "api", Egress: []control.EgressRule{{ToCIDR: "10.77.0.0/24"}, {ToCIDR: labHost + "/32", Port: 2222}}})
	l.expect("and to one port of the host", true, "api", "tcp", labHost+":2222")
	l.expect("and to one port of the host", false, "api", "tcp", labHost+":443")

	apply()
	l.expect("after the policy was dropped", true, "other", "tcp", "10.77.0.5:8000")

	// A failed script leaves the rules as they were.
	apply(control.NetworkPolicy{Workload: "api"})
	path := l.allocations[0].Namespace
	for _, allocation := range l.allocations {
		if allocation.Workload == "api" {
			path = allocation.Namespace
		}
	}
	if err := firewall.install(context.Background(), path, unfilteredScript+"junk\n"); err == nil {
		t.Error("nft accepted junk")
	}
	l.expect("after a broken script", false, "other", "tcp", "10.77.0.5:8000")
	if err := firewall.enter(filepath.Join(t.TempDir(), "gone"), func() error { return errors.New("ran") }); err == nil ||
		err.Error() == "ran" {
		t.Error(fmt.Errorf("without a namespace the script would have reached the host: %w", err))
	}
}

// A host in the policy is open once its name was looked up, on its port alone. A connection
// goes on when the address is forgotten, and ends when the policy changes.
func TestFirewallOpensHostsByName(t *testing.T) {
	l := newLab(t)
	const github, stranger = "203.0.113.5", "203.0.113.6"
	l.ip("addr", "add", github+"/32", "dev", "lo")
	l.ip("addr", "add", stranger+"/32", "dev", "lo")
	for _, address := range []string{github + ":443", github + ":80", stranger + ":443", labHost + ":7470", labHost + ":7480"} {
		l.serve("host", address)
	}
	for i := range l.allocations {
		l.allocations[i].Models = l.allocations[i].Workload == "api"
	}
	firewall := NewFirewall(FirewallConfig{OwnResolver: labHost, Models: netip.MustParseAddrPort(labHost + ":7470"),
		Allocations: func() []FilteredAllocation { return l.allocations }})
	apply := func(rules ...control.EgressRule) {
		t.Helper()
		compiled, err := control.CompilePolicies(control.World{}, nil, []control.NetworkPolicy{{Workload: "api", Egress: rules}, {Workload: "web"}}, "alpha")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := firewall.Execute(context.Background(), applyAction(&compiled)); err != nil {
			t.Fatal(err)
		}
	}
	host := control.EgressRule{ToHost: "api.github.com", Port: 443}
	apply(host)
	const before = "before a lookup"
	l.expect(before, false, "api", "tcp", github+":443")
	l.expect(before, true, "api", "tcp", labHost+":7470")
	l.expect(before, false, "api", "tcp", labHost+":7480")
	l.expect(before, false, "web", "tcp", labHost+":7470")

	learn := func() {
		t.Helper()
		if err := firewall.Learn(context.Background(), netip.MustParseAddr("10.77.0.5"), "api.github.com", addrs(github)); err != nil {
			// 203.0.113.0/24 is for examples, and an address like every other one to the firewall.
			t.Fatal(err)
		}
	}
	learn()
	const after = "after a lookup"
	l.expect(after, true, "api", "tcp", github+":443")
	l.expect(after, false, "api", "tcp", github+":80")
	l.expect(after, false, "api", "tcp", stranger+":443")
	l.expect(after, false, "web", "tcp", github+":443")

	kept, err := l.dial("api", "tcp", github+":443")
	if err != nil {
		t.Fatal(err)
	}
	defer kept.Close()
	// The rules are written anew for a reason that has nothing to do with hosts.
	apply(host, control.EgressRule{ToCIDR: "10.99.0.0/16"})
	l.expect("with other rules", true, "api", "tcp", github+":443")
	if err := echo(kept); err != nil {
		t.Errorf("a connection ends although its rule stays: %v", err)
	}
	if err := l.in("api", func() error { return exec.Command("nft", "flush", "set", "inet", firewallTable, hostSet).Run() }); err != nil {
		t.Fatal(err)
	}
	if err := echo(kept); err != nil {
		t.Errorf("a connection ends when its address is forgotten: %v", err)
	}
	l.expect("forgotten", false, "api", "tcp", github+":443")
	apply(control.EgressRule{ToHost: "example.com", Port: 443})
	if err := echo(kept); err == nil {
		t.Error("a connection goes on without its rule")
	}
}
