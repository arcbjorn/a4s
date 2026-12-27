package node

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/arcbjorn/a4s/control"
)

// DefaultFirewallTimeout bounds an nft invocation so a wedged call cannot stall
// the action stream.
const DefaultFirewallTimeout = 10 * time.Second

// firewallTable is the nftables table a4s makes inside an allocation's network
// namespace.
const firewallTable = "a4s"

// FirewallConfig describes how the node enforces network policy.
type FirewallConfig struct {
	// Command is the nft binary. Overridable so a test can substitute a
	// recorder without a kernel.
	Command string
	Timeout time.Duration
	// DryRun accepts a policy and enforces nothing, which it says every time.
	DryRun bool
	// Absent says that this node has no nft. It still keeps the policy, so that
	// it can refuse to start what it would have to filter.
	Absent bool
	// StatePath, when set, is where the policy is kept across a restart. The
	// node brings its workloads back without the server, and they must not come
	// back open.
	StatePath string
	// Resolvers are the DNS servers that a workload with external egress can reach.
	Resolvers []string
	// OwnResolver is the DNS server of this node, the only one that a workload without external
	// egress can reach. It answers such a workload for the a4s zone alone. Empty means none.
	OwnResolver string
	// Models is where this node has its model gateway, and invalid without one.
	Models netip.AddrPort
	// HostsPath, when set, is where the addresses of hosts are kept, see Learn.
	HostsPath string
	// Own lists the public addresses of this host, which are no part of the internet for its
	// containers. Default: those of its interfaces.
	Own func() []netip.Addr
	// Allocations lists what this node runs, or is about to.
	Allocations func() []FilteredAllocation
	// Services tells where workloads here reach a service that runs on other
	// nodes: under its name, and under those of its copies. Nil means that they do not.
	Services func(workload string) []netip.AddrPort
}

// FilteredAllocation is what has to be known about one allocation to judge who may
// connect to it.
type FilteredAllocation struct {
	ID       string
	Workload string
	Address  string
	// Port is where it serves. The firewall takes ports from the policy instead.
	Port int
	// Namespace is the path of its network namespace, and empty when it has
	// none at the moment.
	Namespace string
	// Models says that its goal lets it call language models.
	Models bool
}

// networked reports whether the allocation has a network to filter. One without an
// address was interrupted while it got its network: nothing was started in it, and nothing
// is before it has one.
func (a FilteredAllocation) networked() bool { return a.Namespace != "" && a.Address != "" }

// Firewall enforces network policy on the containers of this node.
//
// The rules of an allocation are in its own network namespace. Everything it
// sends or receives passes there, however the host connects its containers, and
// a container has no capability to change them. The host's own firewall is not
// involved: nothing here can lock an operator out, and reloading the host's
// rules does not open a workload.
type Firewall struct {
	config FirewallConfig
	// enter runs a function inside a network namespace, and source tells which
	// address the host uses to reach a container. Tests replace both.
	enter  func(namespace string, run func() error) error
	source func(address string) (string, error)

	mu     sync.Mutex
	policy control.CompiledPolicy
	// known says that this node was sent a policy at some time. Until then
	// there is nothing to enforce and nothing to take away.
	known bool
	// damaged is why the kept policy could not be read. Nobody can tell then
	// what has to be filtered.
	damaged error
	// admission is the same for Admits, which must not wait while rules are being
	// installed.
	admission atomic.Pointer[admission]
	// outside is what each container may look up about the world, see Asks. It must not wait
	// either.
	outside atomic.Pointer[map[netip.Addr]lookups]
	// learned are the addresses that names led to, by allocation, see Learn. The file with
	// them is behind while learnedChanged says so.
	learned        map[string][]learnedAddress
	learnedChanged bool
	// open is the same for whoever must not wait, and turns has the containers wait for
	// themselves.
	open  atomic.Pointer[map[openAddress]time.Time]
	turns sync.Map
	// installed is the script each namespace was last given, by allocation.
	installed map[string]string
}

// admission is what decides about callers on other nodes.
type admission struct {
	policy  control.CompiledPolicy
	damaged error
}

func NewFirewall(config FirewallConfig) *Firewall {
	if config.Command == "" {
		config.Command = "nft"
	}
	if config.Timeout <= 0 {
		config.Timeout = DefaultFirewallTimeout
	}
	if config.Own == nil {
		config.Own = publicAddresses
	}
	return &Firewall{
		config: config, enter: inNetworkNamespace, source: hostAddressTowards,
		installed: map[string]string{}, learned: map[string][]learnedAddress{},
	}
}

// Restore takes up the policy this node last accepted. Having none is normal.
// With a damaged one no workload is started until the server has sent it again.
func (f *Firewall) Restore(nodeID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	policy, err := f.read(nodeID)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		f.damaged = fmt.Errorf("network policy %s: %w", f.config.StatePath, err)
		f.admission.Store(&admission{damaged: f.damaged})
		return f.damaged
	}
	f.hold(policy)
	if err := f.restoreLearned(); err != nil {
		return err
	}
	if f.config.Allocations != nil {
		// What runs already asks for names at once, and not only after the first look at it.
		f.learnOutside(f.config.Allocations())
	}
	return nil
}

func (f *Firewall) hold(policy control.CompiledPolicy) {
	f.policy, f.known, f.damaged = policy, true, nil
	f.admission.Store(&admission{policy: policy})
}

func (f *Firewall) read(nodeID string) (control.CompiledPolicy, error) {
	var policy control.CompiledPolicy
	raw, err := os.ReadFile(f.config.StatePath)
	if err != nil {
		return policy, err
	}
	if err := json.Unmarshal(raw, &policy); err != nil {
		return policy, err
	}
	if policy.Node != nodeID {
		return policy, fmt.Errorf("it was compiled for node %q", policy.Node)
	}
	return policy, policy.Validate()
}

// Execute takes a policy from the server and enforces it on everything that
// runs here. It is confirmed only when all of it is in force.
func (f *Firewall) Execute(ctx context.Context, action control.Action) (control.Evidence, error) {
	if action.Kind != control.ActionApplyPolicy {
		return control.Evidence{}, fmt.Errorf("firewall does not support action kind %q", action.Kind)
	}
	if action.Policy == nil {
		return control.Evidence{}, fmt.Errorf("apply policy requires a compiled policy")
	}
	policy := *action.Policy
	if err := policy.Validate(); err != nil {
		return control.Evidence{}, err
	}
	if policy.Node != action.Node {
		return control.Evidence{}, fmt.Errorf("network policy was compiled for node %q", policy.Node)
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	observed := map[string]string{
		"fingerprint": policy.Fingerprint(),
		"workloads":   fmt.Sprint(len(policy.Workloads)),
	}
	evidence := control.Evidence{Kind: control.EvidencePolicyApplied, Target: action.Node, Observed: observed}
	if f.config.DryRun {
		// Said every time. A repeated answer without it would read as a policy
		// that has been in force since the rehearsal.
		observed["dry_run"] = "true"
		return evidence, nil
	}
	if err := f.keep(policy); err != nil {
		return control.Evidence{}, err
	}
	f.hold(policy)
	if f.config.Absent {
		// A fact about the host, and trying again changes nothing.
		evidence.Observed = map[string]string{"enforced": "false"}
		return evidence, nil
	}
	if err := f.sync(ctx); err != nil {
		return control.Evidence{}, err
	}
	observed["filtered"] = fmt.Sprint(f.filtered())
	return evidence, nil
}

func (f *Firewall) keep(policy control.CompiledPolicy) error {
	if f.config.StatePath == "" {
		return nil
	}
	raw, err := json.Marshal(policy)
	if err != nil {
		return fmt.Errorf("encode network policy: %w", err)
	}
	if err := writeAtomic(f.config.StatePath, raw); err != nil {
		return fmt.Errorf("keep network policy: %w", err)
	}
	return nil
}

// Protect puts an allocation's rules in place before its process starts, and
// gives the others the addresses they may now see. An error means that the
// process must not start: it would be open, or stand at an address that a
// neighbour still trusts because of who had it before.
func (f *Firewall) Protect(ctx context.Context, entry DesiredAllocation) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.config.DryRun {
		return nil
	}
	if f.damaged != nil {
		return fmt.Errorf("nobody can tell what to filter until the server is back: %w", f.damaged)
	}
	if !f.known {
		return nil
	}
	_, policed := f.policy.For(entry.Workload)
	if f.config.Absent {
		if policed {
			return fmt.Errorf("workload %q has a network policy, and this node has no firewall", entry.Workload)
		}
		return nil
	}
	// The namespace may be a new one under the old name.
	delete(f.installed, entry.ID)
	if err := f.sync(ctx); err != nil {
		return err
	}
	if policed && f.installed[entry.ID] == "" {
		return fmt.Errorf("allocation %q has no network to filter", entry.ID)
	}
	return nil
}

// Lead has an allocation answer on ports that none of its containers listens on, by leading
// them to one that does. The rules are in its own network namespace, like the others, and
// say nothing about who may connect: that is judged afterwards, for the port it arrives at.
func (f *Firewall) Lead(ctx context.Context, allocation string, leads []control.ServicePort) error {
	if len(leads) == 0 || f.config.DryRun {
		return nil
	}
	if f.config.Absent {
		return fmt.Errorf("allocation %q has a service on a port of another one, and this node has no nft to lead it there", allocation)
	}
	for _, each := range f.config.Allocations() {
		if each.ID == allocation && each.networked() {
			script, err := RenderLeads(each.Address, leads)
			if err != nil {
				return err
			}
			return f.install(ctx, each.Namespace, script)
		}
	}
	return fmt.Errorf("allocation %q has no network to lead ports in", allocation)
}

// leadTable is a table of its own, so that a policy can come and go beside it.
const leadTable = "a4s_ports"

// RenderLeads writes the rules that lead one port to another. The second chain is for an
// allocation that calls itself by its own name.
func RenderLeads(address string, leads []control.ServicePort) (string, error) {
	own, err := netip.ParseAddr(address)
	if err != nil || !own.Is4() {
		return "", fmt.Errorf("%q is not an IPv4 address", address)
	}
	var script strings.Builder
	fmt.Fprintf(&script, "add table ip %[1]s\ndelete table ip %[1]s\ntable ip %[1]s {\n", leadTable)
	for _, chain := range []struct{ hook, priority string }{{"prerouting", "-100"}, {"output", "-100"}} {
		fmt.Fprintf(&script, "\tchain %s {\n\t\ttype nat hook %s priority %s; policy accept;\n", chain.hook, chain.hook, chain.priority)
		for _, lead := range leads {
			fmt.Fprintf(&script, "\t\tip daddr %s tcp dport %d redirect to :%d\n", own, lead.Port, lead.To)
		}
		script.WriteString("\t}\n")
	}
	script.WriteString("}\n")
	return script.String(), nil
}

// Sync brings the rules of everything that runs here in line with the policy.
// It costs next to nothing when they already are.
func (f *Firewall) Sync(ctx context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.known || f.config.DryRun || f.config.Absent {
		return nil
	}
	return f.sync(ctx)
}

// Admits reports why a workload on another node may not connect to one here. Its
// connection arrives from this node itself, which the rules let through, so this
// is where it is judged. The caller is known by the word of its node, and from is
// the address of that node: a rule about addresses is about the machine the
// caller is on.
func (f *Firewall) Admits(caller, from, workload string, port int) error {
	held := f.admission.Load()
	if held == nil || f.config.DryRun {
		return nil
	}
	if held.damaged != nil {
		return fmt.Errorf("nobody can tell who may connect to %s until the server is back", workload)
	}
	rules, policed := held.policy.For(workload)
	if !policed {
		return nil
	}
	address, err := netip.ParseAddr(from)
	for _, opening := range rules.Ingress {
		if opening.Port != port {
			continue
		}
		if opening.Workload != "" {
			if opening.Workload == caller {
				return nil
			}
			continue
		}
		if prefix, bad := netip.ParsePrefix(opening.CIDR); bad == nil && err == nil && prefix.Contains(address.Unmap()) {
			return nil
		}
	}
	return fmt.Errorf("the network policy of %s does not let %s connect to port %d", workload, caller, port)
}

func (f *Firewall) learnOutside(allocations []FilteredAllocation) {
	outside := make(map[netip.Addr]lookups)
	for _, allocation := range allocations {
		address, err := netip.ParseAddr(allocation.Address)
		if err != nil {
			continue
		}
		rules, policed := f.policy.For(allocation.Workload)
		outside[address.Unmap()] = lookups{all: !policed || externalEgress(rules), hosts: hostOpenings(rules)}
	}
	f.outside.Store(&outside)
}

// Policed reports how many workloads the policy names.
func (f *Firewall) Policed() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.policy.Workloads)
}

func (f *Firewall) sync(ctx context.Context) error {
	if f.config.Allocations == nil {
		return nil
	}
	allocations := f.config.Allocations()
	f.learnOutside(allocations)
	addresses := map[string][]string{}
	present := map[string]bool{}
	for _, allocation := range allocations {
		present[allocation.ID] = allocation.networked()
		if address, err := netip.ParseAddr(allocation.Address); err == nil && address.Is4() {
			addresses[allocation.Workload] = append(addresses[allocation.Workload], address.String())
		}
	}
	for id := range f.installed {
		if !present[id] {
			delete(f.installed, id)
		}
	}
	for id := range f.learned {
		if _, there := present[id]; !there {
			delete(f.learned, id)
			f.learnedChanged = true
		}
	}
	defer f.publishOpen(allocations)
	defer func() {
		_ = f.keepLearned()
	}()
	// One namespace that cannot be changed must not leave the others outdated.
	var failures []error
	for _, allocation := range allocations {
		if !allocation.networked() {
			continue
		}
		script, err := f.script(allocation, addresses)
		if err == nil && f.installed[allocation.ID] != script {
			whole := script
			// The addresses of hosts come and go, and are no reason to write the rules again.
			if rules, _ := f.policy.For(allocation.Workload); len(hostOpenings(rules)) > 0 {
				whole += renderLearned(rules, f.learned[allocation.ID], time.Now())
			}
			if err = f.install(ctx, allocation.Namespace, whole); err == nil {
				f.installed[allocation.ID] = script
			}
		}
		if err != nil {
			failures = append(failures, fmt.Errorf("filter %q: %w", allocation.ID, err))
		}
	}
	return errors.Join(failures...)
}

func (f *Firewall) script(allocation FilteredAllocation, addresses map[string][]string) (string, error) {
	rules, policed := f.policy.For(allocation.Workload)
	if !policed {
		return unfilteredScript, nil
	}
	host, err := f.source(allocation.Address)
	if err != nil {
		return "", fmt.Errorf("find the address of this node: %w", err)
	}
	services := map[string][]netip.AddrPort{}
	for _, opening := range rules.Egress {
		if opening.Workload == "" || f.config.Services == nil {
			continue
		}
		if found := f.config.Services(opening.Workload); len(found) > 0 {
			services[opening.Workload] = found
		}
	}
	peers := RulePeers{Host: host, Resolvers: f.resolvers(rules), Addresses: addresses, Services: services, Own: f.config.Own()}
	if allocation.Models {
		peers.Models = f.config.Models
	}
	if len(hostOpenings(rules)) > 0 && f.config.OwnResolver == "" {
		return "", errors.New("its network policy names a host, which needs the DNS server of the node (--dns)")
	}
	return RenderRules(rules, peers)
}

// externalEgress reports whether a workload may connect to any address that is not a workload.
func externalEgress(rules control.WorkloadRules) bool {
	return slices.ContainsFunc(rules.Egress, func(opening control.Opening) bool { return opening.CIDR != "" })
}

// resolvers are the DNS servers that a workload can reach. The upstream servers of the host answer
// for every name, so a workload without external egress must not reach them directly either: a
// query is a way to send data out. Neither must one whose policy names a host, because this node
// has to see the answer. See Asks for the DNS server of this node.
func (f *Firewall) resolvers(rules control.WorkloadRules) []string {
	switch {
	case externalEgress(rules) && len(hostOpenings(rules)) == 0:
		return f.config.Resolvers
	case f.config.OwnResolver != "":
		return []string{f.config.OwnResolver}
	}
	return nil
}

func (f *Firewall) filtered() int {
	count := 0
	for _, script := range f.installed {
		if script != unfilteredScript {
			count++
		}
	}
	return count
}

// install feeds a script to nft inside a namespace. nft carries it out as one
// transaction, so there is no moment with half of the rules or with none.
func (f *Firewall) install(ctx context.Context, namespace, script string) error {
	ctx, cancel := context.WithTimeout(ctx, f.config.Timeout)
	defer cancel()
	return f.enter(namespace, func() error {
		command := exec.CommandContext(ctx, f.config.Command, "-f", "-")
		command.Stdin = strings.NewReader(script)
		var stderr bytes.Buffer
		command.Stderr = &stderr
		if err := command.Run(); err != nil {
			// nft reports the offending line on stderr, which is the only thing
			// that makes a rejected script debuggable.
			return fmt.Errorf("nft: %w: %s", err, strings.TrimSpace(stderr.String()))
		}
		return nil
	})
}

// Close writes down what the next node agent has to know.
func (f *Firewall) Close() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.keepLearned()
}

// unfilteredScript takes away what an earlier policy installed. The table is
// added first so that deleting it also succeeds where there is none.
const unfilteredScript = "add table inet " + firewallTable + "\ndelete table inet " + firewallTable + "\n"

// RulePeers is what a node knows about whoever the rules of an allocation are about.
type RulePeers struct {
	// Host is the address of this node as the allocation sees it.
	Host string
	// Resolvers are the DNS servers it can reach.
	Resolvers []string
	// Addresses are those of the copies here, by workload. Services are where a workload is
	// reached that runs on other nodes.
	Addresses map[string][]string
	Services  map[string][]netip.AddrPort
	// Models is the model gateway, if the allocation may use it.
	Models netip.AddrPort
	// Own are the public addresses of this host.
	Own []netip.Addr
}

// RenderRules writes the nftables script for one allocation's namespace.
//
// Two things hold for both directions. Loopback is open, which is the workload
// talking to itself. And an answer passes only as an answer: a packet of the
// side that opened a connection is judged every time, so taking a permission
// away also ends the connections it allowed.
func RenderRules(rules control.WorkloadRules, peers RulePeers) (string, error) {
	hostAddress, err := netip.ParseAddr(peers.Host)
	if err != nil || !hostAddress.Is4() {
		return "", fmt.Errorf("%q is not an IPv4 address of this node", peers.Host)
	}
	var in, out []string
	for _, opening := range rules.Ingress {
		if peer := match("saddr", opening, peers.Addresses); peer != "" {
			in = append(in, fmt.Sprintf("%s tcp dport %d accept", peer, opening.Port))
		}
	}
	var servers []string
	for _, resolver := range peers.Resolvers {
		if address, err := netip.ParseAddr(resolver); err == nil && address.Is4() {
			servers = append(servers, address.String())
		}
	}
	if len(servers) > 0 {
		out = append(out, "ip daddr "+anyOf(servers)+" udp dport 53 accept",
			"ip daddr "+anyOf(servers)+" tcp dport 53 accept")
	}
	if models := peers.Models; models.IsValid() && models.Addr().Is4() {
		out = append(out, fmt.Sprintf("ip daddr %s tcp dport %d accept", models.Addr(), models.Port()))
	}
	hosts := hostOpenings(rules)
	if len(hosts) > 0 {
		mark := hostMark(hosts)
		out = append(out, fmt.Sprintf("ct state established ct mark %#x accept", mark),
			fmt.Sprintf("ip daddr . tcp dport @%s ct mark set %#x accept", hostSet, mark))
	}
	for _, opening := range rules.Egress {
		if opening.Host != "" {
			continue
		}
		// Only the port of the service itself. This address belongs to the node,
		// so on any other port the workload would reach the node.
		for _, service := range peers.Services[opening.Workload] {
			if opening.Workload != "" && (opening.Port == 0 || opening.Port == int(service.Port())) {
				out = append(out, fmt.Sprintf("ip daddr %s tcp dport %d accept", service.Addr(), service.Port()))
			}
		}
		// Nor is the host a neighbour of its containers, although it has an address among them.
		// What it offers them there has a rule of its own.
		if bridge := ownWithin(opening, []netip.Addr{hostAddress}); len(bridge) > 0 && !slices.ContainsFunc(opening.Except, func(closed string) bool {
			prefix, err := netip.ParsePrefix(closed)
			return err == nil && prefix.Contains(hostAddress)
		}) {
			opening.Except = append(slices.Clone(opening.Except), bridge...)
		}
		if own := ownWithin(opening, peers.Own); len(own) > 0 {
			// What listens on this host may be hidden from the internet by a firewall in front
			// of it, which a container is behind. Its websites are not.
			opening.Except = append(slices.Clone(opening.Except), own...)
			out = append(out, "ip daddr "+anyOf(own)+" tcp dport { 80, 443 } accept")
		}
		peer := match("daddr", opening, peers.Addresses)
		switch {
		case peer == "":
		case opening.Port > 0:
			out = append(out, fmt.Sprintf("%s tcp dport %d accept", peer, opening.Port))
		default:
			out = append(out, peer+" accept")
		}
	}

	var script strings.Builder
	script.WriteString(unfilteredScript)
	fmt.Fprintf(&script, "table inet %s {\n", firewallTable)
	if len(hosts) > 0 {
		fmt.Fprintf(&script, "\tset %s {\n\t\ttype ipv4_addr . inet_service; flags timeout;\n\t}\n", hostSet)
	}
	chain := func(hook, loopback, last string, rules ...string) {
		fmt.Fprintf(&script, "\tchain %s {\n\t\ttype filter hook %s priority 0; policy drop;\n", hook, hook)
		for _, rule := range append([]string{
			loopback + " \"lo\" accept",
			"ct state established ct direction reply accept",
			"ct state related accept",
		}, append(rules, last)...) {
			script.WriteString("\t\t" + rule + "\n")
		}
		script.WriteString("\t}\n")
	}
	// The node reaches its own containers: that is where probes and the gateway
	// come from. What is refused is counted, for whoever looks for the reason.
	chain("input", "iifname", "counter drop",
		append([]string{"ip saddr " + hostAddress.String() + " accept"}, in...)...)
	// The workload is told at once, instead of waiting for an answer.
	chain("output", "oifname", "counter reject with icmpx type admin-prohibited", out...)
	script.WriteString("}\n")
	return script.String(), nil
}

// ownWithin lists the addresses of this host in a range that is opened on every port. Whoever
// names a port or the address itself means it.
func ownWithin(opening control.Opening, own []netip.Addr) []string {
	prefix, err := netip.ParsePrefix(opening.CIDR)
	if err != nil || opening.Port != 0 || prefix.IsSingleIP() {
		return nil
	}
	var within []string
	for _, address := range own {
		if prefix.Contains(address) {
			within = append(within, address.String())
		}
	}
	return within
}

// publicAddresses are the IPv4 addresses of this host that are on the internet.
func publicAddresses() []netip.Addr {
	assigned, err := net.InterfaceAddrs()
	if err != nil {
		return nil
	}
	var public []netip.Addr
	for _, each := range assigned {
		prefix, err := netip.ParsePrefix(each.String())
		if err != nil {
			continue
		}
		address := prefix.Addr().Unmap()
		if address.Is4() && address.IsGlobalUnicast() && !control.IsPrivateRange(netip.PrefixFrom(address, 32)) {
			public = append(public, address)
		}
	}
	return public
}

// match renders the peer of an opening. A workload without a copy on this node
// has no address, and an opening for nobody is no rule at all.
func match(field string, opening control.Opening, addresses map[string][]string) string {
	if opening.Workload != "" {
		peers := addresses[opening.Workload]
		if len(peers) == 0 {
			return ""
		}
		return "ip " + field + " " + anyOf(peers)
	}
	peer := "ip " + field + " " + opening.CIDR
	if len(opening.Except) > 0 {
		peer += " ip " + field + " != " + anyOf(opening.Except)
	}
	return peer
}

func anyOf(values []string) string {
	values = slices.Compact(slices.Sorted(slices.Values(values)))
	return "{ " + strings.Join(values, ", ") + " }"
}

// hostAddressTowards asks the routing table which address this host uses to
// reach a container. Nothing is sent: connecting a UDP socket only looks up the
// route. It holds for a bridge and for whatever else a CNI configuration makes.
func hostAddressTowards(address string) (string, error) {
	target, err := netip.ParseAddr(address)
	if err != nil {
		return "", err
	}
	conn, err := net.DialUDP("udp4", nil, net.UDPAddrFromAddrPort(netip.AddrPortFrom(target, 9)))
	if err != nil {
		return "", err
	}
	defer conn.Close()
	local, err := netip.ParseAddrPort(conn.LocalAddr().String())
	if err != nil {
		return "", err
	}
	return local.Addr().Unmap().String(), nil
}
