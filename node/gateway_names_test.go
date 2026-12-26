package node

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/arcbjorn/a4s/control"
)

func TestAccessLogFileIsAbsolute(t *testing.T) {
	if _, err := NewCaddyGateway(CaddyConfig{AccessLog: true, AccessLogFile: "access.log"}); err == nil {
		t.Error("a relative path would be wherever Caddy was started")
	}
	caddy := newFakeCaddy(t)
	gateway := gatewayFor(t, caddy, func(c *CaddyConfig) { c.AccessLogFile = "/var/log/access.log" })
	if err := gateway.Apply(t.Context(), servingSnapshot()); err != nil {
		t.Fatal(err)
	}
	if raw, _ := json.Marshal(caddy.last(t)); strings.Contains(string(raw), `"logging"`) {
		t.Errorf("the log is off and has a file: %s", raw)
	}
}

// The Caddy that A4S_CADDY_TEST names serves a route under all its names, each with its
// own certificate, and writes who asked for what into a file.
func TestCaddyServesEveryName(t *testing.T) {
	caddy := startCaddy(t)
	workload := func(name string) []control.Endpoint {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, name, " as ", r.Host) }))
		t.Cleanup(server.Close)
		address, _ := url.Parse(server.URL)
		port, _ := strconv.Atoi(address.Port())
		return []control.Endpoint{{Allocation: name + "-0", Address: "127.0.0.1", Port: port}}
	}
	file := filepath.Join(t.TempDir(), "access.log")
	gateway, err := NewCaddyGateway(CaddyConfig{AdminAddress: caddy.admin, TLSInternal: true, UpstreamDir: t.TempDir(), AccessLog: true, AccessLogFile: file})
	if err != nil {
		t.Fatal(err)
	}
	site := control.RouteSnapshot{Host: "example.com", Aliases: []string{"www.example.com", "*.shop.example.com"}, Workload: "site", Port: 443,
		Exposure: "public", Endpoints: workload("site"), Block: []control.RouteRule{{Path: "/secret"}}}
	api := control.RouteSnapshot{Host: "www.example.com", Aliases: []string{"api.example.com"}, Path: "/api", Workload: "api", Port: 443, Exposure: "public", Endpoints: workload("api")}
	plain := control.RouteSnapshot{Host: "plain.example.com", Aliases: []string{"www.plain.example.com"}, Workload: "plain", Port: 80, Exposure: "public", Endpoints: workload("plain")}
	routes := []control.RouteSnapshot{site, api, plain}
	for start := time.Now(); ; time.Sleep(100 * time.Millisecond) {
		if err = gateway.Apply(t.Context(), routes); err == nil {
			break
		}
		if time.Since(start) > 20*time.Second {
			t.Fatalf("%v; Caddy said:\n%s", err, caddy.said())
		}
	}
	for _, route := range routes {
		if problem := gateway.Check(t.Context(), route); problem != "" {
			t.Fatalf("%s: %q; Caddy said:\n%s", route.Key(), problem, caddy.said())
		}
	}
	more := site
	more.Aliases = append(slices.Clone(site.Aliases), "new.example.com")
	if problem := gateway.Check(t.Context(), more); problem != "new.example.com: the gateway has no certificate for this name" {
		t.Errorf("a name the gateway was not given: %q", problem)
	}
	client := &http.Client{Transport: localTransport(), CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	for _, test := range []struct{ url, want string }{
		{"https://example.com/", "200 site as example.com"},
		{"https://www.example.com/", "200 site as www.example.com"},
		{"https://a.shop.example.com/", "200 site as a.shop.example.com"},
		{"https://www.example.com/secret", "404 "},
		{"https://www.example.com/api/x", "200 api as www.example.com"},
		{"https://example.com/api/x", "200 site as example.com"},
		{"https://api.example.com/api", "200 api as api.example.com"},
		{"https://api.example.com/", "404 "},
		{"http://plain.example.com/", "200 plain as plain.example.com"},
		{"http://www.plain.example.com/", "200 plain as www.plain.example.com"},
		{"http://www.example.com/", "308 "},
	} {
		if got := get(t, client, test.url); got != test.want {
			t.Errorf("%s: %q, want %q", test.url, got, test.want)
		}
	}
	var hosts []string
	for start := time.Now(); len(hosts) < 11 && time.Since(start) < 5*time.Second; time.Sleep(50 * time.Millisecond) {
		hosts = nil
		raw, _ := os.ReadFile(file)
		for line := range strings.Lines(string(raw)) {
			var entry struct{ Request struct{ Host, URI string } }
			if err := json.Unmarshal([]byte(line), &entry); err != nil {
				t.Fatalf("%v: %s", err, line)
			}
			hosts = append(hosts, entry.Request.Host+entry.Request.URI)
		}
	}
	// Caddy's own redirect to HTTPS is logged as well where the port has a route.
	if len(hosts) < 10 || hosts[0] != "example.com/" || hosts[1] != "www.example.com/" || strings.Contains(strings.Join(hosts, " "), "new.example.com") {
		t.Errorf("the file has %q", hosts)
	}
	if strings.Contains(caddy.said(), "http.log.access") {
		t.Error("the lines are in the other log as well")
	}
	if info, err := os.Stat(file); err != nil || info.Mode().Perm()&0o077 != 0 {
		t.Errorf("everybody can read who came by: %v, %v", info.Mode(), err)
	}
	if same, err := gateway.InSync(t.Context(), routes); err != nil || !same {
		t.Errorf("Caddy runs something else than it was given: %t, %v", same, err)
	}
}

// localTransport connects to this machine whatever the name, and takes any certificate.
func localTransport() *http.Transport {
	return &http.Transport{
		DisableKeepAlives: true, TLSClientConfig: &tls.Config{InsecureSkipVerify: true},
		DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
			_, port, err := net.SplitHostPort(address)
			if err != nil {
				return nil, err
			}
			return (&net.Dialer{}).DialContext(ctx, network, net.JoinHostPort("127.0.0.1", port))
		},
	}
}

func get(t *testing.T, client *http.Client, url string) string {
	t.Helper()
	response, err := client.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatal(err)
	}
	return fmt.Sprintf("%d %s", response.StatusCode, body)
}
