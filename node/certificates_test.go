package node

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/arcbjorn/a4s/control"
)

// certifier is a gateway whose certificates are what the test says.
type certifier struct {
	lacks   map[string]bool
	unknown bool
	refuses error
	asked   int
}

func (c *certifier) Apply(context.Context, []control.RouteSnapshot) error { return nil }

func (c *certifier) HasCertificate(_ context.Context, route control.RouteSnapshot) (bool, error) {
	if c.unknown {
		return false, errors.New("nobody listens")
	}
	return !c.lacks[route.Host], nil
}

func (c *certifier) StartOver(context.Context, []control.RouteSnapshot) error {
	c.asked++
	return c.refuses
}

func publicRoutes(hosts ...string) map[string]control.RouteSnapshot {
	routes := map[string]control.RouteSnapshot{}
	for _, host := range hosts {
		routes[host] = control.RouteSnapshot{Host: host, Workload: "web", Port: 443, Exposure: "public"}
	}
	return routes
}

// asks looks once a minute, as the node does, and returns the minutes at which
// the gateway was made to start over.
func asks(t *testing.T, router *Router, gateway *certifier, from time.Time, minutes int) []int {
	t.Helper()
	var at []int
	for minute := range minutes {
		before := gateway.asked
		_, err := router.ObtainCertificates(t.Context(), from.Add(time.Duration(minute)*time.Minute))
		if err != nil && !errors.Is(err, gateway.refuses) {
			t.Fatal(err)
		}
		if gateway.asked > before {
			at = append(at, minute)
		}
	}
	return at
}

// An authority issues few certificates for the same name, so a gateway that
// never gets one is made to ask less and less often.
func TestCertificatesAreAskedForRarely(t *testing.T) {
	const hour, day = 60, 24 * 60
	want := []int{5, 5 + hour, 5 + 7*hour, 5 + 7*hour + day, 5 + 7*hour + 2*day}
	for name, refuses := range map[string]error{
		"the gateway starts over":     nil,
		"nobody knows whether it did": errors.New("timeout"),
	} {
		t.Run(name, func(t *testing.T) {
			gateway := &certifier{lacks: map[string]bool{"a.example.com": true}, refuses: refuses}
			router := NewRouter(gateway)
			router.routes = publicRoutes("a.example.com", "b.example.com")
			if got := asks(t, router, gateway, time.Now(), 3*day); !slices.Equal(got, want) {
				t.Fatalf("asked at minutes %v, want %v", got, want)
			}
		})
	}
}

func TestCertificatesAreLeftToTheGateway(t *testing.T) {
	start := time.Now()
	for name, test := range map[string]struct {
		change func(*Router, *certifier)
		want   []int
	}{
		"all there":             {func(_ *Router, g *certifier) { g.lacks = nil }, nil},
		"cannot be found out":   {func(_ *Router, g *certifier) { g.unknown = true }, nil},
		"no longer published":   {func(r *Router, _ *certifier) { r.routes = publicRoutes("b.example.com") }, nil},
		"just reloaded":         {func(r *Router, _ *certifier) { r.reloaded(start.Add(4 * time.Minute)) }, []int{5}},
		"nothing changed":       {func(*Router, *certifier) {}, []int{1}},
		"another lacks one too": {func(_ *Router, g *certifier) { g.lacks["b.example.com"] = true }, []int{1}},
	} {
		t.Run(name, func(t *testing.T) {
			gateway := &certifier{lacks: map[string]bool{"a.example.com": true}}
			router := NewRouter(gateway)
			router.routes = publicRoutes("a.example.com", "b.example.com")
			if got := asks(t, router, gateway, start, 4); got != nil {
				t.Fatalf("asked at minutes %v already", got)
			}
			test.change(router, gateway)
			if got := asks(t, router, gateway, start.Add(4*time.Minute), 30); !slices.Equal(got, test.want) {
				t.Fatalf("asked at minutes %v, want %v", got, test.want)
			}
		})
	}
}

// A certificate that was there and is lost starts with the first wait again.
func TestCertificateThatArrivedIsForgotten(t *testing.T) {
	gateway := &certifier{lacks: map[string]bool{"a.example.com": true}}
	router := NewRouter(gateway)
	router.routes = publicRoutes("a.example.com")
	start := time.Now()
	asks(t, router, gateway, start, 10)
	gateway.lacks = nil
	asks(t, router, gateway, start.Add(10*time.Minute), 1)
	gateway.lacks = map[string]bool{"a.example.com": true}
	if got := asks(t, router, gateway, start.Add(11*time.Minute), 10); !slices.Equal(got, []int{5}) {
		t.Fatalf("asked at minutes %v", got)
	}
}

// So does one of a route that was withdrawn and published anew.
func TestWithdrawnRouteIsForgotten(t *testing.T) {
	gateway := &certifier{lacks: map[string]bool{"a.example.com": true}}
	router := NewRouter(gateway)
	router.routes = publicRoutes("a.example.com", "b.example.com")
	start := time.Now()
	asks(t, router, gateway, start, 10)
	router.routes = publicRoutes("b.example.com")
	asks(t, router, gateway, start.Add(10*time.Minute), 1)
	router.routes = publicRoutes("a.example.com", "b.example.com")
	if got := asks(t, router, gateway, start.Add(11*time.Minute), 10); !slices.Equal(got, []int{5}) {
		t.Fatalf("asked at minutes %v", got)
	}
}

// A gateway that is given its routes asks by itself, and is not made to do it
// again right after.
func TestGivingRoutesRestartsTheWait(t *testing.T) {
	gateway := &certifier{lacks: map[string]bool{"a.example.com": true}}
	router := NewRouter(gateway)
	router.routes = publicRoutes("a.example.com")
	asks(t, router, gateway, time.Now().Add(-time.Hour), 1)
	if err := router.apply(t.Context(), router.routes); err != nil {
		t.Fatal(err)
	}
	if got := asks(t, router, gateway, time.Now(), 4); got != nil {
		t.Fatalf("asked at minutes %v", got)
	}
}

func TestGatewayKnowsWhichCertificatesItLacks(t *testing.T) {
	t.Parallel() // it waits, and nothing else has to
	served, _ := site(t, true, http.StatusOK)
	bare := httptest.NewUnstartedServer(http.NotFoundHandler())
	bare.Config.ErrorLog = log.New(io.Discard, "", 0)
	bare.TLS = &tls.Config{GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
		return nil, errors.New("no certificate available")
	}}
	// httptest adds a certificate of its own, which is used without this.
	bare.TLS.GetConfigForClient = func(*tls.ClientHelloInfo) (*tls.Config, error) {
		return &tls.Config{GetCertificate: bare.TLS.GetCertificate}, nil
	}
	bare.StartTLS()
	t.Cleanup(bare.Close)
	lacking := served
	lacking.Port = bare.Listener.Addr().(*net.TCPAddr).Port

	with := func(route control.RouteSnapshot, port int, exposure string) control.RouteSnapshot {
		route.Port, route.Exposure = port, exposure
		return route
	}
	gateway, err := NewCaddyGateway(CaddyConfig{})
	if err != nil {
		t.Fatal(err)
	}
	for name, test := range map[string]struct {
		route     control.RouteSnapshot
		has, fail bool
	}{
		"has one":                {route: served, has: true},
		"lacks one":              {route: lacking},
		"nobody listens":         {route: with(served, 1, "public"), fail: true},
		"plain route":            {route: with(served, plainPort, "public"), has: true},
		"tailnet needs no other": {route: with(lacking, lacking.Port, "tailnet"), has: true},
	} {
		has, err := gateway.HasCertificate(t.Context(), test.route)
		if has != test.has || (err != nil) != test.fail {
			t.Errorf("%s: %v, %v", name, has, err)
		}
	}
	if got := gateway.Check(t.Context(), lacking); got != "the gateway has no certificate for this name" {
		t.Errorf("the route's check says %q", got)
	}
}

// Each name has a certificate of its own, so one can lack it while the others have theirs.
func TestEveryNameNeedsItsCertificate(t *testing.T) {
	server := httptest.NewUnstartedServer(http.NotFoundHandler())
	server.Config.ErrorLog = log.New(io.Discard, "", 0)
	server.TLS = &tls.Config{GetConfigForClient: func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
		if hello.ServerName != "lost.example.com" {
			return nil, nil
		}
		return &tls.Config{GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
			return nil, errors.New("no certificate available")
		}}, nil
	}}
	server.StartTLS()
	t.Cleanup(server.Close)
	gateway, err := NewCaddyGateway(CaddyConfig{})
	if err != nil {
		t.Fatal(err)
	}
	route := control.RouteSnapshot{Host: "example.com", Port: server.Listener.Addr().(*net.TCPAddr).Port, Exposure: "public"}
	for _, test := range []struct {
		aliases []string
		has     bool
	}{{nil, true}, {[]string{"www.example.com"}, true}, {[]string{"www.example.com", "lost.example.com"}, false}} {
		route.Aliases = test.aliases
		if has, err := gateway.HasCertificate(t.Context(), route); has != test.has || err != nil {
			t.Errorf("with %q: %v, %v", test.aliases, has, err)
		}
	}
}

func TestOnlyStartingOverForcesAReload(t *testing.T) {
	var forced []string
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		forced = append(forced, r.Header.Get("Cache-Control"))
	}))
	t.Cleanup(server.Close)
	gateway, err := NewCaddyGateway(CaddyConfig{AdminAddress: server.URL})
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(gateway.Apply(t.Context(), servingSnapshot()),
		gateway.StartOver(t.Context(), servingSnapshot())); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(forced, []string{"", "must-revalidate"}) {
		t.Fatalf("Cache-Control was %q", forced)
	}
}

// authority is as much of an ACME server as Caddy needs, for a real system and
// a test system. Every name counts as proven. While loses is set, the real one
// issues certificates and then does not find them.
type authority struct {
	mu     sync.Mutex
	server *httptest.Server
	key    *ecdsa.PrivateKey
	root   *x509.Certificate
	certs  map[string][]byte
	loses  bool
	issued map[string]int
}

func newAuthority(t *testing.T) *authority {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test authority"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(1000 * time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, key.Public(), key)
	if err != nil {
		t.Fatal(err)
	}
	root, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	a := &authority{key: key, root: root, certs: map[string][]byte{}, issued: map[string]int{}, loses: true}
	a.server = httptest.NewTLSServer(a)
	t.Cleanup(a.server.Close)
	return a
}

func (a *authority) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	defer a.mu.Unlock()
	system, step, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
	base := a.server.URL + "/" + system + "/"
	var envelope struct{ Payload string }
	_ = json.NewDecoder(r.Body).Decode(&envelope)
	payload, _ := base64.RawURLEncoding.DecodeString(envelope.Payload)
	w.Header().Set("Replay-Nonce", rand.Text())
	answer := func(status int, body any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(body)
	}
	order := map[string]any{"status": "ready", "authorizations": []string{}, "finalize": base + "finalize"}
	switch step {
	case "directory":
		answer(http.StatusOK, map[string]any{
			"newNonce": base + "nonce", "newAccount": base + "account", "newOrder": base + "order",
		})
	case "nonce":
	case "account":
		w.Header().Set("Location", base+"account/1")
		answer(http.StatusCreated, map[string]any{"status": "valid"})
	case "order":
		w.Header().Set("Location", base+"order/1")
		answer(http.StatusCreated, order)
	case "finalize":
		var request struct{ CSR string }
		_ = json.Unmarshal(payload, &request)
		der, _ := base64.RawURLEncoding.DecodeString(request.CSR)
		csr, err := x509.ParseCertificateRequest(der)
		if err != nil {
			answer(http.StatusBadRequest, map[string]any{"detail": err.Error()})
			return
		}
		a.issued[system]++
		serial := int64(100 + len(a.certs))
		leaf, _ := x509.CreateCertificate(rand.Reader, &x509.Certificate{
			SerialNumber: big.NewInt(serial), DNSNames: csr.DNSNames,
			NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(900 * time.Hour),
			KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		}, a.root, csr.PublicKey, a.key)
		path := fmt.Sprintf("cert/%d", serial)
		a.certs[path] = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: leaf})
		order["status"], order["certificate"] = "valid", base+path
		w.Header().Set("Location", base+"order/1")
		answer(http.StatusOK, order)
	default:
		chain := a.certs[step]
		if chain == nil || a.loses && system == "real" {
			w.Header().Set("Content-Type", "application/problem+json")
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"type":"urn:ietf:params:acme:error:malformed","detail":"Certificate not found","status":404}`))
			return
		}
		w.Header().Set("Content-Type", "application/pem-certificate-chain")
		_, _ = w.Write(chain)
	}
}

func (a *authority) count() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.issued["real"]
}

// The reason for all of this, with the Caddy that A4S_CADDY_TEST names. It takes
// port 80 and about two minutes, so run it on a machine that serves nothing.
func TestCaddyGivesUpAndIsMadeToAskAgain(t *testing.T) {
	binary := os.Getenv("A4S_CADDY_TEST")
	if binary == "" {
		t.Skip("set A4S_CADDY_TEST to a Caddy binary, on a machine that serves nothing")
	}
	free := func() int {
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer listener.Close()
		return listener.Addr().(*net.TCPAddr).Port
	}
	issuer, dir := newAuthority(t), t.TempDir()
	trusted := filepath.Join(dir, "authority.pem")
	if err := os.WriteFile(trusted, pem.EncodeToMemory(&pem.Block{
		Type: "CERTIFICATE", Bytes: issuer.server.Certificate().Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	admin := fmt.Sprintf("127.0.0.1:%d", free())
	first := filepath.Join(dir, "caddy.json")
	if err := os.WriteFile(first, fmt.Appendf(nil, `{"admin":{"listen":%q}}`, admin), 0o600); err != nil {
		t.Fatal(err)
	}
	output, err := os.Create(filepath.Join(dir, "caddy.log"))
	if err != nil {
		t.Fatal(err)
	}
	defer output.Close()
	caddy := exec.CommandContext(t.Context(), binary, "run", "--config", first)
	caddy.Env = append(os.Environ(), "XDG_DATA_HOME="+dir, "XDG_CONFIG_HOME="+dir, "HOME="+dir)
	caddy.Stdout, caddy.Stderr = output, output
	if err := caddy.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = caddy.Process.Kill(); _ = caddy.Wait() }()
	logged := func() string {
		raw, _ := os.ReadFile(output.Name())
		return string(raw)
	}
	wait := func(what string, limit time.Duration, done func() bool) {
		t.Helper()
		for end := time.Now().Add(limit); !done(); time.Sleep(200 * time.Millisecond) {
			if time.Now().After(end) {
				t.Fatalf("%s did not happen; Caddy said:\n%s", what, logged())
			}
		}
	}

	gateway, err := NewCaddyGateway(CaddyConfig{AdminAddress: admin})
	if err != nil {
		t.Fatal(err)
	}
	gateway.issuer = map[string]any{
		"ca": issuer.server.URL + "/real/directory", "test_ca": issuer.server.URL + "/test/directory",
		"trusted_roots_pem_files": []string{trusted},
	}
	route := servingSnapshot()[0]
	route.Port = free()
	router := NewRouter(gateway)
	router.routes[route.Host] = route
	wait("the start", 30*time.Second, func() bool {
		restored, err := router.Reassert(t.Context())
		return restored && err == nil
	})

	wait("giving up", 3*time.Minute, func() bool { return strings.Contains(logged(), "job failed") })
	if got := issuer.count(); got != 2 {
		t.Fatalf("%d certificates were issued until Caddy gave up, want 2", got)
	}
	has := func() bool {
		held, err := gateway.HasCertificate(t.Context(), route)
		return held && err == nil
	}
	if has() {
		t.Fatal("there is a certificate already")
	}
	issuer.mu.Lock()
	issuer.loses = false
	issuer.mu.Unlock()

	// The configuration alone changes nothing, and neither does looking.
	now := time.Now()
	if err := gateway.Apply(t.Context(), []control.RouteSnapshot{route}); err != nil {
		t.Fatal(err)
	}
	if hosts, err := router.ObtainCertificates(t.Context(), now); hosts != nil || err != nil {
		t.Fatalf("asked at once for %v: %v", hosts, err)
	}
	time.Sleep(5 * time.Second)
	if has() || issuer.count() != 2 {
		t.Fatal("Caddy asked again by itself, so none of this is needed")
	}

	hosts, err := router.ObtainCertificates(t.Context(), now.Add(certificateWaits[0]))
	if err != nil || !slices.Equal(hosts, []string{route.Host}) {
		t.Fatalf("asked for %v: %v", hosts, err)
	}
	wait("the certificate", 30*time.Second, has)
	if got := issuer.count(); got != 3 {
		t.Fatalf("%d certificates were issued, want 3", got)
	}
}
