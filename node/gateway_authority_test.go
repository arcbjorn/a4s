package node

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/arcbjorn/a4s/control"
)

// localAuthority issues certificates as Caddy does for names that no public authority knows.
type localAuthority struct {
	certificate *x509.Certificate
	key         *ecdsa.PrivateKey
}

func newLocalAuthority(t *testing.T, name string) *localAuthority {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: name}, IsCA: true, BasicConstraintsValid: true,
		KeyUsage: x509.KeyUsageCertSign, NotBefore: time.Now().Add(-48 * time.Hour), NotAfter: time.Now().Add(time.Hour)}
	raw, err := x509.CreateCertificate(rand.Reader, template, template, key.Public(), key)
	if err != nil {
		t.Fatal(err)
	}
	certificate, err := x509.ParseCertificate(raw)
	if err != nil {
		t.Fatal(err)
	}
	return &localAuthority{certificate, key}
}

func (a *localAuthority) pem() string {
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: a.certificate.Raw}))
}

func (a *localAuthority) issue(t *testing.T, host string, until time.Time) *tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := x509.CreateCertificate(rand.Reader, &x509.Certificate{SerialNumber: big.NewInt(2), DNSNames: []string{host},
		NotBefore: until.Add(-12 * time.Hour), NotAfter: until, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}, a.certificate, key.Public(), a.key)
	if err != nil {
		t.Fatal(err)
	}
	return &tls.Certificate{Certificate: [][]byte{raw}, PrivateKey: key}
}

// A certificate that the gateway issued by itself has to be good as well: of the authority that the gateway
// has, for this name, and still valid. They last for hours, so one that is not renewed is noticed.
func TestTheGatewayVouchesForItsOwnCertificates(t *testing.T) {
	const host = "logs.example.internal"
	first, second := newLocalAuthority(t, "first"), newLocalAuthority(t, "second")
	valid := time.Now().Add(time.Hour)
	var served atomic.Pointer[tls.Certificate]
	site := httptest.NewUnstartedServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	site.Config.ErrorLog = log.New(io.Discard, "", 0)
	site.TLS = &tls.Config{GetConfigForClient: func(*tls.ClientHelloInfo) (*tls.Config, error) {
		return &tls.Config{Certificates: []tls.Certificate{*served.Load()}}, nil
	}}
	site.StartTLS()
	t.Cleanup(site.Close)

	var says atomic.Pointer[localAuthority]
	var asked atomic.Int32
	admin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if asked.Add(1); r.URL.Path != "/pki/ca/local" || r.Method != http.MethodGet {
			t.Errorf("it is asked for %s %s", r.Method, r.URL.Path)
		}
		authority := says.Load()
		if authority == nil {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"id": "local", "root_certificate": authority.pem()})
	}))
	t.Cleanup(admin.Close)
	gateway, err := NewCaddyGateway(CaddyConfig{AdminAddress: strings.TrimPrefix(admin.URL, "http://")})
	if err != nil {
		t.Fatal(err)
	}
	route := control.RouteSnapshot{Host: host, Workload: "logs", Port: site.Listener.Addr().(*net.TCPAddr).Port, Exposure: "tailnet"}
	check := func(what, want string, questions int32) {
		t.Helper()
		before := asked.Load()
		problem := gateway.Check(t.Context(), route)
		if (problem == "") != (want == "") || !strings.Contains(problem, want) {
			t.Errorf("%s: %q, want %q", what, problem, want)
		}
		if got := asked.Load() - before; got != questions {
			t.Errorf("%s: %d questions, want %d", what, got, questions)
		}
	}

	served.Store(first.issue(t, host, valid))
	check("it does not say", "does not say who vouches for its own certificates: it answers 500", 1)
	says.Store(first)
	check("its own", "", 1)
	check("once more", "", 0)
	served.Store(first.issue(t, "other.example.internal", valid))
	check("another name", "certificate is valid for other.example.internal", 1)
	served.Store(first.issue(t, host, time.Now().Add(-time.Minute)))
	check("not renewed", "expired", 1)
	served.Store(second.issue(t, host, valid))
	check("of somebody else", "unknown authority", 1)
	// It lost its data and made another authority. That is no fault of the route.
	says.Store(second)
	check("of its new one", "", 1)
	check("which is kept too", "", 0)

	// Without encryption there is no certificate, and nothing to ask for. An authority would only be made for that.
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	before := asked.Load()
	route.Port = plainPort
	if gateway.own.roots = nil; gateway.checkName(ctx, route, host, nil) == "" || asked.Load() != before {
		t.Error("the gateway is asked for its authority without a need")
	}
}

// The same with the Caddy that A4S_CADDY_TEST names: it says who vouches, and its certificates lead there.
func TestCaddyVouchesForItsOwnCertificates(t *testing.T) {
	caddy := startCaddy(t)
	gateway, err := NewCaddyGateway(CaddyConfig{AdminAddress: caddy.admin})
	if err != nil {
		t.Fatal(err)
	}
	upstream := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	t.Cleanup(upstream.Close)
	at := upstream.Listener.Addr().(*net.TCPAddr)
	route := servingSnapshot()[0]
	route.Host, route.Exposure, route.Port, route.Aliases = "logs.example.internal", "tailnet", freePort(t), []string{"*.logs.example.internal"}
	route.Endpoints = []control.Endpoint{{Allocation: "logs-0", Address: at.IP.String(), Port: at.Port}}
	for end := time.Now().Add(20 * time.Second); ; time.Sleep(200 * time.Millisecond) {
		if err = gateway.Apply(t.Context(), []control.RouteSnapshot{route}); err == nil || time.Now().After(end) {
			break
		}
	}
	if err != nil {
		t.Fatalf("%v; Caddy said:\n%s", err, caddy.said())
	}
	problem := "not asked"
	for end := time.Now().Add(20 * time.Second); problem != "" && time.Now().Before(end); time.Sleep(200 * time.Millisecond) {
		problem = gateway.Check(t.Context(), route)
	}
	if problem != "" {
		t.Fatalf("%s; Caddy said:\n%s", problem, caddy.said())
	}
	// The host does not come to trust that authority. Caddy says so, and says as well when it installs one.
	if said := caddy.said(); strings.Contains(said, "installing root certificate") || !strings.Contains(said, "trust store installation disabled") {
		t.Errorf("Caddy changes whom this host trusts:\n%s", said)
	}
	// Somebody else's authority is not enough.
	gateway.own.roots, gateway.own.said = x509.NewCertPool(), "another"
	if problem := gateway.Check(t.Context(), route); problem != "" {
		t.Errorf("it is not asked again: %s", problem)
	}
}
