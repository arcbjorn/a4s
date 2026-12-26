package control

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/netip"
	"slices"
	"sort"
)

// NetworkPolicy is the typed network intent for one workload.
//
// It is deliberately not a rule list. An agent proposing raw nftables rules
// would be proposing arbitrary kernel configuration, and no reviewer could tell
// an intended rule from a mistake. Declaring intent in terms a4s understands
// means the kernel can check it and the node can compile it, so the thing that
// gets authorized is the thing a human can reason about.
//
// What a4s itself requires is always open: the workload talking to itself, the
// node it runs on connecting to it, for probes and for the gateway, and the
// node's resolvers. Rules with a port are about TCP.
type NetworkPolicy struct {
	// Workload names what this policy applies to.
	Workload string `json:"workload"`
	// Ingress lists who may connect to this workload. An empty list denies all
	// inbound traffic, which is the correct default: a workload nobody declared
	// a caller for should not be reachable.
	Ingress []IngressRule `json:"ingress,omitempty"`
	// Egress lists where this workload may connect. An empty list denies all
	// outbound traffic except what a4s itself requires.
	Egress []EgressRule `json:"egress,omitempty"`
}

// IngressRule permits inbound traffic from one source.
type IngressRule struct {
	// FromWorkload permits the copies of a named a4s workload that run on the
	// same node. This is the common case, and it is expressed by name rather
	// than by address so the rule survives replacement and rescheduling. A copy
	// on another node arrives through the gateway.
	FromWorkload string `json:"from_workload,omitempty"`
	// FromCIDR permits a literal network range, for traffic that does not
	// originate from an a4s workload.
	FromCIDR string `json:"from_cidr,omitempty"`
	// Port is the destination port being opened. Zero means every port the
	// workload declares, which is narrower than it sounds: a workload declares
	// exactly one.
	Port int `json:"port,omitempty"`
}

// EgressRule permits outbound traffic to one destination.
type EgressRule struct {
	// ToWorkload permits connecting to the copies of a named a4s workload that
	// run on the same node.
	ToWorkload string `json:"to_workload,omitempty"`
	// ToCIDR permits a literal destination range. A range wider than a private
	// one does not include it: "anywhere" means the internet, and an address
	// inside the machine room has to be named.
	ToCIDR string `json:"to_cidr,omitempty"`
	// Port is the destination port. Zero means any port, which is why a rule
	// naming a CIDR without a port is refused for anything but a private range.
	Port int `json:"port,omitempty"`
	// AnyPort says that no port was left out by mistake, and opens every one of a range
	// outside of private networks, for every protocol.
	AnyPort bool `json:"any_port,omitempty"`
}

// Validate checks that a policy is expressible and safe to compile.
func (p NetworkPolicy) Validate() error {
	if p.Workload == "" {
		return fmt.Errorf("network policy requires a workload")
	}
	for index, rule := range p.Ingress {
		if rule.FromWorkload == "" && rule.FromCIDR == "" {
			return fmt.Errorf("ingress rule %d names no source", index)
		}
		if rule.FromWorkload != "" && rule.FromCIDR != "" {
			// A rule with two sources is ambiguous about what it permits, and
			// the compiled output would silently pick one.
			return fmt.Errorf("ingress rule %d names both a workload and a CIDR", index)
		}
		if rule.FromCIDR != "" {
			if _, err := parseIPv4Prefix(rule.FromCIDR); err != nil {
				return fmt.Errorf("ingress rule %d: %w", index, err)
			}
		}
		if rule.Port < 0 || rule.Port > 65535 {
			return fmt.Errorf("ingress rule %d has port %d outside 0-65535", index, rule.Port)
		}
	}
	for index, rule := range p.Egress {
		if rule.ToWorkload == "" && rule.ToCIDR == "" {
			return fmt.Errorf("egress rule %d names no destination", index)
		}
		if rule.ToWorkload != "" && rule.ToCIDR != "" {
			return fmt.Errorf("egress rule %d names both a workload and a CIDR", index)
		}
		if rule.ToCIDR != "" {
			prefix, err := parseIPv4Prefix(rule.ToCIDR)
			if err != nil {
				return fmt.Errorf("egress rule %d: %w", index, err)
			}
			if rule.Port == 0 && !rule.AnyPort && !privatePrefix(prefix) {
				return fmt.Errorf("egress rule %d requires a port outside private IPv4 ranges, or any_port", index)
			}
		}
		if rule.AnyPort && (rule.Port != 0 || rule.ToCIDR == "") {
			return fmt.Errorf("egress rule %d has any_port, which is for a range without a port", index)
		}
		if rule.Port < 0 || rule.Port > 65535 {
			return fmt.Errorf("egress rule %d has port %d outside 0-65535", index, rule.Port)
		}
	}
	return nil
}

// A private address within a broader prefix does not make the entire
// destination private. Check containment of the full range.
func privatePrefix(prefix netip.Prefix) bool {
	for _, block := range [...]netip.Prefix{
		netip.MustParsePrefix("10.0.0.0/8"),
		netip.MustParsePrefix("172.16.0.0/12"),
		netip.MustParsePrefix("192.168.0.0/16"),
	} {
		if prefix.Bits() >= block.Bits() && block.Contains(prefix.Addr()) {
			return true
		}
	}
	return false
}

// parseIPv4Prefix refuses anything that is not a well-formed IPv4 prefix.
//
// A malformed CIDR compiled into a rule set is not a syntax error the kernel
// catches later: nft would reject the rules, and the workload could not start.
func parseIPv4Prefix(value string) (netip.Prefix, error) {
	prefix, err := netip.ParsePrefix(value)
	if err != nil {
		return netip.Prefix{}, fmt.Errorf("%q is not a valid CIDR", value)
	}
	// Is4 rather than a To4 conversion: an IPv4-mapped IPv6 prefix such as
	// ::ffff:10.0.0.0/104 converts cleanly, renders as an ip6 address, and
	// makes nft reject the script. Allocations are addressed by IPv4, so
	// anything else would never match.
	if !prefix.Addr().Is4() {
		return netip.Prefix{}, fmt.Errorf("%q is not an IPv4 CIDR", value)
	}
	return prefix, nil
}

// canonicalIPv4 returns an address in canonical dotted form, or an error for
// anything else. Addresses come from node evidence and are rendered into
// zones and routes verbatim, so nothing but an address may pass.
func canonicalIPv4(value string) (string, error) {
	address, err := netip.ParseAddr(value)
	if err != nil || !address.Is4() {
		return "", fmt.Errorf("%q is not an IPv4 address", value)
	}
	return address.String(), nil
}

// innerRanges are the addresses that are not the internet: private networks, the
// tailnet, and link-local, where cloud providers answer with credentials.
var innerRanges = []netip.Prefix{
	netip.MustParsePrefix("10.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("169.254.0.0/16"),
	netip.MustParsePrefix("172.16.0.0/12"),
	netip.MustParsePrefix("192.168.0.0/16"),
}

// IsPrivateRange reports whether a range is one that a policy for the internet
// leaves out.
func IsPrivateRange(prefix netip.Prefix) bool {
	return slices.ContainsFunc(innerRanges, func(inner netip.Prefix) bool {
		return inner.Bits() <= prefix.Bits() && inner.Contains(prefix.Addr())
	})
}

// InnerWithin lists the inner ranges a wider range happens to cover, which a rule for the
// wider one leaves out.
func InnerWithin(prefix netip.Prefix) []string {
	var within []string
	for _, inner := range innerRanges {
		if prefix.Bits() < inner.Bits() && prefix.Contains(inner.Addr()) {
			within = append(within, inner.String())
		}
	}
	return within
}

// PolicyFormat is the version of CompiledPolicy a node has to understand. It
// changes when a node that ignored the difference would open too much.
const PolicyFormat = 1

// CompiledPolicy is what one node has to enforce: for each workload that has a
// policy, who may connect to it and where it may connect.
//
// It says nothing about how. The node turns it into rules for the containers it
// runs, and fills in the two things only it knows: the addresses it gave them,
// and its own. So an address never goes stale on its way through the control
// plane, no other node's address can be mistaken for a local one, and what the
// server signs is a permission and not a script that runs as root.
type CompiledPolicy struct {
	Format int `json:"format"`
	// Node names the node this policy was compiled for.
	Node string `json:"node"`
	// Workloads is every workload with a policy, also those that do not run on
	// this node. One that is placed here later is then filtered from its start.
	Workloads []WorkloadRules `json:"workloads"`
}

// WorkloadRules is everything one workload may do. Without an opening it is
// denied all that a4s itself does not require.
type WorkloadRules struct {
	Workload string    `json:"workload"`
	Ingress  []Opening `json:"ingress,omitempty"`
	Egress   []Opening `json:"egress,omitempty"`
}

// Opening is one permission. The peer is the copies of a workload on the same
// node, or an address range.
type Opening struct {
	Workload string `json:"workload,omitempty"`
	CIDR     string `json:"cidr,omitempty"`
	// Except lists parts of the range that stay closed.
	Except []string `json:"except,omitempty"`
	// Port is the TCP port. Zero means everything, and is only for egress.
	Port int `json:"port,omitempty"`
}

// CompilePolicies turns typed intent into what one node has to enforce. It
// depends on the goals alone, so placing or losing a copy changes nothing.
func CompilePolicies(world World, ports map[string]int,
	policies []NetworkPolicy, node string) (CompiledPolicy, error) {

	compiled := CompiledPolicy{Format: PolicyFormat, Node: node, Workloads: []WorkloadRules{}}
	for _, policy := range policies {
		if err := policy.Validate(); err != nil {
			return CompiledPolicy{}, err
		}
		rules := WorkloadRules{Workload: policy.Workload}
		for _, rule := range policy.Ingress {
			opening := Opening{Workload: rule.FromWorkload, Port: rule.Port}
			if opening.Port == 0 {
				opening.Port = ports[policy.Workload]
				if opening.Port <= 0 || opening.Port > 65535 {
					return CompiledPolicy{}, fmt.Errorf("ingress for %q needs a declared port", policy.Workload)
				}
			}
			if rule.FromCIDR != "" {
				prefix, err := parseIPv4Prefix(rule.FromCIDR)
				if err != nil {
					return CompiledPolicy{}, err
				}
				opening.CIDR = prefix.Masked().String()
			}
			rules.Ingress = append(rules.Ingress, opening)
		}
		for _, rule := range policy.Egress {
			opening := Opening{Workload: rule.ToWorkload, Port: rule.Port}
			if rule.ToCIDR != "" {
				prefix, err := parseIPv4Prefix(rule.ToCIDR)
				if err != nil {
					return CompiledPolicy{}, err
				}
				opening.CIDR, opening.Except = prefix.Masked().String(), InnerWithin(prefix.Masked())
			}
			rules.Egress = append(rules.Egress, opening)
		}
		compiled.Workloads = append(compiled.Workloads, rules)
	}
	sort.Slice(compiled.Workloads, func(i, j int) bool {
		return compiled.Workloads[i].Workload < compiled.Workloads[j].Workload
	})
	return compiled, nil
}

// Validate checks a policy before a node acts on it. The node renders these
// values into rules, so nothing but a range, a name, and a port may pass.
func (c CompiledPolicy) Validate() error {
	if c.Format != PolicyFormat {
		return fmt.Errorf("network policy has format %d, and this version enforces format %d", c.Format, PolicyFormat)
	}
	seen := make(map[string]bool, len(c.Workloads))
	for _, rules := range c.Workloads {
		if rules.Workload == "" || seen[rules.Workload] {
			return fmt.Errorf("network policy needs one entry with a name per workload, got %q", rules.Workload)
		}
		seen[rules.Workload] = true
		for _, opening := range rules.Ingress {
			if err := opening.validate(); err != nil {
				return fmt.Errorf("ingress of %q: %w", rules.Workload, err)
			}
			if opening.Port == 0 {
				return fmt.Errorf("ingress of %q names no port", rules.Workload)
			}
		}
		for _, opening := range rules.Egress {
			if err := opening.validate(); err != nil {
				return fmt.Errorf("egress of %q: %w", rules.Workload, err)
			}
		}
	}
	return nil
}

func (o Opening) validate() error {
	if (o.Workload == "") == (o.CIDR == "") {
		return fmt.Errorf("an opening names either a workload or a range")
	}
	if o.Port < 0 || o.Port > 65535 {
		return fmt.Errorf("port %d is outside 0-65535", o.Port)
	}
	ranges := o.Except
	if o.CIDR != "" {
		ranges = append([]string{o.CIDR}, o.Except...)
	} else if len(o.Except) > 0 {
		return fmt.Errorf("only a range has exceptions")
	}
	for _, value := range ranges {
		if _, err := parseIPv4Prefix(value); err != nil {
			return err
		}
	}
	return nil
}

// For returns the rules of one workload, and whether it has a policy at all.
func (c CompiledPolicy) For(workload string) (WorkloadRules, bool) {
	for _, rules := range c.Workloads {
		if rules.Workload == workload {
			return rules, true
		}
	}
	return WorkloadRules{}, false
}

// Fingerprint digests the policy, so that the server can tell a node that
// enforces the current one from a node that does not.
func (c CompiledPolicy) Fingerprint() string {
	// Strings, numbers, and slices of them always encode.
	raw, _ := json.Marshal(c)
	return digestOf(string(raw))
}

// digestOf is the shared content digest used for change detection.
func digestOf(content string) string {
	sum := sha256.Sum256([]byte(content))
	return hex.EncodeToString(sum[:])
}
