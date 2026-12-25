package control

import (
	"slices"
	"strings"
	"testing"
	"time"
)

func TestRouteRulesAreChecked(t *testing.T) {
	many := slices.Repeat([]RouteRule{{Path: "/a"}}, maxRouteRules+1)
	tests := map[string]struct {
		rules []RouteRule
		want  string
	}{
		"a path":                    {rules: []RouteRule{{Path: "/_next/image"}}},
		"everything under a path":   {rules: []RouteRule{{Path: "/admin/*"}}},
		"everything that begins so": {rules: []RouteRule{{Path: "/.well*"}}},
		"a header":                  {rules: []RouteRule{{Header: "X-Debug"}}},
		"a header by its value":     {rules: []RouteRule{{Header: "Next-Action", Unless: "[0-9a-f]{42}"}}},
		"a header on one path":      {rules: []RouteRule{{Path: "/api/*", Header: "User-Agent", Unless: "app/.*"}}},

		"nothing":            {rules: []RouteRule{{}}, want: "a path or a header"},
		"only a value":       {rules: []RouteRule{{Path: "/a", Unless: "x"}}, want: "none is named"},
		"a relative path":    {rules: []RouteRule{{Path: "admin"}}, want: "plain absolute path"},
		"a star inside":      {rules: []RouteRule{{Path: "/a/*/b"}}, want: "plain absolute path"},
		"an escape":          {rules: []RouteRule{{Path: "/a%2fb"}}, want: "plain absolute path"},
		"a placeholder":      {rules: []RouteRule{{Path: "/{env.HOME}"}}, want: "plain absolute path"},
		"a class":            {rules: []RouteRule{{Path: "/[ab]"}}, want: "plain absolute path"},
		"a question mark":    {rules: []RouteRule{{Path: "/a?b"}}, want: "plain absolute path"},
		"dots":               {rules: []RouteRule{{Path: "/a/../b"}}, want: "plain absolute path"},
		"two slashes":        {rules: []RouteRule{{Path: "/a//b"}}, want: "plain absolute path"},
		"a header with more": {rules: []RouteRule{{Header: "A}{b"}}, want: "letters, digits, and dashes"},
		"a broken value":     {rules: []RouteRule{{Header: "A", Unless: "("}}, want: "not a regular expression"},
		// Put in a group this would compile, and let everything through that ends in b.
		"a value that leaves its group": {rules: []RouteRule{{Header: "A", Unless: "a)|(b"}}, want: "not a regular expression"},
		"a long one":                    {rules: []RouteRule{{Path: "/" + strings.Repeat("a", 300)}}, want: "longer than"},
		"too many":                      {rules: many, want: "more than 32"},
		"the whole site":                {rules: []RouteRule{{Path: "/*"}}, want: "checks whether the route answers"},
		"the start page":                {rules: []RouteRule{{Path: "/"}}, want: "checks whether the route answers"},
		"every client":                  {rules: []RouteRule{{Header: "user-agent", Unless: "a"}}, want: "checks whether the route answers"},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			scenario := validScenario()
			scenario.Goal.Route.Block = test.rules
			err := scenario.NormalizeAndValidate()
			if test.want == "" && err != nil {
				t.Fatal(err)
			}
			if test.want != "" && (err == nil || !strings.Contains(err.Error(), test.want)) {
				t.Fatalf("got %v, want %q", err, test.want)
			}
		})
	}
}

// A rule reaches the gateway by itself, and goes again, without a copy being replaced.
func TestRulesReachTheGateway(t *testing.T) {
	v := newVisited(t, servedBy("a", 2), linked(lossWorld()))
	v.watched(t)
	copies := v.wantCopies()
	blocked := func() []RouteRule { return v.given["a/"+routeHost].Block }
	rules := []RouteRule{{Path: "/admin*"}, {Header: "X-Debug"}}

	v.goal = v.goal.Clone()
	v.goal.Route.Block = rules
	v.settle(t, "with rules")
	if !slices.Equal(blocked(), rules) || v.route().Rules != RulesFingerprint(rules) {
		t.Fatalf("the gateway blocks %v, recorded %q", blocked(), v.route().Rules)
	}
	v.goal = v.goal.Clone()
	v.goal.Route.Block = nil
	v.settle(t, "without rules")
	if blocked() != nil || v.route().Rules != "" {
		t.Fatalf("the gateway blocks %v, recorded %q", blocked(), v.route().Rules)
	}
	if got := v.wantCopies(); got != copies {
		t.Fatalf("copies changed from %s to %s", copies, got)
	}
	v.unbroken(t, "all the time")
}

// A gateway that the route has left goes on for a while, but not without a rule that the
// goal has now: it would let through what the new one stops.
func TestOldGatewayDoesNotOutliveNewRules(t *testing.T) {
	rules := []RouteRule{{Path: "/admin*"}}
	t.Run("added with the move", func(t *testing.T) {
		v := newVisited(t, servedBy("a", 2), linked(lossWorld()))
		v.watched(t)
		v.goal = v.goal.Clone()
		v.goal.Route.Node, v.goal.Route.Block = "c", rules
		_ = v.pass(t, 2*time.Minute)
		if _, serves := v.given["a/"+routeHost]; serves {
			t.Fatalf("the old gateway goes on: %+v", v.route())
		}
	})
	t.Run("added during the move", func(t *testing.T) {
		v := newVisited(t, servedBy("a", 2), linked(lossWorld()))
		v.watched(t)
		v.goal = v.goal.Clone()
		v.goal.Route.Node = "c"
		v.settle(t, "with both")
		if len(v.given) != 2 {
			t.Fatalf("served by %d nodes", len(v.given))
		}
		// The new gateway cannot be told while its node is out of contact. The old one is
		// stopped all the same.
		world, stopped := v.world(), func(goal Goal, world World) bool {
			return slices.ContainsFunc(unwantedRoutes(goal, world), func(action Action) bool {
				return action.Node == "a" && validateRemoveRoute(goal, world, action) == nil
			})
		}
		world.Nodes["c"].Healthy = false
		if stopped(v.goal, world) {
			t.Fatal("the old gateway is stopped without a reason")
		}
		v.goal = v.goal.Clone()
		v.goal.Route.Block = rules
		if !stopped(v.goal, world) {
			t.Fatal("the old gateway goes on while the new one cannot be told")
		}
		_ = v.pass(t, time.Minute)
		if len(v.given) != 1 || len(v.given["c/"+routeHost].Block) != 1 {
			t.Fatalf("%+v, served by %d nodes", v.route(), len(v.given))
		}
	})
	t.Run("the same before and after", func(t *testing.T) {
		goal := servedBy("a", 2)
		goal.Route.Block = rules
		v := newVisited(t, goal, linked(lossWorld()))
		v.watched(t)
		v.goal = v.goal.Clone()
		v.goal.Route.Node = "c"
		v.settle(t, "with both")
		if len(v.given) != 2 || !v.route().Handover {
			t.Fatalf("%+v, served by %d nodes", v.route(), len(v.given))
		}
	})
}

// wantCopies names every copy and what it was started from.
func (v *visited) wantCopies() string {
	var copies []string
	for id, allocation := range v.world().Allocations {
		copies = append(copies, id+"@"+allocation.Node+"="+v.live[id])
	}
	slices.Sort(copies)
	return strings.Join(copies, " ")
}
