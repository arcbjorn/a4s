package control

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net"
	"slices"
	"sort"
	"strconv"
	"strings"
)

// ServiceDomain is the suffix under which a4s service names resolve.
//
// A dedicated suffix keeps a4s names from colliding with public DNS: a
// workload called "api" resolves as api.a4s.internal, so a lookup that escapes
// to the public resolver fails rather than silently reaching a stranger's host.
const ServiceDomain = "a4s.internal"

// ClusterDomain is where the further names of a workload are, see ServiceAlias. It is what
// Kubernetes uses, so that apps that were written for it find each other.
const ClusterDomain = "cluster.local"

// ResolvedEndpoint is one address a caller on a specific node should dial.
//
// It differs from Endpoint in that it has already been translated for the
// caller's vantage point. An allocation address is only meaningful on the node
// that owns it, so a caller elsewhere gets the owning node instead. The caller's
// node carries the connection there and names the service it is for.
type ResolvedEndpoint struct {
	// Address and Port are what is dialed: the allocation itself on its own
	// node, and the service gateway of its node from any other.
	Address string `json:"address"`
	Port    int    `json:"port"`
	// Allocation and Node name what is ultimately being reached, so an
	// operator debugging a resolution can see past the forwarding hop.
	Allocation string `json:"allocation"`
	Node       string `json:"node"`
	// Local reports whether this endpoint is on the caller's own node. A local
	// endpoint is dialed directly, which is both faster and one less component
	// that can fail.
	Local bool `json:"local"`
	// ServicePort is the port the service has under its name, where that is not
	// Port. Callers never see the port of a gateway.
	ServicePort int `json:"service_port,omitempty"`
}

// HostPort renders the endpoint as a dialable address.
func (e ResolvedEndpoint) HostPort() string {
	return net.JoinHostPort(e.Address, strconv.Itoa(e.Port))
}

// ServiceName renders a workload's fully qualified internal name.
func ServiceName(workload string) string {
	return workload + "." + ServiceDomain
}

// ParseServiceName extracts the workload from a fully qualified internal name.
//
// A bare workload name is accepted too, so a caller that already knows it is
// talking about an a4s service does not have to append the suffix.
func ParseServiceName(name string) (string, bool) {
	name = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(name)), ".")
	if name == "" {
		return "", false
	}
	if suffix := "." + ServiceDomain; strings.HasSuffix(name, suffix) {
		// Two labels are a copy of a workload. Any others are no name of a4s, and treating
		// them as one would resolve something nobody declared.
		service := strings.TrimSuffix(name, suffix)
		_, _, ok := SplitReplicaName(service)
		return service, ok
	}
	if strings.Contains(name, ".") {
		return "", false
	}
	return name, true
}

// Resolve answers where a caller on the given node should send traffic for a
// service.
//
// Endpoints on the caller's own node are returned first and dialed directly.
// Everything else is reached through the owning node's service gateway, because
// an allocation address assigned by CNI is only routable on the node that
// assigned it. That indirection is what makes a service name mean the same thing
// from anywhere in the cluster.
//
// A node that cannot be reached, or cannot prove who it is, contributes no
// endpoints. Returning an address that cannot be dialed would turn a resolvable
// name into a connection timeout, which is strictly worse than an honest empty
// answer.
func Resolve(world World, ports map[string]int, workload, fromNode string) []ResolvedEndpoint {
	service, known := BuildDirectory(world, ports)[workload]
	if !known {
		return nil
	}
	return resolveFrom(world, service, fromNode)
}

// resolveFrom is Resolve for a service that was looked up already.
func resolveFrom(world World, service Service, fromNode string) []ResolvedEndpoint {
	resolved := make([]ResolvedEndpoint, 0, len(service.Endpoints))
	for _, endpoint := range service.Endpoints {
		if endpoint.Node == fromNode {
			resolved = append(resolved, ResolvedEndpoint{
				Address: endpoint.Address, Port: endpoint.Port,
				Allocation: endpoint.Allocation, Node: endpoint.Node, Local: true,
			})
			continue
		}
		node, ok := world.Nodes[endpoint.Node]
		if !ok || !node.servesOthers() {
			// Nothing off-node can reach this allocation, so it is not an
			// endpoint from here even though it is serving.
			continue
		}
		resolved = append(resolved, ResolvedEndpoint{
			Address: node.Address, Port: node.GatewayPort,
			Allocation: endpoint.Allocation, Node: endpoint.Node,
			ServicePort: endpoint.Port,
		})
	}

	// Local endpoints first, then a stable order, so a caller prefers the
	// instance on its own node and repeated lookups agree.
	sort.SliceStable(resolved, func(i, j int) bool {
		if resolved[i].Local != resolved[j].Local {
			return resolved[i].Local
		}
		return resolved[i].Allocation < resolved[j].Allocation
	})
	return resolved
}

// ResolveName answers a fully qualified internal name.
func ResolveName(world World, ports map[string]int, name, fromNode string) ([]ResolvedEndpoint, error) {
	workload, ok := ParseServiceName(name)
	if !ok {
		return nil, fmt.Errorf("%q is not an a4s service name", name)
	}
	return Resolve(world, ports, workload, fromNode), nil
}

// ServicePeer is what one node has to know about another to carry connections to
// it, and to tell that a connection is from it.
type ServicePeer struct {
	// Address and Port are where its service gateway listens. Both are empty for
	// a node that only calls others.
	Address string `json:"address,omitempty"`
	Port    int    `json:"port,omitempty"`
	// Identity is the public key the node enrolled with.
	Identity string `json:"identity"`
}

// servesOthers reports whether callers on other nodes can reach this one.
func (n *Node) servesOthers() bool {
	return n.Address != "" && n.GatewayPort > 0 && n.Identity != "" && !n.ResolverMissing
}

// carries reports whether one node can connect its workloads, and its gateway, to
// copies on another. A node always reaches its own.
func (w World) carries(from, to string) bool {
	if from == to {
		return true
	}
	caller, owner := w.Nodes[from], w.Nodes[to]
	return caller != nil && caller.Identity != "" && !caller.ResolverMissing &&
		owner != nil && owner.servesOthers()
}

// servicePeers lists the nodes that may connect to each other. A node that is out
// of contact with the server stays on it: the server not seeing it is no reason
// to end what its workloads are doing. One that was retired is gone.
func servicePeers(world World) map[string]ServicePeer {
	peers := make(map[string]ServicePeer, len(world.Nodes))
	reachable := false
	for id, node := range world.Nodes {
		if node.Identity == "" || node.Absent {
			continue
		}
		peer := ServicePeer{Identity: node.Identity}
		if node.Address != "" && node.GatewayPort > 0 {
			peer.Address, peer.Port, reachable = node.Address, node.GatewayPort, true
		}
		peers[id] = peer
	}
	if !reachable {
		// Nobody takes connections, so there is nobody to authenticate.
		return nil
	}
	return peers
}

// ServiceZone is the complete set of names a node's resolver should answer, and
// the nodes it exchanges connections with.
//
// It is built from the same directory the gateway consumes, so a name resolves
// exactly when the route layer would also route it. Two independently derived
// views would eventually disagree, and a name that resolves to an instance the
// gateway will not serve is worse than one that does not resolve at all.
type ServiceZone struct {
	// Node is the vantage point this zone was built for.
	Node string `json:"node"`
	// Records maps a fully qualified name to its resolved endpoints.
	Records map[string][]ResolvedEndpoint `json:"records"`
	// Aliases maps the further names of workloads to the workload.
	Aliases map[string]string `json:"aliases,omitempty"`
	// Peers are the nodes that carry connections for each other, by id. This node
	// is one of them, which tells it where to listen.
	Peers map[string]ServicePeer `json:"peers,omitempty"`
	// Gateways lists, by workload, the other nodes whose gateway serves a route to
	// it, for the workloads with a copy here. A gateway passes requests of anybody
	// on, so no network policy says who may, and this does.
	Gateways map[string][]string `json:"gateways,omitempty"`
}

// Fingerprint is a stable digest of everything the zone publishes.
//
// It exists so a publisher can tell whether a node's resolver already holds the
// current view. Comparing digests rather than republishing unconditionally
// keeps an unchanged cluster from generating a zone update every round.
func (z ServiceZone) Fingerprint() string {
	names := make([]string, 0, len(z.Records))
	for name := range z.Records {
		names = append(names, name)
	}
	sort.Strings(names)

	hash := sha256.New()
	fmt.Fprintf(hash, "node=%s\n", z.Node)
	for _, name := range names {
		fmt.Fprintf(hash, "%s\n", name)
		for _, endpoint := range z.Records[name] {
			fmt.Fprintf(hash, "  %s %s %s\n",
				endpoint.HostPort(), endpoint.Allocation, endpoint.Node)
			if endpoint.ServicePort > 0 {
				fmt.Fprintf(hash, "  as %d\n", endpoint.ServicePort)
			}
		}
	}
	for _, name := range sortedNames(z.Aliases) {
		fmt.Fprintf(hash, "alias=%q %q\n", name, z.Aliases[name])
	}
	for _, id := range sortedNames(z.Peers) {
		peer := z.Peers[id]
		fmt.Fprintf(hash, "peer=%q %q %d %q\n", id, peer.Address, peer.Port, peer.Identity)
	}
	for _, workload := range sortedNames(z.Gateways) {
		fmt.Fprintf(hash, "gateways=%q %q\n", workload, z.Gateways[workload])
	}
	return hex.EncodeToString(hash.Sum(nil))
}

// BuildServiceZone renders every service name resolvable from one node.
func BuildServiceZone(world World, ports map[string]int, fromNode string) ServiceZone {
	return serviceZone(world, BuildDirectory(world, ports), servicePeers(world), fromNode)
}

// serviceZone is BuildServiceZone with what is the same for every node.
func serviceZone(world World, directory map[string]Service, peers map[string]ServicePeer, fromNode string) ServiceZone {
	zone := ServiceZone{
		Node: fromNode, Records: make(map[string][]ResolvedEndpoint, len(directory)),
		Peers: peers,
	}
	for workload, service := range directory {
		endpoints := resolveFrom(world, service, fromNode)
		if len(endpoints) == 0 {
			// A name with no reachable endpoint is omitted rather than
			// published empty, so a caller gets NXDOMAIN instead of a
			// successful lookup it cannot connect to.
			continue
		}
		zone.Records[ServiceName(workload)] = endpoints
	}
	return zone
}

// serviceAliases collects the further names of all workloads.
func serviceAliases(goals []Goal) map[string]string {
	var aliases map[string]string
	for _, goal := range goals {
		for _, service := range goal.Workload.Services {
			if aliases == nil {
				aliases = make(map[string]string)
			}
			aliases[service.Name] = goal.Workload.Name
			if service.Replicas == "" {
				continue
			}
			for replica := range goal.Workload.Replicas {
				// A copy finds out what it is called from its host name, which is the second one.
				for _, name := range []string{service.Replicas, goal.Workload.Name} {
					aliases[AllocationID(name, replica)+"."+service.Name] = ReplicaName(goal.Workload.Name, replica)
				}
			}
		}
	}
	return aliases
}

// gatewaysTo lists, by workload, the other nodes whose gateway serves a route to what
// one node runs. One that the route has left may still have requests to pass on, and
// one that a goal names is let in before it is given the route.
//
// Whether a copy is ready makes no difference. The gateway is told which ones are,
// and a request that is on its way must not end because a measurement was missed.
func gatewaysTo(world World, goals []Goal, id string) map[string][]string {
	gateways := map[string][]string{}
	runs := make(map[string]bool)
	for _, held := range world.Allocations {
		if held.Node == id && held.Phase == AllocationRunning {
			runs[held.Workload] = true
		}
	}
	letIn := func(workload string, nodes ...string) {
		if !runs[workload] {
			return
		}
		for _, node := range nodes {
			if node != "" && node != id && !slices.Contains(gateways[workload], node) {
				gateways[workload] = append(gateways[workload], node)
			}
		}
	}
	for _, route := range world.Routes {
		letIn(route.Workload, append([]string{route.Node}, route.Leftover...)...)
	}
	for _, goal := range goals {
		if goal.Route != nil {
			letIn(goal.Workload.Name, goal.Route.Node)
		}
	}
	if len(gateways) == 0 {
		return nil
	}
	for _, nodes := range gateways {
		slices.Sort(nodes)
	}
	return gateways
}
