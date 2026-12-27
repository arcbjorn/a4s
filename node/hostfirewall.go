package node

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"time"
)

// The chains a4s keeps in the host's filter table. Everything it adds is in them, but
// for the one rule in each built-in chain that leads there.
const (
	hostForwardChain = "A4S-FORWARD"
	hostInputChain   = "A4S-INPUT"
)

// notInternet are the networks a container is not let out to: private ones, the one
// tailnets use, link-local ones with the metadata service of cloud providers, and what is
// no address of a single host.
var notInternet = []string{
	"0.0.0.0/8", "10.0.0.0/8", "100.64.0.0/10", "127.0.0.0/8", "169.254.0.0/16",
	"172.16.0.0/12", "192.0.0.0/24", "192.168.0.0/16", "198.18.0.0/15", "224.0.0.0/3",
}

// HostFirewallConfig says what the host's own firewall has to let through.
type HostFirewallConfig struct {
	// Command is the iptables binary. The one that restores rules is next to it.
	Command string
	Timeout time.Duration
	// Open is whether to let anything through. Otherwise what an earlier start opened is
	// taken away again.
	Open bool
	// Bridge is the interface that containers are connected to, and Subnet their
	// addresses.
	Bridge string
	Subnet netip.Prefix
	// Nameservers are what the containers are given to look up names, this node's own
	// among them. They are let through wherever they are, also on a private network.
	Nameservers []string
	// Services is where it stands in for services on other nodes, if it does.
	Services netip.Prefix
	// Models is where the node has its model gateway, if it has one.
	Models netip.AddrPort
	// PortsPath, when set, is a file with more ports of the host, one in each line, that
	// containers may reach at the address of the bridge. Something beside a4s writes it, such as
	// the Kubernetes add-on. The network policy of a workload has to allow the port as well.
	PortsPath string
}

// HostFirewall lets the traffic of containers through a host firewall that denies by
// default, such as ufw, or Docker's: from one to another, to their name servers, to the
// services the node stands in for, and out to the internet.
//
// It only adds. What a workload may do is decided by Firewall, in the container's own
// network. What the host's rules decide for anything but the containers stays as it is,
// and so does what they would have let through anyway.
type HostFirewall struct {
	config HostFirewallConfig
	// run executes a program and returns its output. Tests replace it.
	run func(ctx context.Context, stdin, name string, args ...string) (string, error)
}

func NewHostFirewall(config HostFirewallConfig) (*HostFirewall, error) {
	if config.Command == "" {
		config.Command = "iptables"
	}
	if config.Timeout <= 0 {
		config.Timeout = DefaultFirewallTimeout
	}
	// The kernel limits the name of an interface to 15 bytes. The rest would be read as
	// more words of a rule.
	if config.Bridge == "" || len(config.Bridge) > 15 || strings.ContainsAny(config.Bridge, " \t\r\n\"'\\!+/") {
		return nil, fmt.Errorf("host firewall: %q is not the name of an interface", config.Bridge)
	}
	if !config.Subnet.IsValid() || !config.Subnet.Addr().Is4() {
		return nil, errors.New("host firewall: the subnet of the containers has to be an IPv4 network")
	}
	config.Subnet = config.Subnet.Masked()
	return &HostFirewall{config: config, run: runProgram}, nil
}

// Sync puts the rules in place, or takes them away, and reports whether it had to. Doing
// it again changes nothing. Something else may have thrown them out in the meantime,
// which is what loading a saved ruleset does.
func (h *HostFirewall) Sync(ctx context.Context) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, h.config.Timeout)
	defer cancel()
	out, err := h.run(ctx, "", h.config.Command, "-w", "5", "-S")
	if err != nil {
		return false, err
	}
	script := h.script(strings.Split(out, "\n"))
	if script == "" {
		return false, nil
	}
	// One transaction, so there is never a moment with half of the rules.
	if _, err := h.run(ctx, script, h.config.Command+"-restore", "-w", "5", "--noflush"); err != nil {
		return false, err
	}
	return true, nil
}

// script is what turns the present rules into the wanted ones, and empty if they are.
func (h *HostFirewall) script(present []string) string {
	var declare, change, remove strings.Builder
	for _, chain := range []struct {
		name, from string
		rules      []string
	}{
		{hostForwardChain, "FORWARD", h.forward()},
		{hostInputChain, "INPUT", h.input()},
	} {
		exists := slices.Contains(present, "-N "+chain.name)
		jump := chain.from + " -j " + chain.name
		jumps, rules := 0, []string(nil)
		for _, line := range present {
			if line == "-A "+jump {
				jumps++
			} else if strings.HasPrefix(line, "-A "+chain.name+" ") {
				rules = append(rules, line)
			}
		}
		wanted := h.config.Open && len(chain.rules) > 0
		if !wanted && !exists || wanted && jumps > 0 && slices.Equal(rules, chain.rules) {
			continue
		}
		// Declaring a chain makes it, or empties the one that is there.
		fmt.Fprintf(&declare, ":%s - [0:0]\n", chain.name)
		if !wanted {
			change.WriteString(strings.Repeat("-D "+jump+"\n", jumps))
			fmt.Fprintf(&remove, "-X %s\n", chain.name)
			continue
		}
		for _, rule := range chain.rules {
			change.WriteString(rule + "\n")
		}
		// First, because the rules of the host end with one that refuses the rest.
		if jumps == 0 {
			fmt.Fprintf(&change, "-I %s 1 -j %s\n", chain.from, chain.name)
		}
	}
	if declare.Len() == 0 {
		return ""
	}
	return "*filter\n" + declare.String() + change.String() + remove.String() + "COMMIT\n"
}

// forward are the rules for traffic that passes the host. They are written the way
// iptables lists them, since they are compared with that.
func (h *HostFirewall) forward() []string {
	bridge, subnet := h.config.Bridge, h.config.Subnet.String()
	rules := []string{
		// Traffic between neighbours stays on the bridge. It comes by here where the host
		// has its bridges call iptables, as Kubernetes and Docker do.
		fmt.Sprintf("-s %s -d %s -i %s -o %s -j ACCEPT", subnet, subnet, bridge, bridge),
		fmt.Sprintf("-d %s -o %s -m conntrack --ctstate RELATED,ESTABLISHED -j ACCEPT", subnet, bridge),
	}
	rules = append(rules, h.names()...)
	for _, network := range notInternet {
		rules = append(rules, fmt.Sprintf("-s %s -d %s -i %s -j RETURN", subnet, network, bridge))
	}
	rules = append(rules, fmt.Sprintf("-s %s -i %s ! -o %s -j ACCEPT", subnet, bridge, bridge))
	return inChain(hostForwardChain, rules)
}

// input are the rules for traffic to the host itself.
func (h *HostFirewall) input() []string {
	rules := h.names()
	if services := h.config.Services; services.IsValid() && services.Addr().Is4() {
		rules = append(rules, fmt.Sprintf("-s %s -d %s -i %s -p tcp -j ACCEPT",
			h.config.Subnet, services.Masked(), h.config.Bridge))
	}
	if models := h.config.Models; models.IsValid() && models.Addr().Is4() {
		rules = append(rules, fmt.Sprintf("-s %s -d %s/32 -i %s -p tcp -m tcp --dport %d -j ACCEPT",
			h.config.Subnet, models.Addr(), h.config.Bridge, models.Port()))
	}
	bridge := h.config.Subnet.Addr().Next()
	for _, port := range h.ports() {
		rules = append(rules, fmt.Sprintf("-s %s -d %s/32 -i %s -p tcp -m tcp --dport %d -j ACCEPT",
			h.config.Subnet, bridge, h.config.Bridge, port))
	}
	return inChain(hostInputChain, rules)
}

// ports reads the file with more ports. What is no port is left out.
func (h *HostFirewall) ports() []int {
	if h.config.PortsPath == "" {
		return nil
	}
	raw, err := os.ReadFile(h.config.PortsPath)
	if err != nil {
		return nil
	}
	var ports []int
	for _, line := range strings.Fields(string(raw)) {
		if port, err := strconv.Atoi(line); err == nil && port > 0 && port < 65536 && !slices.Contains(ports, port) {
			ports = append(ports, port)
		}
	}
	slices.Sort(ports)
	return ports
}

// names are the rules for looking up names. They are for both ways, because a name server
// can be on this host under any of its addresses, or beyond it.
func (h *HostFirewall) names() []string {
	var rules []string
	for _, server := range h.config.Nameservers {
		address, err := netip.ParseAddr(server)
		if err != nil || !address.Is4() {
			continue
		}
		for _, protocol := range []string{"udp", "tcp"} {
			rules = append(rules, fmt.Sprintf("-s %s -d %s/32 -i %s -p %s -m %s --dport %d -j ACCEPT",
				h.config.Subnet, address, h.config.Bridge, protocol, protocol, DNSPort))
		}
	}
	return rules
}

func inChain(chain string, rules []string) []string {
	for i, rule := range rules {
		rules[i] = "-A " + chain + " " + rule
	}
	return rules
}

func runProgram(ctx context.Context, stdin, name string, args ...string) (string, error) {
	command := exec.CommandContext(ctx, name, args...)
	command.Stdin = strings.NewReader(stdin)
	var stdout, stderr bytes.Buffer
	command.Stdout, command.Stderr = &stdout, &stderr
	if err := command.Run(); err != nil {
		return "", fmt.Errorf("%s: %w: %s", name, err, strings.TrimSpace(stderr.String()))
	}
	return stdout.String(), nil
}
