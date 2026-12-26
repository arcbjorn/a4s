package control

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestAliasesAreChecked(t *testing.T) {
	many := make([]string, maxRouteAliases+1)
	for i := range many {
		many[i] = fmt.Sprintf("n%d.example.com", i)
	}
	for name, test := range map[string]struct {
		aliases []string
		want    string
	}{
		"none":                {nil, ""},
		"two":                 {[]string{"www.example.com", "example.org"}, ""},
		"everything below":    {[]string{"*.example.com"}, ""},
		"one without a dot":   {[]string{"grafana"}, ""},
		"as many as there go": {many[1:], ""},
		"too many":            {many, "more than 16"},
		"the host again":      {[]string{routeHost}, "twice"},
		"the same again":      {[]string{"a.example.com", "a.example.com"}, "twice"},
		"capitals":            {[]string{"WWW.example.com"}, "plain host name"},
		"a dot at the end":    {[]string{"www.example.com."}, "plain host name"},
		"a path":              {[]string{"www.example.com/x"}, "plain host name"},
		"a port":              {[]string{"www.example.com:80"}, "plain host name"},
		"a placeholder":       {[]string{"{env.HOME}"}, "plain host name"},
		"a star in the name":  {[]string{"w*.example.com"}, "plain host name"},
		"two in one":          {[]string{"a.example.com b.example.com"}, "plain host name"},
		"nothing":             {[]string{""}, "plain host name"},
	} {
		goal := routeGoal(1)
		goal.Route.Aliases = test.aliases
		err := (&Scenario{Goal: goal, World: lossWorld()}).NormalizeAndValidate()
		if test.want == "" && err != nil || test.want != "" && (err == nil || !strings.Contains(err.Error(), test.want)) {
			t.Errorf("%s: got %v, want %q", name, err, test.want)
		}
	}
}

// A name belongs to one goal, whichever of its names it is.
func TestAliasBelongsToOneGoal(t *testing.T) {
	route := func(host, path string, aliases ...string) *RouteSpec {
		return &RouteSpec{Host: host, Path: path, Aliases: aliases, Port: 443, Exposure: "public", Node: "a"}
	}
	web := Goal{ID: "web", Workload: WorkloadSpec{Name: "web"}, Route: route("example.com", "", "www.example.com")}
	for name, test := range map[string]struct {
		route *RouteSpec
		want  string
	}{
		"names of its own":           {route("b.example.com", "", "www.b.example.com"), ""},
		"an alias as the host":       {route("WWW.example.com.", ""), `belongs to goal "web"`},
		"the host as an alias":       {route("b.example.com", "", "example.com"), `"example.com" belongs to goal "web"`},
		"the same alias":             {route("b.example.com", "", "c.example.com", "www.example.com"), `"www.example.com" belongs to goal "web"`},
		"a path below an alias":      {route("www.example.com", "/api"), ""},
		"a path, and another server": {&RouteSpec{Host: "www.example.com", Path: "/api", Port: 443, Exposure: "public", Node: "b"}, "must have the same port"},
	} {
		other := Goal{ID: "other", Workload: WorkloadSpec{Name: "other"}, Route: test.route}
		for _, pair := range [][2]Goal{{other, web}, {web, other}} {
			err := CheckOwnership(pair[0], []Goal{pair[1]})
			want := strings.ReplaceAll(test.want, `goal "web"`, `goal "`+pair[1].ID+`"`)
			if want == "" && err != nil || want != "" && (err == nil || !strings.Contains(err.Error(), want)) {
				t.Errorf("%s, asked by %s: got %v, want %q", name, pair[0].ID, err, want)
			}
		}
	}
}

// A new name for a public route is a new door. Taking one away is not, and no gateway
// serves a name for two workloads.
func TestAnotherNameNeedsAnApproval(t *testing.T) {
	goal := routeGoal(1)
	goal.Route.Exposure = "public"
	g := newGatewayFleet(t, goal, lossWorld())
	approve := func(id string) {
		t.Helper()
		g.observe(t, Evidence{Kind: EvidenceApprovalGranted, Target: id, ExpiresAt: g.clock.Add(time.Hour),
			Observed: map[string]string{"goal": goal.ID, "scope": "public-route", "issued_by": "ops"}})
	}
	approve("route")
	g.settle(t, "at first")
	g.advance(2 * time.Hour)
	g.settle(t, "after the approval lapsed")
	with := func(aliases ...string) error {
		t.Helper()
		g.goal = g.goal.Clone()
		g.goal.Route.Aliases = aliases
		world := g.engine.observedWorld()
		node := world.Routes[routeHost].Node
		snapshot := routeSnapshot(g.goal, world, node)
		return validatePublishRoute(g.goal, world, Action{ID: "p", Kind: ActionPublishRoute, Target: routeHost,
			Workload: "web", Node: node, Port: 443, Exposure: "public", Route: &snapshot})
	}
	const www, old = "www.example.com", "old.example.com"
	if err := with(www, old); err == nil || !strings.Contains(err.Error(), `another name for a public route, "www.example.com", requires public-route approval`) {
		t.Fatalf("without an approval: %v", err)
	}
	approve("names")
	g.settle(t, "with two more names")
	if got := g.route().Aliases; !slices.Equal(got, []string{www, old}) || !slices.Equal(g.given["a/"+routeHost].Aliases, got) {
		t.Fatalf("recorded %q, and the gateway was given %+v", got, g.given)
	}
	g.advance(2 * time.Hour)
	g.settle(t, "after that approval lapsed")
	if err := with(www); err != nil {
		t.Fatalf("taking a name away opens nothing: %v", err)
	}
	g.settle(t, "with one name less")
	if err := with(www, old); err == nil {
		t.Fatal("the name came back without an approval")
	}
	g.goal.Route.Exposure = "tailnet"

	// Another workload's route is still served, though its goal may be gone.
	world := cloneWorld(g.world())
	publishRoute(&world, Route{Host: "left.example.com", Aliases: []string{"also.example.com"}, Workload: "left", Node: "a", Port: 443, Exposure: "public"})
	for _, test := range []struct{ alias, want string }{
		{"left.example.com", `host "left.example.com" is already routed to workload "left"`},
		{"also.example.com", `host "also.example.com" is already routed to workload "left"`},
		{"free.example.com", ""},
	} {
		taking := routeGoal(1)
		taking.Route.Aliases = []string{test.alias}
		snapshot := routeSnapshot(taking, world, "a")
		err := validatePublishRoute(taking, world, Action{ID: "p", Kind: ActionPublishRoute, Target: routeHost,
			Workload: "web", Node: "a", Port: 443, Exposure: "tailnet", Route: &snapshot})
		if test.want == "" && err != nil || test.want != "" && (err == nil || err.Error() != test.want) {
			t.Errorf("%s: got %v, want %q", test.alias, err, test.want)
		}
	}
}
