package node

import (
	"context"
	"errors"
	"net/netip"
	"os/exec"
	"slices"
	"strings"
	"testing"
)

func testHostFirewall(t *testing.T, change func(*HostFirewallConfig)) *HostFirewall {
	t.Helper()
	config := HostFirewallConfig{
		Open: true, Bridge: "a4s0", Subnet: netip.MustParsePrefix("10.77.0.0/24"),
		Nameservers: []string{"10.77.0.1", "192.168.50.5", "fd00::53"}, Services: netip.MustParsePrefix("10.78.0.0/24"),
	}
	if change != nil {
		change(&config)
	}
	firewall, err := NewHostFirewall(config)
	if err != nil {
		t.Fatal(err)
	}
	return firewall
}

// listed is what iptables -S says once the rules are in place, on a host with rules of
// its own.
func listed(h *HostFirewall) []string {
	lines := []string{
		"-P INPUT DROP", "-P FORWARD DROP", "-P OUTPUT ACCEPT",
		"-N " + hostForwardChain, "-N " + hostInputChain, "-N ufw-reject-forward",
		"-A INPUT -j " + hostInputChain, "-A FORWARD -j " + hostForwardChain, "-A FORWARD -j ufw-reject-forward",
	}
	return append(append(lines, h.forward()...), h.input()...)
}

func TestHostFirewallOnlyRepairsWhatIsWrong(t *testing.T) {
	h := testHostFirewall(t, nil)
	if script := h.script(listed(h)); script != "" {
		t.Errorf("everything is in place, and yet:\n%s", script)
	}
	twice := append(listed(h), "-A FORWARD -j "+hostForwardChain)
	if script := h.script(twice); script != "" {
		t.Errorf("two rules that lead to the chain do no harm, and yet:\n%s", script)
	}
	without := func(remove func(string) bool) []string { return slices.DeleteFunc(listed(h), remove) }

	fresh := h.script([]string{"-P INPUT DROP", "-P FORWARD DROP", "-A FORWARD -j ufw-reject-forward"})
	for _, line := range []string{
		"*filter", ":A4S-FORWARD - [0:0]", ":A4S-INPUT - [0:0]", "-I FORWARD 1 -j A4S-FORWARD", "-I INPUT 1 -j A4S-INPUT",
		"-A A4S-FORWARD -s 10.77.0.0/24 -d 10.77.0.0/24 -i a4s0 -o a4s0 -j ACCEPT", "COMMIT",
	} {
		if !strings.Contains(fresh, line+"\n") {
			t.Errorf("a host without the rules is not given %q:\n%s", line, fresh)
		}
	}
	// ufw reload and the like throw out the way to the chain, or its content.
	jump := h.script(without(func(line string) bool { return line == "-A FORWARD -j "+hostForwardChain }))
	if !strings.Contains(jump, "-I FORWARD 1 -j A4S-FORWARD\n") || strings.Contains(jump, hostInputChain) {
		t.Errorf("only the way to the forward chain was gone:\n%s", jump)
	}
	content := h.script(without(func(line string) bool { return strings.HasPrefix(line, "-A A4S-INPUT ") }))
	if !strings.Contains(content, "--dport 53 -j ACCEPT\n") || strings.Contains(content, "-I ") || strings.Contains(content, hostForwardChain) {
		t.Errorf("only the content of the input chain was gone:\n%s", content)
	}
	other := listed(h)
	other[len(other)-1] += " -m comment --comment changed"
	if script := h.script(other); !strings.Contains(script, ":A4S-INPUT - [0:0]\n") {
		t.Errorf("a changed rule stays:\n%s", script)
	}
}

func TestHostFirewallIsTakenAwayAgain(t *testing.T) {
	h := testHostFirewall(t, nil)
	present := append(listed(h), "-A FORWARD -j "+hostForwardChain)
	h.config.Open = false
	script := h.script(present)
	want := "*filter\n:A4S-FORWARD - [0:0]\n:A4S-INPUT - [0:0]\n" +
		"-D FORWARD -j A4S-FORWARD\n-D FORWARD -j A4S-FORWARD\n-D INPUT -j A4S-INPUT\n" +
		"-X A4S-FORWARD\n-X A4S-INPUT\nCOMMIT\n"
	if script != want {
		t.Errorf("got:\n%s\nwant:\n%s", script, want)
	}
	if script := h.script([]string{"-P FORWARD DROP", "-A FORWARD -j ufw-reject-forward"}); script != "" {
		t.Errorf("a host that never had the rules is changed:\n%s", script)
	}
}

func TestHostFirewallOpensTheInternetAndNothingElse(t *testing.T) {
	h := testHostFirewall(t, nil)
	rules := h.forward()
	out := "-A A4S-FORWARD -s 10.77.0.0/24 -i a4s0 ! -o a4s0 -j ACCEPT"
	if rules[len(rules)-1] != out {
		t.Fatalf("the last rule is %q", rules[len(rules)-1])
	}
	// The verdict comes from the first rule that matches, so what is left out has to
	// stand before the one that lets everything else out.
	verdict := func(address string) string {
		for _, rule := range rules[2+4:] { // the first two, and two for each name server
			_, rest, found := strings.Cut(rule, " -d ")
			if !found {
				return "ACCEPT"
			}
			network, _, _ := strings.Cut(rest, " ")
			if netip.MustParsePrefix(network).Contains(netip.MustParseAddr(address)) {
				return rule[strings.LastIndex(rule, " ")+1:]
			}
		}
		return "none"
	}
	for address, want := range map[string]string{
		"1.1.1.1": "ACCEPT", "172.32.0.1": "ACCEPT", "100.128.0.1": "ACCEPT", "223.255.255.1": "ACCEPT",
		"10.42.1.7": "RETURN", "172.30.0.4": "RETURN", "192.168.1.1": "RETURN", "127.0.0.1": "RETURN",
		"100.64.0.7": "RETURN", "100.127.255.1": "RETURN", "169.254.169.254": "RETURN", "224.0.0.1": "RETURN", "255.255.255.255": "RETURN",
	} {
		if got := verdict(address); got != want {
			t.Errorf("%s: %s, want %s", address, got, want)
		}
	}
	for _, rule := range append(rules, h.input()...) {
		if !strings.Contains(rule, " -s 10.77.0.0/24 ") && !strings.Contains(rule, "--ctstate RELATED,ESTABLISHED") {
			t.Errorf("a rule is not about containers: %s", rule)
		}
	}
}

func TestHostFirewallOpensOnlyWhatTheNodeServes(t *testing.T) {
	none := testHostFirewall(t, func(c *HostFirewallConfig) { c.Nameservers, c.Services = nil, netip.Prefix{} })
	if rules := none.input(); len(rules) != 0 {
		t.Errorf("a node that serves nothing opens %q", rules)
	}
	if script := none.script(nil); strings.Contains(script, "INPUT") {
		t.Errorf("and touches the way to the host:\n%s", script)
	}
	// What an earlier start opened goes when names are switched off.
	if script := none.script(listed(testHostFirewall(t, nil))); !strings.Contains(script, "-D INPUT -j A4S-INPUT\n") ||
		!strings.Contains(script, "-X A4S-INPUT\n") || strings.Contains(script, "-X A4S-FORWARD") {
		t.Errorf("names were switched off:\n%s", script)
	}
	h := testHostFirewall(t, nil)
	if !slices.Contains(h.input(), "-A A4S-INPUT -s 10.77.0.0/24 -d 10.78.0.0/24 -i a4s0 -p tcp -j ACCEPT") {
		t.Errorf("services on other nodes are not opened: %q", h.input())
	}
	// A name server may be on a private network, or on this host.
	for _, chain := range [][]string{h.forward()[2:], h.input()} {
		for i, want := range []string{"10.77.0.1/32 -i a4s0 -p udp -m udp", "10.77.0.1/32 -i a4s0 -p tcp -m tcp",
			"192.168.50.5/32 -i a4s0 -p udp -m udp", "192.168.50.5/32 -i a4s0 -p tcp -m tcp"} {
			if !strings.HasSuffix(chain[i], " -s 10.77.0.0/24 -d "+want+" --dport 53 -j ACCEPT") {
				t.Errorf("rule %d is %q, want one for %s", i, chain[i], want)
			}
		}
		if strings.Contains(strings.Join(chain, "\n"), "fd00") {
			t.Error("a name server on IPv6 has a rule for IPv4")
		}
	}
}

func TestHostFirewallRefusesWhatIsNoNetwork(t *testing.T) {
	good := netip.MustParsePrefix("10.77.0.0/24")
	for _, config := range []HostFirewallConfig{
		{Bridge: "", Subnet: good}, {Bridge: "a4s0 -j ACCEPT", Subnet: good}, {Bridge: "a4s0\n-F", Subnet: good},
		{Bridge: "a-name-that-is-too-long", Subnet: good}, {Bridge: "a4s+", Subnet: good},
		{Bridge: "a4s0"}, {Bridge: "a4s0", Subnet: netip.MustParsePrefix("fd00::/64")},
	} {
		if _, err := NewHostFirewall(config); err == nil {
			t.Errorf("%+v is accepted", config)
		}
	}
}

func TestHostFirewallReportsWhatFailed(t *testing.T) {
	h := testHostFirewall(t, nil)
	var calls []string
	fail := "iptables"
	h.run = func(_ context.Context, stdin, name string, args ...string) (string, error) {
		calls = append(calls, name+" "+strings.Join(args, " "))
		if name == fail {
			return "", exec.ErrNotFound
		}
		if (stdin != "") != (name == "iptables-restore") {
			t.Errorf("%s was given %q", name, stdin)
		}
		return "-P FORWARD DROP\n", nil
	}
	if changed, err := h.Sync(t.Context()); changed || !errors.Is(err, exec.ErrNotFound) || len(calls) != 1 {
		t.Errorf("without iptables: %t, %v, %q", changed, err, calls)
	}
	fail, calls = "iptables-restore", nil
	if changed, err := h.Sync(t.Context()); changed || !errors.Is(err, exec.ErrNotFound) || len(calls) != 2 {
		t.Errorf("when the rules are refused: %t, %v, %q", changed, err, calls)
	}
	fail = ""
	if changed, err := h.Sync(t.Context()); !changed || err != nil {
		t.Errorf("a first time: %t, %v", changed, err)
	}
	h.run = func(context.Context, string, string, ...string) (string, error) {
		return strings.Join(listed(h), "\n") + "\n", nil
	}
	if changed, err := h.Sync(t.Context()); changed || err != nil {
		t.Errorf("a second time: %t, %v", changed, err)
	}
}
