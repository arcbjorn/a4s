// Command emit-policy renders a representative set of firewall rules.
//
// It exists so the nftables check exercises what the node actually installs
// rather than a sample that could drift from it.
package main

import (
	"fmt"
	"net/netip"
	"os"

	"github.com/arcbjorn/a4s/control"
	"github.com/arcbjorn/a4s/node"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run() error {
	compiled, err := control.CompilePolicies(control.World{}, map[string]int{"api": 8000}, []control.NetworkPolicy{{
		Workload: "api",
		Ingress:  []control.IngressRule{{FromWorkload: "web"}, {FromCIDR: "0.0.0.0/0", Port: 9000}},
		Egress: []control.EgressRule{{ToWorkload: "db"}, {ToCIDR: "10.0.0.0/8", Port: 5432},
			{ToCIDR: "0.0.0.0/0", Port: 443}, {ToCIDR: "0.0.0.0/0", AnyPort: true}, {ToHost: "*.example.com", Port: 443}},
	}}, "alpha")
	if err != nil {
		return err
	}
	rules, _ := compiled.For("api")
	script, err := node.RenderRules(rules, node.RulePeers{Host: "10.42.0.1", Resolvers: []string{"10.42.0.1", "9.9.9.9"},
		Addresses: map[string][]string{"web": {"10.42.0.9", "10.42.0.7"}, "db": {"10.42.0.4"}},
		Services:  map[string][]netip.AddrPort{"db": {netip.MustParseAddrPort("10.43.0.1:5432"), netip.MustParseAddrPort("10.43.0.2:5432")}},
		Models:    netip.MustParseAddrPort("10.42.0.1:7470"), Own: []netip.Addr{netip.MustParseAddr("203.0.113.7")}})
	if err != nil {
		return err
	}
	fmt.Print(script)
	return nil
}
