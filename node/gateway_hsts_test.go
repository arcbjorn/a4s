package node

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/arcbjorn/a4s/control"
)

func aYear() *control.HSTS {
	return &control.HSTS{MaxAge: new(control.Duration(365 * 24 * time.Hour)), IncludeSubdomains: true}
}

// The header comes first, and on a tailnet route only for those it answers at all.
func TestHSTSComesBeforeEverythingElse(t *testing.T) {
	for _, exposure := range []string{"public", "tailnet"} {
		route := servingSnapshot()[0]
		plain, _ := json.Marshal(rendered(t, route))
		if strings.Contains(string(plain), "Strict-Transport-Security") {
			t.Fatalf("%s: sent without being asked for", exposure)
		}
		route.Exposure, route.Block, route.HSTS = exposure, testRules, aYear()
		servers := rendered(t, route)["http"].(map[string]any)["servers"].(map[string]any)
		for i, entry := range servers["a4s-443"].(map[string]any)["routes"].([]any) {
			raw, _ := json.Marshal(entry)
			if strings.Contains(string(raw), "Strict-Transport-Security") != (i == 0) {
				t.Errorf("%s: route %d is %s", exposure, i, raw)
			}
			if i == 0 && strings.Contains(string(raw), "remote_ip") != (exposure == "tailnet") {
				t.Errorf("%s: sent to others: %s", exposure, raw)
			}
		}
	}
}

// What a browser gets from the Caddy that A4S_CADDY_TEST names.
func TestCaddySendsHSTS(t *testing.T) {
	caddy := startCaddy(t)
	workload := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/own" {
			w.Header().Set("Strict-Transport-Security", "max-age=1")
		}
		if r.URL.Path == "/missing" {
			w.WriteHeader(http.StatusNotFound)
		}
		fmt.Fprint(w, "workload")
	}))
	defer workload.Close()
	address, _ := url.Parse(workload.URL)
	port, _ := strconv.Atoi(address.Port())
	gateway, err := NewCaddyGateway(CaddyConfig{AdminAddress: caddy.admin, TLSInternal: true})
	if err != nil {
		t.Fatal(err)
	}
	route := control.RouteSnapshot{Host: "app.example.com", Workload: "app", Port: 443, Exposure: "public",
		Block: testRules, HSTS: aYear(),
		Endpoints: []control.Endpoint{{Allocation: "app-0", Address: "127.0.0.1", Port: port}}}
	other, empty := route, route
	other.Host, other.HSTS = "other.example.com", nil
	empty.Host, empty.Endpoints = "empty.example.com", nil
	routes := []control.RouteSnapshot{route, other, empty}
	for start := time.Now(); ; time.Sleep(200 * time.Millisecond) {
		if err = gateway.Apply(t.Context(), routes); err == nil {
			break
		}
		if time.Since(start) > 30*time.Second {
			t.Fatalf("%v; Caddy said:\n%s", err, caddy.said())
		}
	}
	for _, served := range routes[:2] {
		if problem := gateway.Check(t.Context(), served); problem != "" {
			t.Fatalf("the check of %s finds %q", served.Host, problem)
		}
	}
	year := "max-age=31536000; includeSubDomains"
	for _, test := range []struct {
		host, path string
		status     int
		want       []string
	}{
		{route.Host, "/", http.StatusOK, []string{year}},
		{route.Host, "/missing", http.StatusNotFound, []string{year}},
		{route.Host, "/own", http.StatusOK, []string{year}},
		{route.Host, "/exact", http.StatusNotFound, []string{year}},
		{empty.Host, "/", http.StatusServiceUnavailable, []string{year}},
		{other.Host, "/", http.StatusOK, nil},
		{other.Host, "/own", http.StatusOK, []string{"max-age=1"}},
	} {
		client := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{
			DisableKeepAlives: true,
			TLSClientConfig:   &tls.Config{ServerName: test.host, InsecureSkipVerify: true},
			DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, network, "127.0.0.1:443")
			},
		}}
		response, err := client.Get("https://" + test.host + test.path)
		if err != nil {
			t.Fatalf("%s%s: %v", test.host, test.path, err)
		}
		_ = response.Body.Close()
		if got := response.Header.Values("Strict-Transport-Security"); response.StatusCode != test.status || !slices.Equal(got, test.want) {
			t.Errorf("%s%s: %d with %q, want %d with %q", test.host, test.path, response.StatusCode, got, test.status, test.want)
		}
	}
	if same, err := gateway.InSync(t.Context(), routes); err != nil || !same {
		t.Errorf("Caddy runs something else than it was given: %t, %v", same, err)
	}
}
