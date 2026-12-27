package node

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/arcbjorn/a4s/control"
)

// site answers for www.example.com on this host, over TLS or not.
func site(t *testing.T, encrypted bool, status int) (control.RouteSnapshot, *x509.CertPool) {
	t.Helper()
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if name, _, _ := net.SplitHostPort(r.Host); name != "www.example.com" && r.Host != "www.example.com" {
			t.Errorf("asked for %q", r.Host)
		}
		w.WriteHeader(status)
	}))
	roots := x509.NewCertPool()
	if encrypted {
		server.StartTLS()
		roots.AddCert(server.Certificate())
	} else {
		server.Start()
	}
	t.Cleanup(server.Close)
	address, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(address.Port())
	if err != nil {
		t.Fatal(err)
	}
	return control.RouteSnapshot{Host: "www.example.com", Workload: "web", Port: port, Exposure: "public"}, roots
}

// A route is reachable when a client would get an answer from the workload, and
// not when only the gateway answers.
func TestGatewayCheckAsksLikeAClient(t *testing.T) {
	for name, test := range map[string]struct {
		status int
		change func(*control.RouteSnapshot, *CaddyGateway)
		want   string
	}{
		"answered":               {status: 200},
		"workload has no page":   {status: 404},
		"workload redirects":     {status: 302},
		"nothing behind it":      {status: 502, want: "answers 502"},
		"no copy to forward to":  {status: 503, want: "answers 503"},
		"the copy does not tell": {status: 504, want: "answers 504"},
		"nobody vouches for the certificate": {status: 200, want: "certificate",
			change: func(_ *control.RouteSnapshot, g *CaddyGateway) { g.roots = x509.NewCertPool() }},
		"its own certificate on the tailnet": {status: 200,
			change: func(route *control.RouteSnapshot, g *CaddyGateway) {
				g.own.roots, g.roots, route.Exposure = g.roots, x509.NewCertPool(), "tailnet"
			}},
		"the certificate of another host": {status: 200, want: "certificate",
			change: func(route *control.RouteSnapshot, g *CaddyGateway) {
				g.own.roots, route.Exposure, route.Host = g.roots, "tailnet", "www.example.org"
			}},
		"nobody listens": {status: 200, want: "refused",
			change: func(route *control.RouteSnapshot, _ *CaddyGateway) { route.Port = 1 }},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			route, roots := site(t, true, test.status)
			gateway, err := NewCaddyGateway(CaddyConfig{AdminAddress: "127.0.0.1:1"})
			if err != nil {
				t.Fatal(err)
			}
			gateway.roots = roots
			if test.change != nil {
				test.change(&route, gateway)
			}
			problem := gateway.Check(t.Context(), route)
			if (problem == "") != (test.want == "") || !strings.Contains(problem, test.want) {
				t.Fatalf("found %q, want %q", problem, test.want)
			}
			if strings.Contains(problem, "127.0.0.1:") {
				t.Fatalf("%q differs from one time to the next", problem)
			}
		})
	}
}

func rendered(t *testing.T, routes ...control.RouteSnapshot) map[string]any {
	t.Helper()
	gateway, err := NewCaddyGateway(CaddyConfig{})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := gateway.render(routes)
	if err != nil {
		t.Fatal(err)
	}
	var document map[string]any
	if err := json.Unmarshal(raw, &document); err != nil {
		t.Fatal(err)
	}
	return document["apps"].(map[string]any)
}

// The port of a route is where the gateway listens for it.
func TestGatewayListensOnThePortOfTheRoute(t *testing.T) {
	secure, plain, other := servingSnapshot()[0], servingSnapshot()[0], servingSnapshot()[0]
	plain.Host, plain.Port = "plain.example.com", 80
	other.Host, other.Port = "other.example.com", 8443
	apps := rendered(t, other, plain, secure)
	servers := apps["http"].(map[string]any)["servers"].(map[string]any)
	for name, listen := range map[string]string{"a4s-80": ":80", "a4s-443": ":443", "a4s-8443": ":8443"} {
		server, ok := servers[name].(map[string]any)
		if !ok || !reflect.DeepEqual(server["listen"], []any{listen}) || len(server["routes"].([]any)) != 1 {
			t.Errorf("%s: %v", name, server)
		}
	}
	policies, _ := json.Marshal(apps["tls"])
	if strings.Contains(string(policies), "plain.example.com") || !strings.Contains(string(policies), "other.example.com") {
		t.Fatalf("certificates: %s", policies)
	}
}

// A tailnet route needs no approval, so the internet must not get an answer
// from it by knowing its name. Nor may its name be sent to a public authority.
func TestTailnetRouteAnswersOnlyTheTailnet(t *testing.T) {
	public, private := servingSnapshot()[0], servingSnapshot()[0]
	private.Host, private.Exposure = "private.example.com", "tailnet"
	apps := rendered(t, private, public)
	routes := apps["http"].(map[string]any)["servers"].(map[string]any)["a4s-443"].(map[string]any)["routes"].([]any)
	if len(routes) != 3 {
		t.Fatalf("%d routes", len(routes))
	}
	allowed, _ := json.Marshal(routes[0])
	refused, _ := json.Marshal(routes[1])
	open, _ := json.Marshal(routes[2])
	if !strings.Contains(string(allowed), `"remote_ip":{"ranges":["100.64.0.0/10"`) {
		t.Errorf("anybody is let in: %s", allowed)
	}
	if !strings.Contains(string(refused), `"abort":true`) || strings.Contains(string(refused), "remote_ip") {
		t.Errorf("everybody else is not refused: %s", refused)
	}
	if strings.Contains(string(open), "remote_ip") {
		t.Errorf("a public route is closed to the internet: %s", open)
	}
	for _, each := range apps["tls"].(map[string]any)["automation"].(map[string]any)["policies"].([]any) {
		policy, _ := json.Marshal(each)
		if strings.Contains(string(policy), "acme") == strings.Contains(string(policy), "private.example.com") {
			t.Errorf("wrong authority: %s", policy)
		}
	}
}

// A node forwards to its own copies and to nothing else, whoever signed.
func TestRouterForwardsOnlyToItsOwnCopies(t *testing.T) {
	gateway := &recordingGateway{}
	router := NewRouter(gateway)
	router.Endpoints = func(string) []control.Endpoint { return publication("").Route.Endpoints }
	for name, change := range map[string]func(*control.Action){
		"no route":           func(a *control.Action) { a.Route = nil },
		"no copy":            func(a *control.Action) { a.Route.Endpoints = nil },
		"another host":       func(a *control.Action) { a.Route.Host = "b.example.com" },
		"another exposure":   func(a *control.Action) { a.Route.Exposure = "tailnet" },
		"a foreign address":  func(a *control.Action) { a.Route.Endpoints[0].Address = "169.254.169.254" },
		"a foreign port":     func(a *control.Action) { a.Route.Endpoints[0].Port = 22 },
		"a weighted foreign": func(a *control.Action) { a.Route.Weighted = []control.WeightedEndpoint{{Weight: 1}} },
	} {
		action := publication("a.example.com")
		change(&action)
		if _, err := router.Execute(t.Context(), action); err == nil {
			t.Errorf("%s: published", name)
		}
	}
	if len(gateway.snapshots) != 0 {
		t.Fatal("a refused route reached the gateway")
	}
	evidence, err := router.Execute(t.Context(), publication("a.example.com"))
	if err != nil || evidence.Kind != control.EvidenceRoutePublished ||
		evidence.Observed["fingerprint"] != publication("a.example.com").Route.Fingerprint() {
		t.Fatalf("%+v, %v", evidence, err)
	}
}

// Whoever restarts, the gateway serves the routes again without the server.
func TestRoutesSurviveRestarts(t *testing.T) {
	path := filepath.Join(t.TempDir(), "routes.json")
	gateway := &recordingGateway{}
	open := func() *Router {
		router := NewRouter(gateway)
		router.StatePath = path
		if err := router.Restore(); err != nil {
			t.Fatal(err)
		}
		return router
	}
	router := open()
	reassert := func(when string, want bool) {
		t.Helper()
		if got, err := router.Reassert(t.Context()); err != nil || got != want {
			t.Fatalf("%s: gave the routes again: %t, %v", when, got, err)
		}
	}
	reassert("with no routes", false)
	for _, host := range []string{"a.example.com", "b.example.com"} {
		if _, err := router.Execute(t.Context(), publication(host)); err != nil {
			t.Fatal(err)
		}
	}
	reassert("undisturbed", false)
	gateway.forgot = true
	reassert("after the gateway restarted", true)
	reassert("once it has them", false)
	router, gateway.forgot = open(), true
	reassert("after both restarted", true)
	if last := gateway.snapshots[len(gateway.snapshots)-1]; len(last) != 2 {
		t.Fatalf("restored %+v", last)
	}

	evidence, err := router.Execute(t.Context(), control.Action{Kind: control.ActionRemoveRoute, Target: "a.example.com"})
	if err != nil || evidence.Kind != control.EvidenceRouteRemoved {
		t.Fatalf("%+v, %v", evidence, err)
	}
	router = open()
	if last := gateway.snapshots[len(gateway.snapshots)-1]; len(last) != 1 || len(router.routes) != 1 {
		t.Fatalf("a removed route is still there: %+v, %+v", last, router.routes)
	}

	gateway.err = errRouteRejected
	if _, err := router.Execute(t.Context(), control.Action{Kind: control.ActionRemoveRoute, Target: "b.example.com"}); err == nil ||
		len(router.routes) != 1 || len(open().routes) != 1 {
		t.Fatalf("a removal the gateway refused was believed: %v", err)
	}
	if err := os.WriteFile(path, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	damaged := NewRouter(gateway)
	damaged.StatePath = path
	if err := damaged.Restore(); err == nil || len(damaged.routes) != 0 {
		t.Fatalf("%v, %+v", err, damaged.routes)
	}
}

// Caddy writes its configuration back in its own way. That is still the same.
func TestGatewayRecognizesItsOwnConfiguration(t *testing.T) {
	caddy := newFakeCaddy(t)
	gateway := gatewayFor(t, caddy, nil)
	same := func(routes []control.RouteSnapshot) bool {
		t.Helper()
		got, err := gateway.InSync(t.Context(), routes)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	if same(servingSnapshot()) {
		t.Fatal("an unconfigured gateway serves the routes")
	}
	if err := gateway.Apply(context.Background(), servingSnapshot()); err != nil {
		t.Fatal(err)
	}
	if !same(servingSnapshot()) || same(canarySnapshot()) || same(nil) {
		t.Fatal("cannot tell one configuration from another")
	}
	caddy.forgot = true
	if same(servingSnapshot()) {
		t.Fatal("a restarted gateway passes for a configured one")
	}
	caddy.server.Close()
	if _, err := gateway.InSync(t.Context(), servingSnapshot()); err == nil {
		t.Fatal("a gateway that does not answer was compared")
	}
}

// What a probe reports is what the gateway really has.
func TestRouteProbeReportsWhatIsInstalled(t *testing.T) {
	gateway := &recordingGateway{problem: "the gateway answers 502"}
	router := NewRouter(gateway)
	target := control.ProbeTarget{Kind: control.ProbeRoute, Host: "a.example.com", Port: 443, Node: "base"}
	if _, _, err := (&CompositeObserver{}).ObserveReadiness(target); err == nil {
		t.Fatal("a node without a gateway measured a route")
	}
	observer := &CompositeObserver{Routes: router}
	if ready, observed, err := observer.ObserveReadiness(target); ready || err != nil || observed["fingerprint"] != "" {
		t.Fatalf("never published: %t, %v, %v", ready, observed, err)
	}
	if _, err := router.Execute(t.Context(), publication("a.example.com")); err != nil {
		t.Fatal(err)
	}
	ready, observed, err := observer.ObserveReadiness(target)
	if ready || err != nil || observed["problem"] != gateway.problem || observed["fingerprint"] == "" {
		t.Fatalf("not answered: %t, %v, %v", ready, observed, err)
	}
	gateway.problem = ""
	if ready, _, err := observer.ObserveReadiness(target); !ready || err != nil {
		t.Fatalf("answered: %t, %v", ready, err)
	}
}
