package control

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/netip"
	"regexp"
	"slices"
	"sort"
	"strings"
)

// NetworkPolicy lists the connections of a workload. All others are denied, except
// connections of the workload to itself, from its node, and to the name server of the node.
//
// It is deliberately not a list of nftables rules. A reviewer could not tell an intended rule
// from a mistake, and the kernel could not check it. Declared intent can be checked by the
// kernel and compiled by the node.
//
// Rules with a port are about TCP.
type NetworkPolicy struct {
	// Name of the workload that the policy applies to. Default, and only accepted value: the
	// workload of the goal.
	Workload string `json:"workload"`
	// Sources that may connect to the workload. Default: none.
	Ingress []IngressRule `json:"ingress,omitempty"`
	// Destinations that the workload may connect to. Default: none.
	Egress []EgressRule `json:"egress,omitempty"`
}

// IngressRule allows connections from one source. Exactly one of `from_workload` and
// `from_cidr` is required.
type IngressRule struct {
	// Workload whose replicas may connect, on any node.
	FromWorkload string `json:"from_workload,omitempty"`
	// IPv4 range that may connect, such as `192.0.2.0/24`. For a workload on another node,
	// the address of that node counts.
	FromCIDR string `json:"from_cidr,omitempty"`
	// TCP port to open. Default: the port of the workload.
	Port int `json:"port,omitempty"`
}

// EgressRule allows connections to one destination. Exactly one of `to_workload`, `to_host` and
// `to_cidr` is required.
type EgressRule struct {
	// Workload to connect to. If it has a network policy, its `ingress` must allow the
	// connection too.
	ToWorkload string `json:"to_workload,omitempty"`
	// Host name on the internet to connect to, such as `api.github.com`, or `*.example.com` for
	// all names below a domain. Requires Port. The node opens the addresses that its DNS server
	// returns for the name. Other names on the same address, as on a CDN, are then reachable
	// too.
	ToHost string `json:"to_host,omitempty"`
	// IPv4 range to connect to. `0.0.0.0/0` is the internet: a wide range excludes the
	// private, tailnet (`100.64.0.0/10`) and link-local addresses in it. Allow those with a
	// range of their own.
	ToCIDR string `json:"to_cidr,omitempty"`
	// TCP port to connect to. Default: any port. A host name requires Port. A range outside
	// `10.0.0.0/8`, `172.16.0.0/12` and `192.168.0.0/16` requires Port or AnyPort.
	Port int `json:"port,omitempty"`
	// Allows all ports and protocols of ToCIDR. A range then excludes the public addresses on
	// the interfaces of the node, except their TCP ports 80 and 443. Cannot be combined with Port. Default:
	// `false`.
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
		destinations := 0
		for _, destination := range []string{rule.ToWorkload, rule.ToHost, rule.ToCIDR} {
			if destination != "" {
				destinations++
			}
		}
		if destinations == 0 {
			return fmt.Errorf("egress rule %d names no destination", index)
		}
		if destinations > 1 {
			return fmt.Errorf("egress rule %d names more than one of a workload, a host and a CIDR", index)
		}
		if rule.ToHost != "" {
			if err := validateHostRule(rule.ToHost); err != nil {
				return fmt.Errorf("egress rule %d: %w", index, err)
			}
			if rule.Port == 0 {
				return fmt.Errorf("egress rule %d requires a port for host %q", index, rule.ToHost)
			}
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

var hostPattern = regexp.MustCompile(`^(?:[a-z0-9_](?:[a-z0-9_-]{0,61}[a-z0-9])?\.)+[a-z](?:[a-z0-9-]{0,61}[a-z0-9])$`)

// validateHostName checks a name on the internet, in lower case.
func validateHostName(name string) error {
	if len(name) > 253 || !hostPattern.MatchString(name) {
		return fmt.Errorf("%q is not a host name like api.example.com", name)
	}
	for _, own := range []string{ServiceDomain, ClusterDomain} {
		if strings.HasSuffix("."+name, "."+own) {
			return fmt.Errorf("%q is a name inside a4s; use to_workload", name)
		}
	}
	return nil
}

func validateHostRule(host string) error {
	name, wildcard := strings.CutPrefix(host, "*.")
	if err := validateHostName(name); err != nil {
		return err
	}
	if wildcard && !strings.Contains(name, ".") {
		return fmt.Errorf("%q covers a whole top-level domain", host)
	}
	return nil
}

// HostMatches reports whether a name is what a rule for a host is about. A rule for *.example.com
// is about every name below example.com and not about example.com itself.
func HostMatches(rule, name string) bool {
	name = strings.TrimSuffix(strings.ToLower(name), ".")
	if domain, wildcard := strings.CutPrefix(rule, "*"); wildcard {
		return len(name) > len(domain) && strings.HasSuffix(name, domain)
	}
	return name == rule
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
	// Host is a name on the internet, or *. and a domain. Only for egress.
	Host string `json:"host,omitempty"`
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
			opening := Opening{Workload: rule.ToWorkload, Host: rule.ToHost, Port: rule.Port}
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
			if opening.Port == 0 || opening.Host != "" {
				return fmt.Errorf("ingress of %q names no port, or a host", rules.Workload)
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
	if o.Host != "" {
		if o.Workload != "" || o.CIDR != "" || len(o.Except) > 0 || o.Port < 1 || o.Port > 65535 {
			return fmt.Errorf("an opening for a host has a port and nothing else")
		}
		return validateHostRule(o.Host)
	}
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
