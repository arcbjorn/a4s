package control

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"
)

func loginOf(change func(*RouteLogin)) *RouteLogin {
	login := &RouteLogin{User: "admin", Secret: "web-login", Version: secretFile, Key: "password"}
	if change != nil {
		change(login)
	}
	return login
}

func TestLoginIsChecked(t *testing.T) {
	tests := map[string]struct {
		change func(*RouteLogin)
		port   int
		want   string
	}{
		"an entry of a file":  {},
		"a sealed secret":     {change: func(l *RouteLogin) { l.Version, l.Key = "v1", "" }},
		"an address":          {change: func(l *RouteLogin) { l.User = "ops@example.com" }},
		"another port":        {port: 8443},
		"nobody":              {change: func(l *RouteLogin) { l.User = "" }, want: "route login user"},
		"a colon":             {change: func(l *RouteLogin) { l.User = "a:b" }, want: "route login user"},
		"a placeholder":       {change: func(l *RouteLogin) { l.User = "{env.HOME}" }, want: "route login user"},
		"a space":             {change: func(l *RouteLogin) { l.User = "a b" }, want: "route login user"},
		"a line":              {change: func(l *RouteLogin) { l.User = "a\n" }, want: "route login user"},
		"a long name":         {change: func(l *RouteLogin) { l.User = strings.Repeat("a", 65) }, want: "route login user"},
		"no secret":           {change: func(l *RouteLogin) { l.Secret = "" }, want: "secret name"},
		"no version":          {change: func(l *RouteLogin) { l.Version, l.Key = "", "" }, want: "needs a version"},
		"a file and no entry": {change: func(l *RouteLogin) { l.Key = "" }, want: "must name the key"},
		"an entry of nothing": {change: func(l *RouteLogin) { l.Version = "v1" }, want: "sha256 digest"},
		"without HTTPS":       {port: 80, want: "needs HTTPS"},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			scenario := validScenario()
			scenario.Goal.Route.Login = loginOf(test.change)
			if test.port != 0 {
				scenario.Goal.Route.Port = test.port
			}
			err := scenario.NormalizeAndValidate()
			if test.want == "" && err != nil || test.want != "" && (err == nil || !strings.Contains(err.Error(), test.want)) {
				t.Fatalf("got %v, want %q", err, test.want)
			}
		})
	}
}

// Without the field nothing changes for a route that is there already: neither its
// fingerprint, by which a gateway is given it again, nor the record of its goal.
func TestRouteWithoutLoginStaysAsItWas(t *testing.T) {
	for _, value := range []any{RouteSnapshot{Host: "a"}, RouteSpec{Host: "a"}, Route{Host: "a"}} {
		if raw, err := json.Marshal(value); err != nil || strings.Contains(string(raw), "login") {
			t.Fatalf("%s, %v", raw, err)
		}
	}
	observed := map[string]string{}
	ObserveRoute(observed, RouteSnapshot{Host: "a"})
	if _, said := observed["login"]; said || LoginFingerprint(nil) != "" {
		t.Error("a route without a login says something about it")
	}
}

// Whatever is different about a login, the gateway has to be given it.
func TestEveryChangeOfALoginIsNoticed(t *testing.T) {
	logins := []*RouteLogin{
		nil, loginOf(nil), loginOf(func(l *RouteLogin) { l.User = "ops" }), loginOf(func(l *RouteLogin) { l.Secret = "other" }),
		loginOf(func(l *RouteLogin) { l.Key = "other" }), loginOf(func(l *RouteLogin) { l.Version = "sha256:" + strings.Repeat("cd", 32) }),
	}
	seen, routes := map[string]bool{}, map[string]bool{}
	for _, login := range logins {
		seen[LoginFingerprint(login)] = true
		routes[RouteSnapshot{Host: "a", Login: login}.Fingerprint()] = true
	}
	if len(seen) != len(logins) || len(routes) != len(logins) {
		t.Errorf("%d logins have %d fingerprints, and their routes %d", len(logins), len(seen), len(routes))
	}
}

// The file has to be on the server before the goal is taken, on its standby, and with the
// action that gives the gateway the route.
func TestFileOfALoginIsNeeded(t *testing.T) {
	other := "sha256:" + strings.Repeat("cd", 32)
	goal := validScenario().Goal
	// With room for more behind it, which belongs to whoever holds the goal.
	secrets := append(make([]SecretRef, 0, 3), SecretRef{Name: "a", Version: other, MountPath: "/a", Key: "A"}, SecretRef{Name: "b", Version: "v1", MountPath: "/b"})
	goal.Workload.Secrets = secrets
	if got := goal.SecretFiles(); !slices.Equal(got, []string{other}) {
		t.Errorf("without a login: %q", got)
	}
	goal.Route.Login = loginOf(nil)
	if got := goal.SecretFiles(); !slices.Equal(got, []string{other, secretFile}) {
		t.Errorf("with one: %q", got)
	}
	if secrets = secrets[:3]; secrets[0].Name != "a" || secrets[1].Name != "b" || secrets[2].Name != "" {
		t.Errorf("the workload has %+v", secrets)
	}
	goal.Route.Login.Version = other
	if got := goal.SecretFiles(); !slices.Equal(got, []string{other}) {
		t.Errorf("of the same file: %q", got)
	}
	goal.Route = nil
	if got := goal.SecretFiles(); !slices.Equal(got, []string{other}) {
		t.Errorf("without a route: %q", got)
	}
	for want, action := range map[string]Action{
		secretFile: {Route: &RouteSnapshot{Login: loginOf(nil)}},
		other:      {Secret: &SecretRef{Name: "a", Version: other}},
	} {
		if got := action.SecretFile(); got != want {
			t.Errorf("%+v needs %q", action, got)
		}
	}
	for _, action := range []Action{{}, {Route: &RouteSnapshot{}}, {Secret: &SecretRef{Version: "v1"}},
		{Route: &RouteSnapshot{Login: loginOf(func(l *RouteLogin) { l.Version = "v1" })}}} {
		if got := action.SecretFile(); got != "" {
			t.Errorf("%+v needs %q", action, got)
		}
	}
}

// It reaches the gateway by itself, changes there, and goes again, without a copy being
// replaced.
func TestLoginReachesTheGateway(t *testing.T) {
	v := newVisited(t, servedBy("a", 2), linked(lossWorld()))
	v.watched(t)
	copies := v.wantCopies()
	for _, step := range []struct {
		name  string
		login *RouteLogin
	}{
		{"added", loginOf(nil)},
		{"another password", loginOf(func(l *RouteLogin) { l.Version = "sha256:" + strings.Repeat("cd", 32) })},
		{"removed", nil},
	} {
		v.goal = v.goal.Clone()
		v.goal.Route.Login = step.login
		v.settle(t, step.name)
		if given := v.given["a/"+routeHost].Login; LoginFingerprint(given) != LoginFingerprint(step.login) ||
			v.route().Login != LoginFingerprint(step.login) {
			t.Fatalf("%s: the gateway has %+v, recorded %q", step.name, given, v.route().Login)
		}
	}
	if got := v.wantCopies(); got != copies {
		t.Fatalf("copies changed from %s to %s", copies, got)
	}
	v.unbroken(t, "all the time")
}

// A gateway that the route has left would let everybody in, or those with the old password.
func TestOldGatewayDoesNotOutliveANewLogin(t *testing.T) {
	for name, before := range map[string]*RouteLogin{"without one": nil, "with another": loginOf(func(l *RouteLogin) { l.Key = "old" })} {
		t.Run(name, func(t *testing.T) {
			goal := servedBy("a", 2)
			goal.Route.Login = before
			v := newVisited(t, goal, linked(lossWorld()))
			v.watched(t)
			v.goal = v.goal.Clone()
			v.goal.Route.Node, v.goal.Route.Login = "c", loginOf(nil)
			_ = v.pass(t, 2*time.Minute)
			if _, serves := v.given["a/"+routeHost]; serves {
				t.Fatalf("the old gateway goes on: %+v", v.route())
			}
		})
	}
	t.Run("changed during the move", func(t *testing.T) {
		v := newVisited(t, servedBy("a", 2), linked(lossWorld()))
		v.watched(t)
		v.goal = v.goal.Clone()
		v.goal.Route.Node = "c"
		v.settle(t, "with both")
		// The new gateway cannot be told while its node is out of contact. The old one is
		// stopped all the same.
		world := v.world()
		world.Nodes["c"].Healthy = false
		if len(unwantedRoutes(v.goal, world)) != 0 {
			t.Fatal("the old gateway is stopped without a reason")
		}
		v.goal = v.goal.Clone()
		v.goal.Route.Login = loginOf(nil)
		if stops := unwantedRoutes(v.goal, world); len(stops) != 1 || stops[0].Node != "a" || validateRemoveRoute(v.goal, world, stops[0]) != nil {
			t.Fatalf("the old gateway goes on while the new one cannot be told: %+v", stops)
		}
		_ = v.pass(t, time.Minute)
		if len(v.given) != 1 || v.given["c/"+routeHost].Login == nil {
			t.Fatalf("%+v, served by %d nodes", v.route(), len(v.given))
		}
	})
	t.Run("the same before and after", func(t *testing.T) {
		goal := servedBy("a", 2)
		goal.Route.Login = loginOf(nil)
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

// Letting everybody in where a password was asked for is as much of an exposure as a new
// public route, so an approval that has lapsed since is not enough for it.
func TestTakingALoginAwayNeedsAnApproval(t *testing.T) {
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
	with := func(login *RouteLogin) error {
		t.Helper()
		g.goal = g.goal.Clone()
		g.goal.Route.Login = login
		world := g.engine.observedWorld()
		node := world.Routes[routeHost].Node
		snapshot := routeSnapshot(g.goal, world, node)
		return validatePublishRoute(g.goal, world, Action{ID: "p", Kind: ActionPublishRoute, Target: routeHost,
			Workload: "web", Node: node, Port: 443, Exposure: "public", Route: &snapshot})
	}
	if err := with(loginOf(nil)); err != nil {
		t.Fatalf("asking for a password opens nothing: %v", err)
	}
	g.settle(t, "with a login")
	if err := with(loginOf(func(l *RouteLogin) { l.Key = "new" })); err != nil {
		t.Fatalf("neither does another password: %v", err)
	}
	g.settle(t, "with another password")
	if err := with(nil); err == nil || !strings.Contains(err.Error(), "without the login it had, or under another name, requires public-route approval") {
		t.Fatalf("taken away without an approval: %v", err)
	}
	approve("again")
	g.settle(t, "without a login")
	if g.given["a/"+routeHost].Login != nil {
		t.Fatal("the gateway still asks")
	}
}
