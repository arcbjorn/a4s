package control

import "testing"

func TestRouteExpectations(t *testing.T) {
	route := func(change func(*RouteSpec)) RouteSpec {
		spec := RouteSpec{Host: "a.example", Port: 443, Exposure: "public", Node: "a", Path: "/app"}
		change(&spec)
		return spec
	}
	for name, test := range map[string]struct {
		route RouteSpec
		fine  bool
	}{
		"nothing more":    {route(func(*RouteSpec) {}), true},
		"an answer":       {route(func(r *RouteSpec) { r.Expect = []RouteCheck{{Path: "/app/health", Contains: "ok"}} }), true},
		"somebody else's": {route(func(r *RouteSpec) { r.Expect = []RouteCheck{{Path: "/other"}} }), false},
		"a pattern":       {route(func(r *RouteSpec) { r.Expect = []RouteCheck{{Path: "/app/*"}} }), false},
		"too slow":        {route(func(r *RouteSpec) { r.Expect = []RouteCheck{{WithinMS: MaxCheckMS + 1}} }), false},
		"no certificate": {route(func(r *RouteSpec) {
			r.Port, r.Expect = plainPort, []RouteCheck{{CertificateDays: 10}}
		}), false},
		"the gateway's own": {route(func(r *RouteSpec) {
			r.Exposure, r.Expect = "tailnet", []RouteCheck{{CertificateDays: 10}}
		}), false},
	} {
		if err := test.route.validateExpect(); (err == nil) != test.fine {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// The place where it is found out whether anybody is turned away stays behind the login.
func TestLoginExceptions(t *testing.T) {
	for value, fine := range map[string]bool{
		"/gate/*": true, "/gate": true, "/*": false, "/": false, "gate": false, "/a/../b": false,
	} {
		login := RouteLogin{User: "admin", Secret: "s", Version: "1", Except: []string{value}}
		if err := login.validateExcept(""); (err == nil) != fine {
			t.Errorf("%q: %v", value, err)
		}
	}
	login := &RouteLogin{Except: []string{"/gate/*"}}
	if !login.Open("/gate/status") || login.Open("/gate") || login.Open("/") || (*RouteLogin)(nil).Open("/") {
		t.Error("the login opens other paths than it says")
	}
}

// Another exception, or no login at all, lets people in, and that is what an approval is for.
func TestOpeningMoreNeedsAnApproval(t *testing.T) {
	login := &RouteLogin{User: "admin", Secret: "s", Version: "1"}
	goal := Goal{Route: &RouteSpec{Host: "a.example", Login: login}}
	served := &Route{Host: "a.example", Login: LoginFingerprint(login)}
	if opensMore(goal, served) {
		t.Fatal("nothing changed")
	}
	open := *login
	open.Except = []string{"/gate/*"}
	goal.Route.Login = &open
	if !opensMore(goal, served) {
		t.Fatal("a new exception needs no approval")
	}
	goal.Route.Login = nil
	if !opensMore(goal, served) {
		t.Fatal("a route without its login needs no approval")
	}
}
