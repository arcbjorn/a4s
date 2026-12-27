//go:build linux

package node

import (
	"net"
	"net/netip"
	"os"
	"os/exec"
	"strings"
	"testing"
)

// Real packets, through a host firewall that lets nothing in and nothing pass, as ufw
// leaves it. One more machine is connected to the host. It has an address on the internet
// and one on a private network.
func TestHostFirewallLetsContainersThrough(t *testing.T) {
	l := newLab(t)
	outside := t.TempDir() + "/outside"
	if err := (linuxNamespaces{}).Create(outside); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = linuxNamespaces{}.Remove(outside) })
	l.ip("link", "add", "wan0", "type", "veth", "peer", "name", "eth0")
	l.ip("link", "set", "eth0", "netns", outside)
	l.allocations = append(l.allocations, FilteredAllocation{Workload: "outside", Namespace: outside})
	const internet, private, uplink = "203.0.113.5", "192.168.50.5", "203.0.113.1"
	for _, address := range []string{uplink + "/24", "192.168.50.1/24"} {
		l.ip("addr", "add", address, "dev", "wan0")
	}
	l.ip("link", "set", "wan0", "up")
	l.in("outside", func() error {
		l.ip("addr", "add", internet+"/24", "dev", "eth0")
		l.ip("addr", "add", private+"/24", "dev", "eth0")
		l.ip("link", "set", "eth0", "up")
		l.ip("route", "add", "default", "via", uplink)
		return nil
	})
	if err := os.WriteFile("/proc/sys/net/ipv4/ip_forward", []byte("1"), 0); err != nil {
		t.Fatal(err)
	}
	// Whether traffic on the bridge comes by the host's firewall is up to the host.
	bridged := os.WriteFile("/proc/sys/net/bridge/bridge-nf-call-iptables", []byte("1"), 0) == nil
	if !bridged {
		t.Log("br_netfilter is not loaded, so neighbours reach each other in any case")
	}

	services := netip.MustParsePrefix("10.78.0.0/24")
	if err := takeLocally(services); err != nil {
		t.Fatal(err)
	}
	l.serve("api", ":8000")
	l.serve("outside", ":443")
	l.serve("outside", ":53")
	for _, address := range []string{labHost + ":53", labHost + ":22", "10.78.0.3:5432"} {
		l.serve("host", address)
	}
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

	for _, command := range []string{"iptables-nft", "iptables-legacy"} {
		t.Run(command, func(t *testing.T) {
			if _, err := exec.LookPath(command); err != nil {
				t.Skip(err)
			}
			if out, err := exec.Command(command, "-w", "5", "-S").CombinedOutput(); err != nil {
				t.Skipf("this kernel has no tables for %s: %s", command, out)
			}
			iptables := func(args ...string) string {
				t.Helper()
				out, err := exec.Command(command, append([]string{"-w", "5"}, args...)...).CombinedOutput()
				if err != nil {
					t.Fatalf("%s %q: %v: %s", command, args, err, out)
				}
				return string(out)
			}
			t.Cleanup(func() {
				for _, chain := range []string{"INPUT", "FORWARD"} {
					iptables("-P", chain, "ACCEPT")
					iptables("-F", chain)
				}
			})
			deny := func() {
				t.Helper()
				for _, chain := range []string{"INPUT", "FORWARD"} {
					iptables("-F", chain)
					iptables("-P", chain, "DROP")
					iptables("-A", chain, "-i", "lo", "-j", "ACCEPT")
				}
				// ufw ends with a rule that refuses, so being first matters.
				iptables("-A", "FORWARD", "-j", "REJECT")
				iptables("-A", "INPUT", "-j", "REJECT")
			}
			deny()
			alone := iptables("-S")

			// opened checks who gets through. The rest is refused before and after.
			opened := func(when string, open bool) {
				t.Helper()
				l.expect(when, open || !bridged, "web", "tcp", "10.77.0.5:8000")
				l.expect(when, open, "web", "tcp", internet+":443")
				l.expect(when, open, "web", "tcp", labHost+":53")
				l.expect(when, open, "web", "udp", labHost+":53")
				l.expect(when, open, "web", "tcp", "10.78.0.3:5432")
				// The machine on the private network is a name server, and nothing else.
				l.expect(when, open, "web", "tcp", private+":53")
				l.expect(when, false, "web", "tcp", private+":443")
				l.expect(when, false, "web", "tcp", labHost+":22")
				l.expect(when, false, "outside", "tcp", "10.77.0.5:8000")
				l.expect(when, false, "outside", "tcp", labHost+":53")
				l.expect(when, false, "outside", "tcp", "10.78.0.3:5432")
			}
			opened("before", false)

			h := testHostFirewall(t, func(c *HostFirewallConfig) { c.Command, c.Services = command, services })
			sync := func(when string, want bool) {
				t.Helper()
				if changed, err := h.Sync(t.Context()); err != nil || changed != want {
					t.Fatalf("%s: changed is %t, want %t (%v)\n%s", when, changed, want, err, iptables("-S"))
				}
			}
			sync("first", true)
			opened("with the rules", true)
			// Also proves that they are written as iptables lists them.
			sync("again", false)

			deny()
			sync("after the host loaded its rules again", true)
			opened("after the host loaded its rules again", true)
			sync("and again", false)

			h.config.Open = false
			sync("switched off", true)
			if left := iptables("-S"); left != alone {
				t.Errorf("something is left behind:\n%s\nbefore it was:\n%s", left, alone)
			}
			opened("switched off", false)
			sync("off is off", false)
			if strings.Contains(iptables("-S"), "A4S") {
				t.Error("a chain is left")
			}
		})
	}
}
