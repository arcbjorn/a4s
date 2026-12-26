package node

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/arcbjorn/a4s/control"
)

// The Caddy that A4S_CADDY_TEST names writes a line for every visitor and none for this
// node's own checks, and says nobody's password.
func TestCaddyLogsRequests(t *testing.T) {
	caddy := startCaddy(t)
	workload := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.SetCookie(w, &http.Cookie{Name: "session", Value: "given-cookie"})
		fmt.Fprint(w, "hello")
	}))
	defer workload.Close()
	address, _ := url.Parse(workload.URL)
	port, _ := strconv.Atoi(address.Port())
	gateway, err := NewCaddyGateway(CaddyConfig{AdminAddress: caddy.admin, TLSInternal: true, AccessLog: true, UpstreamDir: t.TempDir(),
		TrustedProxies: []netip.Prefix{netip.MustParsePrefix("127.0.0.0/8")}, ClientHeader: "CF-Connecting-IP",
		Secrets: &passwords{values: map[string]string{"v1": loginPassword}}})
	if err != nil {
		t.Fatal(err)
	}
	route := control.RouteSnapshot{Host: "app.example.com", Workload: "app", Port: 80, Exposure: "public", Login: adminLogin(),
		Endpoints: []control.Endpoint{{Allocation: "app-0", Address: "127.0.0.1", Port: port}}}
	routes := []control.RouteSnapshot{route}
	for start := time.Now(); ; time.Sleep(100 * time.Millisecond) {
		if err = gateway.Apply(t.Context(), routes); err == nil {
			break
		}
		if time.Since(start) > 20*time.Second {
			t.Fatalf("%v; Caddy said:\n%s", err, caddy.said())
		}
	}
	if problem := gateway.Check(t.Context(), route); problem != "" {
		t.Fatalf("the check finds %q", problem)
	}
	ask := func(path, agent, password string) {
		t.Helper()
		request, _ := http.NewRequest(http.MethodPost, "http://127.0.0.1"+path, strings.NewReader("body"))
		request.Host = "app.example.com"
		request.Header.Set("User-Agent", agent)
		request.Header.Set("Cookie", "session=sent-cookie")
		request.Header.Set("CF-Connecting-IP", "203.0.113.7")
		request.SetBasicAuth("admin", password)
		response, err := http.DefaultClient.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		_ = response.Body.Close()
	}
	ask("/right?x=1", "Mozilla", loginPassword)
	ask("/wrong", "Mozilla", "a wrong password")
	ask("/last", "Mozilla", loginPassword)

	type line struct {
		Status  int
		Request struct {
			Method, URI, Host string
			ClientIP          string `json:"client_ip"`
			Headers           map[string][]string
		}
	}
	var seen []string
	var raw []byte
	for start := time.Now(); time.Since(start) < 5*time.Second; time.Sleep(50 * time.Millisecond) {
		if raw, err = os.ReadFile(caddy.log); err != nil {
			t.Fatal(err)
		}
		seen = nil
		for text := range strings.Lines(string(raw)) {
			if !strings.Contains(text, `"http.log.access"`) && !strings.Contains(text, `"http.log.access.`) {
				continue
			}
			var entry line
			if err := json.Unmarshal([]byte(text), &entry); err != nil {
				t.Fatalf("%v: %s", err, text)
			}
			seen = append(seen, fmt.Sprint(entry.Status, entry.Request.Method, entry.Request.Host, entry.Request.URI, entry.Request.ClientIP, entry.Request.Headers["User-Agent"]))
		}
		if len(seen) >= 3 {
			break
		}
	}
	want := []string{
		"200 POST app.example.com /right?x=1 203.0.113.7 [Mozilla]",
		"401 POST app.example.com /wrong 203.0.113.7 [Mozilla]",
		"200 POST app.example.com /last 203.0.113.7 [Mozilla]",
	}
	for i := range want {
		want[i] = strings.ReplaceAll(want[i], " ", "")
	}
	got := strings.ReplaceAll(strings.Join(seen, "\n"), " ", "")
	if got != strings.Join(want, "\n") {
		t.Errorf("logged\n%s\nwant\n%s", got, strings.Join(want, "\n"))
	}
	for _, secret := range []string{"sent-cookie", "given-cookie", loginPassword, "a wrong password", "YWRtaW4", "$2a$"} {
		if strings.Contains(string(raw), secret) {
			t.Errorf("the log says %q", secret)
		}
	}
	if same, err := gateway.InSync(t.Context(), routes); err != nil || !same {
		t.Errorf("Caddy runs something else than it was given: %t, %v", same, err)
	}
}

func TestAccessLogCanBeOff(t *testing.T) {
	caddy := newFakeCaddy(t)
	gateway := gatewayFor(t, caddy, nil)
	if err := gateway.Apply(t.Context(), servingSnapshot()); err != nil {
		t.Fatal(err)
	}
	if raw, _ := json.Marshal(caddy.last(t)); strings.Contains(string(raw), `"logs"`) || strings.Contains(string(raw), "log_skip") {
		t.Errorf("it logs: %s", raw)
	}
}
