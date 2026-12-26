package control

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestPathAndLimitAreChecked(t *testing.T) {
	for name, test := range map[string]struct {
		change func(*RouteSpec)
		want   string
	}{
		"a path":                     {func(r *RouteSpec) { r.Path = "/update-gate" }, ""},
		"a longer one":               {func(r *RouteSpec) { r.Path = "/api/v1.0/~me" }, ""},
		"without its node":           {func(r *RouteSpec) { r.Path, r.Node = "/a", "" }, "must name its node"},
		"only a slash":               {func(r *RouteSpec) { r.Path = "/" }, "plain and absolute"},
		"a slash at the end":         {func(r *RouteSpec) { r.Path = "/a/" }, "plain and absolute"},
		"no slash":                   {func(r *RouteSpec) { r.Path = "a" }, "plain and absolute"},
		"the way up":                 {func(r *RouteSpec) { r.Path = "/a/../b" }, "plain and absolute"},
		"a wildcard":                 {func(r *RouteSpec) { r.Path = "/a*" }, "plain and absolute"},
		"a placeholder":              {func(r *RouteSpec) { r.Path = "/{env.HOME}" }, "plain and absolute"},
		"an escape":                  {func(r *RouteSpec) { r.Path = "/%2e" }, "plain and absolute"},
		"a very long one":            {func(r *RouteSpec) { r.Path = "/" + strings.Repeat("a", maxRoutePath) }, "plain and absolute"},
		"in the host":                {func(r *RouteSpec) { r.Host = "app.example.com/a" }, "belongs into path"},
		"a limit":                    {func(r *RouteSpec) { r.MaxBodyKB = 1024 }, ""},
		"less than nothing":          {func(r *RouteSpec) { r.MaxBodyKB = -1 }, "max_body_kb"},
		"more than fits":             {func(r *RouteSpec) { r.MaxBodyKB = maxBodyKB + 1 }, "max_body_kb"},
		"a rule below it":            {func(r *RouteSpec) { r.Path, r.Block = "/a", []RouteRule{{Path: "/a/*"}} }, ""},
		"a rule for somebody else":   {func(r *RouteSpec) { r.Path, r.Block = "/a", []RouteRule{{Path: "/b"}} }, "is not below"},
		"a rule for a longer name":   {func(r *RouteSpec) { r.Path, r.Block = "/a", []RouteRule{{Path: "/a*"}} }, "is not below"},
		"a rule that blocks a check": {func(r *RouteSpec) { r.Path, r.Block = "/a", []RouteRule{{Path: "/a"}} }, "checks whether"},
	} {
		t.Run(name, func(t *testing.T) {
			scenario := validScenario()
			scenario.Goal.Route.Node = "a"
			test.change(scenario.Goal.Route)
			err := scenario.NormalizeAndValidate()
			if test.want == "" && err != nil || test.want != "" && (err == nil || !strings.Contains(err.Error(), test.want)) {
				t.Fatalf("got %v, want %q", err, test.want)
			}
		})
	}
	for _, value := range []any{RouteSnapshot{Host: "a"}, RouteSpec{Host: "a"}, Route{Host: "a"}} {
		if raw, _ := json.Marshal(value); strings.Contains(string(raw), "path") || strings.Contains(string(raw), "max_body") {
			t.Errorf("a route without them changes: %s", raw)
		}
	}
}

func TestGoalsShareAHost(t *testing.T) {
	route := RouteSpec{Host: "app.example.com", Port: 443, Exposure: "public", Node: "a"}
	other := func(change func(*RouteSpec)) Goal {
		spec := route
		spec.Path = "/api"
		change(&spec)
		return Goal{ID: "api", Workload: WorkloadSpec{Name: "api"}, Route: &spec}
	}
	web := Goal{ID: "web", Workload: WorkloadSpec{Name: "web"}, Route: &route}
	for name, test := range map[string]struct {
		change func(*RouteSpec)
		want   string
	}{
		"another path":              {func(*RouteSpec) {}, ""},
		"another host altogether":   {func(r *RouteSpec) { r.Host, r.Port = "b.example.com", 80 }, ""},
		"the same":                  {func(r *RouteSpec) { r.Path = "" }, `belongs to goal "web"`},
		"another port":              {func(r *RouteSpec) { r.Port = 8443 }, "must have the same port"},
		"other visitors":            {func(r *RouteSpec) { r.Exposure = "tailnet" }, "must have the same port"},
		"another node":              {func(r *RouteSpec) { r.Node = "b" }, "must have the same port"},
		"another node, other words": {func(r *RouteSpec) { r.Host, r.Node = "App.Example.com.", "b" }, "must have the same port"},
	} {
		if err := CheckOwnership(other(test.change), []Goal{web}); test.want == "" && err != nil ||
			test.want != "" && (err == nil || !strings.Contains(err.Error(), test.want)) {
			t.Errorf("%s: got %v, want %q", name, err, test.want)
		}
	}
	// Caddy does not tell capitals from small letters in a path.
	capitals := other(func(r *RouteSpec) { r.Path = "/API" })
	capitals.ID, capitals.Workload.Name = "loud", "loud"
	if err := CheckOwnership(capitals, []Goal{other(func(*RouteSpec) {})}); err == nil {
		t.Error("two goals have the same path in other letters")
	}
}

// The other goal of a host has its route under the bare host. This one neither takes it nor
// removes it, and is known by its own name from the plan to the measurement.
func TestPathIsServedBesideTheRestOfAHost(t *testing.T) {
	goal := servedBy("a", 1)
	goal.Route.Path, goal.Route.MaxBodyKB = "/api", 16
	host, start := goal.Route.Host, linked(lossWorld())
	start.normalize()
	publishRoute(&start, Route{Host: host, Workload: "rest", Port: 443, Exposure: "public", Node: "a", Fingerprint: "x"})
	fleet := newGatewayFleet(t, goal, start)
	fleet.settle(t, "with a path")
	world := fleet.world()
	route := world.Routes[host+"/api"]
	if !routeServed(goal, world) || route == nil || route.Host != host || route.Path != "/api" || route.Workload != goal.Workload.Name {
		t.Fatalf("got %+v", world.Routes)
	}
	if snapshot := routeSnapshot(goal, world, "a"); snapshot.Path != "/api" || snapshot.MaxBodyKB != 16 || snapshot.Key() != host+"/api" {
		t.Errorf("the gateway is given %+v", snapshot)
	}
	if rest := world.Routes[host]; rest == nil || rest.Workload != "rest" {
		t.Errorf("the rest of the host is %+v", rest)
	}
	// Another path is another route, and the old one goes.
	moved := goal.Clone()
	moved.Route.Path = "/v2"
	if gone := unwantedRoutes(moved, world); len(gone) != 1 || gone[0].Target != host+"/api" {
		t.Errorf("it removes %+v", gone)
	}
}
