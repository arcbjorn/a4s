package node

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/arcbjorn/a4s/control"
)

func TestTrustedProxiesAreChecked(t *testing.T) {
	for name, test := range map[string]struct {
		config CaddyConfig
		want   string
	}{
		"everybody":     {CaddyConfig{TrustedProxies: []netip.Prefix{netip.MustParsePrefix("0.0.0.0/0")}}, "cannot be everybody"},
		"nobody":        {CaddyConfig{TrustedProxies: []netip.Prefix{{}}}, "cannot be everybody"},
		"not a header":  {CaddyConfig{ClientHeader: "X Real"}, "not the name of a header"},
		"a placeholder": {CaddyConfig{ClientHeader: "{env.HOME}"}, "not the name of a header"},
		"Cloudflare":    {CaddyConfig{TrustedProxies: []netip.Prefix{netip.MustParsePrefix("173.245.48.0/20")}, ClientHeader: "CF-Connecting-IP"}, ""},
	} {
		if _, err := NewCaddyGateway(test.config); test.want == "" && err != nil || test.want != "" && (err == nil || !strings.Contains(err.Error(), test.want)) {
			t.Errorf("%s: got %v, want %q", name, err, test.want)
		}
	}
}

// Two routes of one host share nothing on this node: not their place in its memory, not
// their files, and not the way to another node.
func TestRoutesOfOneHostAreKeptApart(t *testing.T) {
	path, dir := filepath.Join(t.TempDir(), "routes.json"), t.TempDir()
	gateway := gatewayFor(t, newFakeCaddy(t), func(c *CaddyConfig) { c.UpstreamDir = dir })
	router := NewRouter(gateway)
	router.StatePath = path
	whole, part := publication("app.example.com"), publication("app.example.com")
	part.Target, part.Route.Path = "app.example.com/api", "/api"
	wrong := part
	wrong.Target = "app.example.com"
	if _, err := router.Execute(t.Context(), wrong); err == nil {
		t.Error("a route is published under another name than its own")
	}
	for _, action := range []control.Action{whole, part} {
		if _, err := router.Execute(t.Context(), action); err != nil {
			t.Fatal(err)
		}
	}
	files, _ := os.ReadDir(dir)
	if len(router.routes) != 2 || len(files) != 2 {
		t.Errorf("%d routes with %v", len(router.routes), files)
	}
	for _, file := range files {
		if !upstreamName(file.Name()) {
			t.Errorf("%s would never be removed", file.Name())
		}
	}
	remote := control.Endpoint{Allocation: "app-0", Node: "other"}
	if gatewaySocket("/run/x", *whole.Route, remote) == gatewaySocket("/run/x", *part.Route, remote) {
		t.Error("both use one socket")
	}
	// An older build reads a list, and would serve the path on the whole host.
	raw, _ := os.ReadFile(path)
	if json.Unmarshal(raw, &[]map[string]any{}) == nil {
		t.Errorf("an older node reads %s", raw)
	}
	again := NewRouter(gateway)
	again.StatePath = path
	if err := again.Restore(); err != nil || again.routes["app.example.com/api"].Path != "/api" {
		t.Errorf("restored %+v, %v", again.routes, err)
	}
	if _, err := router.Execute(t.Context(), control.Action{Kind: control.ActionRemoveRoute, Target: "app.example.com/api"}); err != nil || len(router.routes) != 1 {
		t.Errorf("left are %+v, %v", router.routes, err)
	}
}

// Paths, limits and the visitor's address, asked by hand from the Caddy that
// A4S_CADDY_TEST names.
func TestCaddySplitsAHost(t *testing.T) {
	caddy := startCaddy(t)
	workload := func(name string) []control.Endpoint {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, err := io.ReadAll(r.Body)
			if err != nil {
				return
			}
			fmt.Fprintf(w, "%s %s %d real=%s for=%s", name, r.URL.EscapedPath(), len(body), r.Header.Get("X-Real-Ip"), r.Header.Get("X-Forwarded-For"))
		}))
		t.Cleanup(server.Close)
		address, _ := url.Parse(server.URL)
		port, _ := strconv.Atoi(address.Port())
		return []control.Endpoint{{Allocation: name + "-0", Address: "127.0.0.1", Port: port}}
	}
	route := func(host, path, name string, change func(*control.RouteSnapshot)) control.RouteSnapshot {
		snapshot := control.RouteSnapshot{Host: host, Path: path, Workload: name, Port: 80, Exposure: "public", Endpoints: workload(name)}
		if change != nil {
			change(&snapshot)
		}
		return snapshot
	}
	routes := []control.RouteSnapshot{
		route("app.example.com", "", "main", func(r *control.RouteSnapshot) {
			r.Login, r.MaxBodyKB = adminLogin(), 2
		}),
		route("app.example.com", "/api", "api", func(r *control.RouteSnapshot) {
			r.MaxBodyKB, r.Block = 1, []control.RouteRule{{Path: "/api/secret"}}
		}),
		route("app.example.com", "/api/deep", "deep", nil),
		route("part.example.com", "/only", "only", nil),
	}
	secure := route("app2.example.com", "", "secure", func(r *control.RouteSnapshot) { r.Port = 443 })
	below := route("app2.example.com", "/api", "below", func(r *control.RouteSnapshot) { r.Port = 443 })
	routes = append(routes, secure, below)
	start := func(change func(*CaddyConfig)) *CaddyGateway {
		config := CaddyConfig{AdminAddress: caddy.admin, TLSInternal: true, UpstreamDir: t.TempDir(),
			Secrets: &passwords{values: map[string]string{"v1": loginPassword}}}
		if change != nil {
			change(&config)
		}
		gateway, err := NewCaddyGateway(config)
		if err != nil {
			t.Fatal(err)
		}
		for start := time.Now(); ; time.Sleep(100 * time.Millisecond) {
			if err = gateway.Apply(t.Context(), routes); err == nil {
				return gateway
			}
			if time.Since(start) > 20*time.Second {
				t.Fatalf("%v; Caddy said:\n%s", err, caddy.said())
			}
		}
	}
	ask := func(host, path, body string, headers ...string) string {
		t.Helper()
		connection, err := (&net.Dialer{}).DialContext(context.Background(), "tcp", "127.0.0.1:80")
		if err != nil {
			t.Fatal(err)
		}
		defer connection.Close()
		_ = connection.SetDeadline(time.Now().Add(5 * time.Second))
		fmt.Fprintf(connection, "POST %s HTTP/1.1\r\nHost: %s\r\nConnection: close\r\n%s", path, host, strings.Join(append(headers, ""), "\r\n"))
		if len(headers) > 0 && headers[len(headers)-1] == "Transfer-Encoding: chunked" {
			fmt.Fprintf(connection, "\r\n%x\r\n%s\r\n0\r\n\r\n", len(body), body)
		} else {
			fmt.Fprintf(connection, "Content-Length: %d\r\n\r\n%s", len(body), body)
		}
		response, err := http.ReadResponse(bufio.NewReader(connection), nil)
		if err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		defer response.Body.Close()
		said, _ := io.ReadAll(response.Body)
		return strings.TrimSpace(fmt.Sprintf("%d %s", response.StatusCode, said))
	}
	gateway := start(nil)
	right := "Authorization: Basic " + base64.StdEncoding.EncodeToString([]byte("admin:"+loginPassword))
	small, kilobyte := "x", strings.Repeat("x", 1024)
	const app = "app.example.com"
	for _, test := range []struct{ host, path, body, header, want string }{
		{app, "/api", small, "", "200 api /api 1"},
		{app, "/api/", small, "", "200 api /api/ 1"},
		{app, "/api/x?y=1", small, "", "200 api /api/x 1"},
		{app, "/API/x", small, "", "200 api /API/x 1"},
		{app, "/api/secret", small, "", "404"},
		{app, "/api/deep/x", small, "", "200 deep /api/deep/x 1"},
		{app, "/api/deeper", small, "", "200 api /api/deeper 1"},
		// None of these is a way around the password of the rest.
		{app, "/", small, "", "401"},
		{app, "/apix", small, "", "401"},
		{app, "/api/../admin", small, "", "401"},
		{app, "/api/%2e%2e/admin", small, "", "401"},
		{app, "/api/..%2fadmin", small, "", "401"},
		{app, "//api/../admin", small, "", "401"},
		{app, "/admin", small, right, "200 main /admin 1"},
		{app, "/api", kilobyte, "", "200 api /api 1024"},
		{app, "/api", kilobyte + "x", "", "413"},
		{app, "/api", kilobyte + "x", "Transfer-Encoding: chunked", "413"},
		{app, "/api/deep", kilobyte + kilobyte + kilobyte, "", "200 deep /api/deep 3072"},
		{app, "/admin", kilobyte + "x", right, "200 main /admin 1025"},
		{app, "/admin", kilobyte + kilobyte + "x", right, "413"},
		{"part.example.com", "/only/x", small, "", "200 only /only/x 1"},
		{"part.example.com", "/", small, "", "404"},
		{"part.example.com", "/onlyx", small, "", "404"},
	} {
		var headers []string
		if test.header != "" {
			headers = []string{test.header}
		}
		if got := ask(test.host, test.path, test.body, headers...); got != test.want && !strings.HasPrefix(got, test.want+" real=") {
			t.Errorf("%s%s with %d bytes: %q, want %q", test.host, test.path, len(test.body), got, test.want)
		}
	}
	for _, served := range routes {
		if problem := gateway.Check(t.Context(), served); problem != "" {
			t.Errorf("the check of %s finds %q", served.Key(), problem)
		}
	}
	// A visitor says who they are, and is believed only through the proxy.
	claims := []string{"CF-Connecting-IP: 203.0.113.7", "X-Forwarded-For: 198.51.100.9", "X-Real-IP: 198.51.100.9"}
	if got := ask(app, "/api", small, claims...); got != "200 api /api 1 real=127.0.0.1 for=127.0.0.1" {
		t.Errorf("without a proxy the workload hears %q", got)
	}
	for name, test := range map[string]struct{ proxy, want string }{
		"from the proxy":     {"127.0.0.0/8", "real=203.0.113.7 for=198.51.100.9, 127.0.0.1"},
		"from somebody else": {"192.0.2.0/24", "real=127.0.0.1 for=127.0.0.1"},
	} {
		gateway := start(func(c *CaddyConfig) {
			c.TrustedProxies, c.ClientHeader = []netip.Prefix{netip.MustParsePrefix(test.proxy)}, "CF-Connecting-IP"
		})
		if got := ask(app, "/api", small, claims...); got != "200 api /api 1 "+test.want {
			t.Errorf("%s the workload hears %q, want %q", name, got, test.want)
		}
		if same, err := gateway.InSync(t.Context(), routes); err != nil || !same {
			t.Errorf("Caddy runs something else than it was given: %t, %v", same, err)
		}
	}
}
