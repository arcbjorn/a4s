package node

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/arcbjorn/a4s/control"
)

// CertificateKeeper is a gateway that gets certificates from a public
// authority by itself, and can be made to start over.
type CertificateKeeper interface {
	// HasCertificate reports whether the gateway can serve this route
	// encrypted. An error means that it could not be found out. A route that
	// needs no public certificate has what it needs.
	HasCertificate(context.Context, control.RouteSnapshot) (bool, error)
	// StartOver makes the gateway ask again for every certificate it lacks.
	StartOver(context.Context, []control.RouteSnapshot) error
}

// certificateWaits are how long a route may be without its certificate before
// the gateway is made to start over: the first time, the second, and so on. The
// last one repeats.
//
// Caddy retries by itself for 30 days, except in one case: its trial run
// against the authority's test system succeeds and the real one fails again.
// Then it stops for good. That is what a certificate looks like that was
// issued and could not be downloaded.
//
// Starting over can use up two certificates, and Let's Encrypt issues five for
// the same name in a week. So this asks once soon, for a fault that passes, and
// then rarely.
var certificateWaits = []time.Duration{5 * time.Minute, time.Hour, 6 * time.Hour, 24 * time.Hour}

// certificateWait is a route that lacks its certificate.
type certificateWait struct {
	// since is when it was first seen like that, or last asked for.
	since time.Time
	asked int
}

func (w certificateWait) due(now time.Time) bool {
	return now.Sub(w.since) >= certificateWaits[min(w.asked, len(certificateWaits)-1)]
}

// ObtainCertificates makes the gateway start over if a route has been without
// its certificate for too long, and returns the hosts that lacked one then.
//
// The waits are kept in memory. A node that restarts begins with the first one
// again, so one that keeps crashing never gets to ask.
func (r *Router) ObtainCertificates(ctx context.Context, now time.Time) ([]string, error) {
	keeper, ok := r.backend.(CertificateKeeper)
	if !ok {
		return nil, nil
	}
	r.mu.Lock()
	routes := ordered(r.routes)
	r.mu.Unlock()

	// Without the lock, so that a gateway that hangs does not hold up a route.
	has := map[string]bool{}
	for _, route := range routes {
		if held, err := keeper.HasCertificate(ctx, route); err == nil {
			has[route.Key()] = held
		}
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	var missing []string
	due := false
	for host := range r.uncertified {
		if _, published := r.routes[host]; !published || has[host] {
			delete(r.uncertified, host)
		}
	}
	for _, route := range ordered(r.routes) {
		if held, known := has[route.Key()]; !known || held {
			continue
		}
		wait, waiting := r.uncertified[route.Key()]
		if !waiting {
			wait = certificateWait{since: now}
			r.uncertified[route.Key()] = wait
		}
		missing = append(missing, route.Key())
		due = due || wait.due(now)
	}
	if !due {
		return nil, nil
	}
	// It asks for all of them, so all of them have to wait longer now. Counted
	// before the outcome is known: a request that seemed to fail may have been
	// carried out, and repeating it every minute would use up the allowance.
	for _, host := range missing {
		r.uncertified[host] = certificateWait{since: now, asked: r.uncertified[host].asked + 1}
	}
	return missing, keeper.StartOver(ctx, ordered(r.routes))
}

// reloaded notes that the gateway got a configuration. It asks for what it
// lacks by itself then, so it is left alone for the length of a wait again.
func (r *Router) reloaded(now time.Time) {
	for host, wait := range r.uncertified {
		wait.since = now
		r.uncertified[host] = wait
	}
}

// certificateCheckLimit bounds asking the gateway for one certificate. It is on
// this machine.
const certificateCheckLimit = 2 * time.Second

// HasCertificate reports whether the gateway has one for every name of a route. It opens
// encrypted connections as a client would, and makes no request.
func (g *CaddyGateway) HasCertificate(ctx context.Context, route control.RouteSnapshot) (bool, error) {
	if route.Port == plainPort || g.internalCertificate(route) {
		return true, nil
	}
	for _, name := range route.Names() {
		if held, err := g.hasCertificate(ctx, name, route.Port); err != nil || !held {
			return false, err
		}
	}
	return true, nil
}

func (g *CaddyGateway) hasCertificate(ctx context.Context, name string, port int) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, certificateCheckLimit)
	defer cancel()
	dialer := &tls.Dialer{Config: &tls.Config{ServerName: probeHost(name), RootCAs: g.roots}}
	connection, err := dialer.DialContext(ctx, "tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	if err == nil {
		return true, connection.Close()
	}
	// Whether the certificate is a good one is what the route's own check says. Caddy renews
	// those it has, so one that nobody trusts is one all the same.
	var wrong *tls.CertificateVerificationError
	if errors.As(err, &wrong) {
		return true, nil
	}
	if withoutCertificate(err) {
		return false, nil
	}
	return false, err
}

// ownAuthority is who vouches for the certificates that the gateway issues by itself.
type ownAuthority struct {
	mu    sync.Mutex
	said  string
	roots *x509.CertPool
}

// authority asks the gateway who vouches for the certificates that it issues by itself, and reports whether
// that is somebody else than before. The gateway keeps one for years, so it is asked once, and again when a
// certificate does not lead there. It writes every question into its log.
func (g *CaddyGateway) authority(ctx context.Context, again bool) (*x509.CertPool, bool, error) {
	g.own.mu.Lock()
	defer g.own.mu.Unlock()
	if g.own.roots != nil && !again {
		return g.own.roots, false, nil
	}
	ctx, cancel := context.WithTimeout(ctx, g.config.Timeout)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, g.config.AdminAddress+"/pki/ca/local", nil)
	if err != nil {
		return nil, false, err
	}
	response, err := g.config.Client.Do(request)
	if err != nil {
		return nil, false, err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, false, fmt.Errorf("it answers %d", response.StatusCode)
	}
	var said struct {
		Root string `json:"root_certificate"`
	}
	if err := json.NewDecoder(io.LimitReader(response.Body, 1<<20)).Decode(&said); err != nil {
		return nil, false, fmt.Errorf("decode the answer: %w", err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM([]byte(said.Root)) {
		return nil, false, errors.New("the answer has no certificate in it")
	}
	changed := said.Root != g.own.said
	g.own.said, g.own.roots = said.Root, roots
	return roots, changed, nil
}

// StartOver loads the configuration the gateway already has. Caddy ignores one
// that did not change unless it is told not to.
func (g *CaddyGateway) StartOver(ctx context.Context, snapshots []control.RouteSnapshot) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	accounts := g.logins.open(ctx, snapshots)
	document, err := g.render(snapshots)
	if err != nil {
		return err
	}
	if _, err := g.logins.write(accounts); err != nil {
		return err
	}
	return g.push(ctx, document, true)
}

// withoutCertificate reports whether the gateway ended a connection because it
// has no certificate for the name. TLS has no word of its own for that, and
// Caddy sends "internal error".
func withoutCertificate(err error) bool {
	var operation *net.OpError
	return errors.As(err, &operation) && operation.Op == "remote error" &&
		operation.Err.Error() == "tls: internal error"
}
