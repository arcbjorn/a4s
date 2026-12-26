package control

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
)

// maxRouteAliases keeps the work of one route bounded: every name has a certificate of its
// own and is asked for whenever the route is measured.
const maxRouteAliases = 16

// routeAliasPattern is a name as DNS has it, in small letters, or with "*." everything
// right below one.
var routeAliasPattern = regexp.MustCompile(
	`^(\*\.)?([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)*[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

func (r RouteSpec) names() []string { return append([]string{r.Host}, r.Aliases...) }

// Names lists every host that a gateway serves the route under.
func (s RouteSnapshot) Names() []string { return append([]string{s.Host}, s.Aliases...) }

func (r RouteSpec) validateAliases() error {
	if len(r.Aliases) > maxRouteAliases {
		return fmt.Errorf("route has more than %d aliases", maxRouteAliases)
	}
	seen := []string{canonicalHost(r.Host)}
	for _, alias := range r.Aliases {
		if len(alias) > 253 || !routeAliasPattern.MatchString(alias) {
			return fmt.Errorf("route alias %q must be a plain host name in small letters", alias)
		}
		if slices.Contains(seen, alias) {
			return fmt.Errorf("route names %q twice", alias)
		}
		seen = append(seen, alias)
	}
	return nil
}

// sharedName returns a name that two routes both have, in the words of the first.
func sharedName(route, other RouteSpec) (string, bool) {
	taken := make(map[string]bool)
	for _, name := range other.names() {
		taken[canonicalHost(name)] = true
	}
	for _, name := range route.names() {
		if taken[canonicalHost(name)] {
			return name, true
		}
	}
	return "", false
}

// newName returns a name the goal's route is to have and the one that is served has not.
func newName(goal Goal, served *Route) (string, bool) {
	for _, alias := range goal.Route.Aliases {
		if !slices.Contains(served.Aliases, alias) {
			return alias, true
		}
	}
	return "", false
}

// takenName returns a name of the goal's route that a gateway serves for another workload.
// That one's goal may be gone: withdrawing it leaves its route as it was.
func takenName(goal Goal, world World) (name, workload string) {
	for _, key := range sortedNames(world.Routes) {
		route := world.Routes[key]
		if route.Workload == "" || route.Workload == goal.Workload.Name || !strings.EqualFold(route.Path, goal.Route.Path) {
			continue
		}
		if name, shared := sharedName(*goal.Route, RouteSpec{Host: route.Host, Aliases: route.Aliases}); shared {
			return name, route.Workload
		}
	}
	return "", ""
}

// joinAliases is how evidence, whose values are strings, carries the aliases.
func joinAliases(aliases []string) string { return strings.Join(aliases, " ") }

func splitAliases(observed string) []string {
	if observed == "" {
		return nil
	}
	return strings.Fields(observed)
}
