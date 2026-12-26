package control

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"
)

// Fingerprint is a stable digest of everything a gateway is given for a route.
// It tells whether the gateway already has the current addresses and weights.
func (s RouteSnapshot) Fingerprint() string {
	raw, err := json.Marshal(s)
	if err != nil {
		// A snapshot is plain data and always encodes.
		return ""
	}
	digest := sha256.Sum256(raw)
	return hex.EncodeToString(digest[:])
}

// ObserveRoute adds to the evidence of a published route what the gateway was given.
func ObserveRoute(observed map[string]string, given RouteSnapshot) {
	observed["fingerprint"] = given.Fingerprint()
	if rules := RulesFingerprint(given.Block); rules != "" {
		observed["rules"] = rules
	}
	if login := LoginFingerprint(given.Login); login != "" {
		observed["login"] = login
	}
	if len(given.Aliases) > 0 {
		observed["aliases"] = joinAliases(given.Aliases)
	}
}

// ReachableAt reports whether a request through the gateway was answered, and
// recently enough to still say so.
func (r *Route) ReachableAt(now time.Time) bool {
	return r != nil && r.Reachable && now.Before(r.ReachableExpiresAt)
}

// routeSnapshot renders what the gateway on one node should have for a goal's
// route. The network agent proposes it and the kernel renders it again to
// authorize the proposal.
func routeSnapshot(goal Goal, world World, node string) RouteSnapshot {
	return snapshotRoute(world, WorkloadPorts([]Goal{goal}), &goal, Route{
		Host: goal.Route.Host, Path: goal.Route.Path, Workload: goal.Workload.Name,
		Port: goal.Route.Port, Exposure: goal.Route.Exposure, Node: node,
	})
}

// routeInstalled reports whether the gateway serving a goal's route was given
// the copies that are serving now. A copy that was replaced has a new address,
// so the same route on the same node can still be out of date.
//
// It is also out of date on another node than the one the goal names.
func routeInstalled(goal Goal, world World) bool {
	route := world.Routes[goal.Route.Key()]
	return routeCurrent(goal, world) && (goal.Route.Node == "" || goal.Route.Node == route.Node)
}

// routeCurrent is routeInstalled on whichever node serves the route now.
func routeCurrent(goal Goal, world World) bool {
	route := world.Routes[goal.Route.Key()]
	if route == nil || route.Workload != goal.Workload.Name {
		return false
	}
	wanted := routeSnapshot(goal, world, route.Node)
	return len(wanted.Endpoints) > 0 && route.Fingerprint == wanted.Fingerprint()
}

// routeServed reports whether a goal's route is what the goal asks for: the
// gateway has the current copies, a request through it is answered, and nothing
// the goal no longer asks for is still served.
func routeServed(goal Goal, world World) bool {
	if len(unwantedRoutes(goal, world)) > 0 {
		return false
	}
	return goal.Route == nil || routeInstalled(goal, world) &&
		world.Routes[goal.Route.Key()].ReachableAt(world.Now())
}

// routeNode picks the node whose gateway serves a route, or none if that cannot be
// done now. It is the one the goal names, and until that one can, the one that served
// the route before. Without a name it is the one serving the route already, as long as
// it is there and reaches a ready copy anywhere: a name in public DNS leads to that
// node. Otherwise it is the first by name with a copy of its own.
func routeNode(goal Goal, world World) string {
	serves := func(id string) bool {
		node := world.Nodes[id]
		return node != nil && node.Healthy && len(routeSnapshot(goal, world, id).Endpoints) > 0
	}
	if named := goal.Route.Node; named != "" {
		if serves(named) {
			return named
		}
		if route := routed(goal, world); route != nil && serves(route.Node) {
			return route.Node
		}
		return ""
	}
	now := world.Now()
	var nodes []string
	for _, allocation := range withoutSuperseded(world, goal).Allocations {
		if allocation.Workload == goal.Workload.Name && allocation.ReadyAt(now) {
			nodes = append(nodes, allocation.Node)
		}
	}
	if len(nodes) == 0 {
		return ""
	}
	if route := world.Routes[goal.Route.Key()]; route != nil {
		if slices.Contains(nodes, route.Node) || serves(route.Node) {
			return route.Node
		}
	}
	return slices.Min(nodes)
}

// staleRoute proposes the goal's route for a gateway that does not have it, or
// has it with copies that are not the ones serving now.
//
// A new route waits for every replica. One that is served already is brought up
// to date with whatever is ready, because until then the gateway sends requests
// to copies that are gone. With nothing ready it is left alone.
func staleRoute(goal Goal, world World) []Action {
	if goal.Route == nil || routeInstalled(goal, world) {
		return nil
	}
	if routed(goal, world) == nil && matchingReadyAllocations(goal, world) < goal.Workload.Replicas {
		return nil
	}
	node := routeNode(goal, world)
	if route := routed(goal, world); node == "" || route != nil && route.Node == node && routeCurrent(goal, world) {
		return nil
	}
	snapshot := routeSnapshot(goal, world, node)
	if len(snapshot.Endpoints) == 0 || checkLetIn(goal, world, snapshot, node) != nil {
		return nil
	}
	return []Action{{
		ID: "publish-" + goal.Workload.Name, Kind: ActionPublishRoute,
		Target: goal.Route.Key(), Workload: goal.Workload.Name, Node: node,
		Port: goal.Route.Port, Exposure: goal.Route.Exposure, Route: &snapshot,
	}}
}

// routeObstacle says why the node a goal names for its route cannot serve it. None of
// this passes by waiting for a copy, and no other node is taken instead: the name in
// DNS leads to this one, so a route elsewhere would only look as if it were served.
func routeObstacle(goal Goal, world World) error {
	if goal.Route == nil || goal.Route.Node == "" {
		return nil
	}
	id, why := goal.Route.Node, ""
	node := world.Nodes[id]
	switch {
	case node == nil || node.Absent:
		why = "which is not in the inventory"
	case !node.Healthy:
		why = "which is out of contact"
	case servingAllocations(goal, world) > 0 && len(routeSnapshot(goal, world, id).Endpoints) == 0:
		why = "whose gateway reaches no node with a copy that serves"
	default:
		return nil
	}
	if route := routed(goal, world); route != nil && route.Node != id {
		why += fmt.Sprintf("; node %q serves it until then", route.Node)
	}
	return fmt.Errorf("route %q is to be served by node %q, %s", goal.Route.Key(), id, why)
}

// checkServedFrom refuses to put a copy where the gateway that the goal names could
// not reach it. It would never get a request, and an update would end with it.
//
// A node that was retired reaches nothing. That is for routeObstacle to report, and
// no reason to leave the workload without its copies.
func checkServedFrom(goal Goal, world World, id string) error {
	if goal.Route == nil || goal.Route.Node == "" {
		return nil
	}
	gateway := world.Nodes[goal.Route.Node]
	if gateway == nil || gateway.Absent || world.carries(gateway.ID, id) {
		return nil
	}
	return fmt.Errorf("the gateway on node %q, which serves route %q, does not reach node %q",
		gateway.ID, goal.Route.Key(), id)
}

// checkLetIn refuses to give a gateway copies on other nodes only, while none of those
// nodes was told that this gateway may forward to it. Every request would be turned
// away there. One copy that takes them is enough: whoever is refused asks the next.
func checkLetIn(goal Goal, world World, snapshot RouteSnapshot, gateway string) error {
	for _, endpoint := range snapshot.Endpoints {
		if endpoint.Node == gateway ||
			world.Nodes[endpoint.Node].ZoneFingerprint == nodeZone(goal, world, endpoint.Node).Fingerprint() {
			return nil
		}
	}
	return fmt.Errorf("no node with a copy knows yet that the gateway on node %q forwards to it", gateway)
}

// routed returns the goal's route if it is already served for this workload.
func routed(goal Goal, world World) *Route {
	if route := world.Routes[goal.Route.Key()]; route != nil && route.Workload == goal.Workload.Name {
		return route
	}
	return nil
}

// unwantedRoutes proposes removing what a gateway still serves for this goal's
// workload although the goal does not ask for it: a host it no longer names,
// and its own host on a node the route has moved away from.
//
// What a node nobody can reach still serves is removed once it is back. A gateway that
// the route has left goes on until the next one answers, see handingOver.
func unwantedRoutes(goal Goal, world World) []Action {
	var actions []Action
	for _, host := range sortedNames(world.Routes) {
		route := world.Routes[host]
		if route.Workload != goal.Workload.Name {
			continue
		}
		nodes := slices.Clone(route.Leftover)
		if handingOver(goal, world, route) {
			nodes = nil
		}
		if goal.Route == nil || goal.Route.Key() != host {
			nodes = append(nodes, route.Node)
		}
		for _, id := range nodes {
			if node := world.Nodes[id]; node == nil || !node.Healthy {
				continue
			}
			actions = append(actions, Action{
				ID: "unpublish-" + host + "-" + id, Kind: ActionRemoveRoute,
				Target: host, Workload: goal.Workload.Name, Node: id,
			})
		}
	}
	return actions
}

// handoverTime is how much longer a gateway serves a route that a goal has moved to
// another node, once that one answers. A name in DNS is moved along, and whoever has
// looked it up before still comes to the old address for as long as that is remembered.
const handoverTime = 10 * time.Minute

// handingOver reports whether the gateways that a route has left are still needed,
// because the one it moved to does not answer yet, or has only just begun to. For a
// public host that takes until its name leads to the new node, which cannot get a
// certificate before.
//
// A goal that asks for something else than they serve does not need them. Where the goal
// names no node, the route followed its copies, no name is moved along, and they are done
// once the new one answers.
func handingOver(goal Goal, world World, route *Route) bool {
	if goal.Route == nil || goal.Route.Key() != route.Key() || goal.Route.Port != route.Port ||
		goal.Route.Exposure != route.Exposure || RulesFingerprint(goal.Route.Block) != route.Rules ||
		LoginFingerprint(goal.Route.Login) != route.Login || !slices.Equal(goal.Route.Aliases, route.Aliases) || !route.Handover {
		return false
	}
	now := world.Now()
	return !route.ReachableAt(now) ||
		goal.Route.Node == route.Node && now.Before(route.AnsweredAt.Add(handoverTime))
}

func sortedNames[V any](values map[string]V) []string {
	names := make([]string, 0, len(values))
	for name := range values {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}

// publishRoute records that a gateway was given a route. Whether it answers is
// for a probe to say.
func publishRoute(world *World, route Route) {
	if before := world.Routes[route.Key()]; before != nil {
		for _, node := range append(slices.Clone(before.Leftover), before.Node) {
			if node != "" && node != route.Node && !slices.Contains(route.Leftover, node) {
				route.Leftover = append(route.Leftover, node)
			}
		}
		left := world.Nodes[before.Node]
		answered := before.Node != route.Node && before.Reachable && left != nil && left.Healthy
		if before.Node == route.Node {
			route.AnsweredAt = before.AnsweredAt
		}
		route.Handover = len(route.Leftover) > 0 && (before.Handover || answered) &&
			before.Workload == route.Workload && before.Port == route.Port && before.Exposure == route.Exposure &&
			before.Rules == route.Rules && before.Login == route.Login && slices.Equal(before.Aliases, route.Aliases)
	}
	world.Routes[route.Key()] = &route
}

// removeRoute records that one node's gateway serves a host no more. While
// others are left, the record stays, so that they are not forgotten.
func removeRoute(world *World, host, node string) {
	route := world.Routes[host]
	if route == nil {
		return
	}
	left := slices.DeleteFunc(slices.Clone(route.Leftover), func(id string) bool { return id == node })
	if node != "" && node != route.Node {
		route.Leftover = left
		route.Handover = route.Handover && len(left) > 0
		return
	}
	if len(left) == 0 {
		delete(world.Routes, host)
		return
	}
	world.Routes[host] = &Route{
		Host: route.Host, Path: route.Path, Workload: route.Workload, Port: route.Port, Exposure: route.Exposure,
		Node: left[0], Leftover: left[1:],
	}
}

// measureRoute applies what a request through the gateway found.
func measureRoute(world *World, evidence Evidence) error {
	route := world.Routes[evidence.Target]
	if route == nil {
		return fmt.Errorf("evidence %q names unknown route %q", evidence.Kind, evidence.Target)
	}
	if evidence.Observed["fingerprint"] != route.Fingerprint {
		// The gateway has something else, or nothing: it was replaced, or its
		// node lost what it had been given. The route is sent again.
		route.Fingerprint = ""
	}
	route.Reachable = route.Fingerprint != "" && evidence.Observed["reachable"] == "true"
	if route.Reachable && route.AnsweredAt.IsZero() {
		route.AnsweredAt = evidence.ObservedAt
	}
	route.ReachableExpiresAt = evidence.ExpiresAt
	route.Problem = evidence.Observed["problem"]
	return nil
}

// extendRoute applies a measurement that changes no verdict, and reports
// whether it did.
func extendRoute(world *World, evidence Evidence) bool {
	route := world.Routes[evidence.Target]
	if route == nil || route.ReachableExpiresAt.IsZero() ||
		evidence.Observed["fingerprint"] != route.Fingerprint ||
		(evidence.Observed["reachable"] == "true") != route.Reachable {
		return false
	}
	return measureRoute(world, evidence) == nil
}

func routeProblem(route *Route) error {
	why := route.Problem
	if why == "" {
		why = "it has not been measured since"
	}
	err := fmt.Errorf("route %q is published on node %q and does not answer: %s", route.Key(), route.Node, why)
	if route.Handover {
		return fmt.Errorf("%w; until it does, %s still serves it", err, strings.Join(route.Leftover, " and "))
	}
	return err
}

func validatePublishRoute(goal Goal, world World, action Action) error {
	if goal.Route == nil {
		return fmt.Errorf("goal does not request a route")
	}
	if action.Target != goal.Route.Key() || action.Port != goal.Route.Port || action.Exposure != goal.Route.Exposure {
		return fmt.Errorf("route differs from goal")
	}
	if action.Workload != goal.Workload.Name {
		return fmt.Errorf("workload differs from goal")
	}
	if named := goal.Route.Node; named != "" && action.Node != named && action.Node != routeNode(goal, world) {
		return fmt.Errorf("the goal wants route %q on node %q and not on %q", action.Target, named, action.Node)
	}
	// A host already routed to another workload is not this goal's to take.
	// Republishing would silently move live traffic, and a tailnet goal that
	// needs no approval could capture a public host another goal was approved
	// for.
	if name, workload := takenName(goal, world); name != "" {
		return fmt.Errorf("host %q is already routed to workload %q", name+goal.Route.Path, workload)
	}
	existing := world.Routes[action.Target]
	// Telling the gateway that already serves a host where its copies are now
	// opens nothing. Anything else about a public route is a new exposure, and
	// so is letting everybody in where a password was asked for, or serving one
	// more name: a site can treat a visitor by the name that was asked for.
	update := existing != nil && existing.Node == action.Node && existing.Workload == action.Workload &&
		existing.Port == action.Port && existing.Exposure == action.Exposure
	opens := existing != nil && existing.Login != "" && goal.Route.Login == nil
	added, more := "", false
	if update {
		added, more = newName(goal, existing)
	}
	if action.Exposure == "public" && (!update || opens || more) && !hasApproval(world, goal.ID, "public-route") {
		if more {
			return fmt.Errorf("another name for a public route, %q, requires public-route approval", added)
		}
		if update {
			return fmt.Errorf("a public route without the login it had requires public-route approval")
		}
		return fmt.Errorf("public route requires public-route approval")
	}
	if routed(goal, world) == nil && matchingReadyAllocations(goal, world) < goal.Workload.Replicas {
		return fmt.Errorf("workload is not ready")
	}
	if node := world.Nodes[action.Node]; node == nil || !node.Healthy {
		return fmt.Errorf("node %q is missing or unhealthy", action.Node)
	}
	// The addresses a gateway forwards to are rendered here again, never taken
	// from the proposal. An agent that could name them could point a host
	// anywhere.
	snapshot := routeSnapshot(goal, world, action.Node)
	if len(snapshot.Endpoints) == 0 {
		return fmt.Errorf("node %q reaches no ready copy to route %q to", action.Node, action.Target)
	}
	if action.Route == nil || action.Route.Fingerprint() != snapshot.Fingerprint() {
		return fmt.Errorf("route %q does not name the copies that node %q reaches", action.Target, action.Node)
	}
	return checkLetIn(goal, world, snapshot, action.Node)
}

func validateRemoveRoute(goal Goal, world World, action Action) error {
	route := world.Routes[action.Target]
	if route == nil {
		return fmt.Errorf("no route is published for host %q", action.Target)
	}
	if route.Workload != goal.Workload.Name || action.Workload != goal.Workload.Name {
		return fmt.Errorf("host %q is routed to workload %q", action.Target, route.Workload)
	}
	if node := world.Nodes[action.Node]; node == nil || !node.Healthy {
		return fmt.Errorf("node %q is missing or unhealthy", action.Node)
	}
	if slices.Contains(route.Leftover, action.Node) {
		if handingOver(goal, world, route) {
			return fmt.Errorf("node %q serves host %q until the gateway on node %q answers and visitors know the way there",
				action.Node, action.Target, route.Node)
		}
		return nil
	}
	if action.Node != route.Node {
		return fmt.Errorf("node %q does not serve host %q", action.Node, action.Target)
	}
	if goal.Route != nil && goal.Route.Key() == action.Target {
		return fmt.Errorf("goal %q still asks for host %q", goal.ID, action.Target)
	}
	return nil
}
