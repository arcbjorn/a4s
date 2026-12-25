package node

import (
	"bufio"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/arcbjorn/a4s/control"
)

var testRules = []control.RouteRule{
	{Path: "/_next/image*"},
	{Path: "/exact"},
	{Header: "Next-Action", Unless: "[0-9a-f]{42}"},
	{Header: "X-Debug"},
	{Path: "/api/*", Header: "X-Kind", Unless: "good"},
}

// What is blocked is decided before anything is passed on, and for a tailnet route only
// for those it answers at all.
func TestRulesComeBeforeForwarding(t *testing.T) {
	for exposure, last := range map[string]string{"public": "reverse_proxy", "tailnet": "static_response"} {
		route := servingSnapshot()[0]
		route.Exposure, route.Block = exposure, testRules
		servers := rendered(t, route)["http"].(map[string]any)["servers"].(map[string]any)
		routes := servers["a4s-443"].(map[string]any)["routes"].([]any)
		for i, entry := range routes {
			raw, _ := json.Marshal(entry)
			blocks := strings.Contains(string(raw), `"status_code":404`)
			if blocks != (i < len(testRules)) {
				t.Errorf("%s: route %d is %s", exposure, i, raw)
			}
			if blocks && strings.Contains(string(raw), "remote_ip") != (exposure == "tailnet") {
				t.Errorf("%s: route %d answers others: %s", exposure, i, raw)
			}
			if i == len(routes)-1 && !strings.Contains(string(raw), last) {
				t.Errorf("%s ends with %s", exposure, raw)
			}
		}
	}
}

func TestRouteWithoutRulesIsRenderedAsBefore(t *testing.T) {
	route := servingSnapshot()[0]
	plain, _ := json.Marshal(rendered(t, route))
	if strings.Contains(string(plain), "404") {
		t.Fatal(string(plain))
	}
}

// Requests as a scanner writes them, by hand, to the Caddy that A4S_CADDY_TEST names.
func TestCaddyBlocksWhatTheRulesSay(t *testing.T) {
	caddy := startCaddy(t)
	workload := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "workload")
	}))
	defer workload.Close()
	address, _ := url.Parse(workload.URL)
	port, _ := strconv.Atoi(address.Port())
	gateway, err := NewCaddyGateway(CaddyConfig{AdminAddress: caddy.admin})
	if err != nil {
		t.Fatal(err)
	}
	route := control.RouteSnapshot{Host: "app.example.com", Workload: "app", Port: 80, Exposure: "public", Block: testRules,
		Endpoints: []control.Endpoint{{Allocation: "app-0", Address: "127.0.0.1", Port: port}}}
	other := route
	other.Host, other.Block = "other.example.com", nil
	for start := time.Now(); ; time.Sleep(200 * time.Millisecond) {
		if err = gateway.Apply(t.Context(), []control.RouteSnapshot{route, other}); err == nil {
			break
		}
		if time.Since(start) > 30*time.Second {
			t.Fatalf("%v; Caddy said:\n%s", err, caddy.said())
		}
	}
	ask := func(host, path string, headers ...string) int {
		t.Helper()
		connection, err := net.Dial("tcp", "127.0.0.1:80")
		if err != nil {
			t.Fatal(err)
		}
		defer connection.Close()
		fmt.Fprintf(connection, "GET %s HTTP/1.1\r\nHost: %s\r\nConnection: close\r\n", path, host)
		for _, header := range headers {
			fmt.Fprintf(connection, "%s\r\n", header)
		}
		fmt.Fprint(connection, "\r\n")
		response, err := http.ReadResponse(bufio.NewReader(connection), nil)
		if err != nil {
			t.Fatalf("%s %v: %v", path, headers, err)
		}
		defer response.Body.Close()
		return response.StatusCode
	}
	action := strings.Repeat("0a", 21)
	for _, test := range []struct {
		path    string
		headers []string
		blocked bool
	}{
		{path: "/"}, {path: "/_next/static/a.js"}, {path: "/exact/more"}, {path: "/exactly"},
		{path: "/_next/image", blocked: true},
		{path: "/_next/image?url=x&w=64", blocked: true},
		{path: "/_next/image/x", blocked: true},
		{path: "/_NEXT/Image", blocked: true},
		{path: "//_next/image", blocked: true},
		{path: "/_next//image", blocked: true},
		{path: "/x/../_next/image", blocked: true},
		{path: "/_next/%69mage", blocked: true},
		{path: "/%5fnext%2fimage", blocked: true},
		{path: "/exact", blocked: true},
		{path: "/", headers: []string{"Next-Action: " + action}},
		{path: "/", headers: []string{"next-action: " + action}},
		{path: "/", headers: []string{"Next-Action: x"}, blocked: true},
		{path: "/", headers: []string{"next-action: x"}, blocked: true},
		{path: "/", headers: []string{"Next-Action:"}, blocked: true},
		{path: "/", headers: []string{"Next-Action: " + action + "0"}, blocked: true},
		{path: "/", headers: []string{"Next-Action: x " + action}, blocked: true},
		{path: "/", headers: []string{"Next-Action: " + action, "Next-Action: x"}, blocked: true},
		{path: "/", headers: []string{"Next-Action: x", "Next-Action: " + action}, blocked: true},
		{path: "/any", headers: []string{"X-Debug: 1"}, blocked: true},
		{path: "/api/a", headers: []string{"X-Kind: good"}},
		{path: "/api/a"},
		{path: "/api/a", headers: []string{"X-Kind: bad"}, blocked: true},
		{path: "/other", headers: []string{"X-Kind: bad"}},
	} {
		want := http.StatusOK
		if test.blocked {
			want = http.StatusNotFound
		}
		if got := ask(route.Host, test.path, test.headers...); got != want {
			t.Errorf("%s %v: %d, want %d", test.path, test.headers, got, want)
		}
		if got := ask(other.Host, test.path, test.headers...); got != http.StatusOK {
			t.Errorf("a route without rules: %s %v: %d", test.path, test.headers, got)
		}
	}
	if problem := gateway.Check(t.Context(), route); problem != "" {
		t.Errorf("the check of the route finds %q", problem)
	}
	if same, err := gateway.InSync(t.Context(), []control.RouteSnapshot{route, other}); err != nil || !same {
		t.Errorf("Caddy runs something else than it was given: %t, %v", same, err)
	}
}
