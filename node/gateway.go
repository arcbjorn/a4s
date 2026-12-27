package node

import (
	"bytes"
	"cmp"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/arcbjorn/a4s/control"
	"github.com/arcbjorn/a4s/internal/fsutil"
)

// DefaultGatewayTimeout bounds a config push so an unresponsive gateway cannot
// stall the control loop.
const DefaultGatewayTimeout = 10 * time.Second

// CaddyConfig describes how the node talks to its local gateway.
type CaddyConfig struct {
	// AdminAddress is Caddy's admin API, conventionally localhost-only: a host
	// and port, or an http URL with nothing else in it.
	AdminAddress string
	// ConfigPath is where the last applied snapshot is persisted, so a gateway
	// restart can be reconciled against what was authorized.
	ConfigPath string
	// UpstreamDir is where the addresses of the copies are kept for Caddy to read,
	// which must be able to. A copy is then replaced without a new configuration.
	// Empty keeps them in the configuration.
	UpstreamDir string
	// NodeID is this node, and SocketDir is where the gateway finds copies on others.
	// See Forwarder.
	NodeID, SocketDir string
	// TrustedProxies are the addresses of a proxy in front of this gateway. What one of
	// them says in ClientHeader is taken for the address of the visitor.
	TrustedProxies []netip.Prefix
	ClientHeader   string
	// AccessLog has the gateway write a line for every request, beside what else it says.
	AccessLog bool
	// AccessLogFile is where those lines go instead, for a collector that reads files. The
	// gateway writes it and has to be allowed to.
	AccessLogFile string
	// ACMEEmail is the contact address for certificate issuance.
	ACMEEmail string
	// Secrets opens the passwords of routes with a login. Those need UpstreamDir too.
	Secrets SecretBroker
	// TLSInternal issues certificates of the gateway's own authority for public
	// routes too, for a test environment with no public DNS. Tailnet routes
	// always get those.
	TLSInternal bool
	Timeout     time.Duration
	Client      *http.Client
}

// CaddyGateway applies whole route snapshots to a local Caddy instance.
//
// The gateway is not a control plane. It receives a complete configuration and
// replaces its own with it, and reads the addresses of copies where this node keeps
// them; it never merges, never decides, and never learns
// endpoints on its own. That keeps routing exactly as authorized: a config the
// kernel did not approve cannot appear through incremental drift.
//
// Caddy is used because it obtains and renews certificates natively, which
// collapses ingress and cert-manager into one component the node already needs.
type CaddyGateway struct {
	config CaddyConfig
	// admin is where Caddy's admin API listens.
	admin string
	// roots are who may vouch for a public certificate. Nil means whoever this
	// host trusts.
	roots *x509.CertPool
	// own are who vouches for the certificates that the gateway issues by itself.
	own ownAuthority
	// issuer is added to how a public certificate is asked for. Tests name an
	// authority of their own with it.
	issuer map[string]any
	// upstreams holds the addresses outside of the configuration. Nil keeps them in.
	upstreams *upstreamFiles
	logins    logins
	mu        sync.Mutex
}

func NewCaddyGateway(config CaddyConfig) (*CaddyGateway, error) {
	if config.AdminAddress == "" {
		config.AdminAddress = "127.0.0.1:2019"
	}
	if !strings.Contains(config.AdminAddress, "://") {
		config.AdminAddress = "http://" + config.AdminAddress
	}
	admin, err := url.Parse(config.AdminAddress)
	if err != nil || admin.Scheme != "http" || admin.Port() == "" || admin.Host+admin.Path != admin.Host {
		return nil, fmt.Errorf("the gateway's admin API is given as host:port, not %q", config.AdminAddress)
	}
	for _, proxy := range config.TrustedProxies {
		if !proxy.IsValid() || proxy.Bits() == 0 {
			return nil, fmt.Errorf("the gateway's trusted proxies cannot be everybody, %s", proxy)
		}
	}
	if config.ClientHeader == "" {
		config.ClientHeader = "X-Forwarded-For"
	}
	if !headerName.MatchString(config.ClientHeader) {
		return nil, fmt.Errorf("%q is not the name of a header", config.ClientHeader)
	}
	if config.AccessLogFile != "" && !filepath.IsAbs(config.AccessLogFile) {
		return nil, fmt.Errorf("the gateway's access log file must be an absolute path")
	}
	if config.Timeout <= 0 {
		config.Timeout = DefaultGatewayTimeout
	}
	if config.Client == nil {
		config.Client = &http.Client{Timeout: config.Timeout}
	}
	if config.ConfigPath != "" {
		if !filepath.IsAbs(config.ConfigPath) {
			return nil, fmt.Errorf("gateway config path must be absolute")
		}
		if err := os.MkdirAll(filepath.Dir(config.ConfigPath), 0o750); err != nil {
			return nil, fmt.Errorf("create gateway config directory: %w", err)
		}
	}
	gateway := &CaddyGateway{
		config: config, admin: admin.Host,
		logins: logins{broker: config.Secrets, dir: config.UpstreamDir},
	}
	if config.UpstreamDir != "" {
		if gateway.upstreams, err = openUpstreamFiles(config.UpstreamDir); err != nil {
			return nil, err
		}
	}
	return gateway, nil
}

var headerName = regexp.MustCompile(`^[A-Za-z0-9-]+$`)

// Apply replaces the gateway's configuration with one built from the snapshot.
func (g *CaddyGateway) Apply(ctx context.Context, snapshots []control.RouteSnapshot) error {
	g.mu.Lock()
	defer g.mu.Unlock()

	accounts := g.logins.open(ctx, snapshots)
	document, err := g.render(snapshots)
	if err != nil {
		return err
	}
	// The addresses and the logins go first, so there is never a configuration that
	// names a file which does not exist.
	addresses, err := g.upstreams.wanted(snapshots, g.dial)
	if err != nil {
		return err
	}
	if err := g.upstreams.write(addresses); err != nil {
		return err
	}
	changed, err := g.logins.write(accounts)
	if err != nil {
		return err
	}
	// Persist before pushing. If the push fails the operator can still see what
	// was meant to be applied, and a restarted node can reconcile against it.
	if g.config.ConfigPath != "" {
		if err := writeAtomic(g.config.ConfigPath, document); err != nil {
			return err
		}
	}
	if err := g.push(ctx, document, changed); err != nil {
		return err
	}
	return errors.Join(g.upstreams.prune(addresses), g.logins.prune(accounts))
}

// tailnetSources are the addresses a tailnet route answers. The gateway listens
// on every address of the node, so the source is what tells the tailnet from
// the internet: Tailscale assigns from the first two ranges, and the last two
// are the node itself.
var tailnetSources = []string{"100.64.0.0/10", "fd7a:115c:a1e0::/48", "127.0.0.0/8", "::1/128"}

// render builds a complete Caddy configuration from the snapshot, with one
// server for each port that routes are published on.
func (g *CaddyGateway) render(snapshots []control.RouteSnapshot) ([]byte, error) {
	routes := map[int][]map[string]any{}
	var publicHosts, internalHosts []string
	// The first match serves a request, so what is further down in a host comes first.
	snapshots = slices.Clone(snapshots)
	slices.SortStableFunc(snapshots, func(a, b control.RouteSnapshot) int { return len(b.Path) - len(a.Path) })

	for _, snapshot := range snapshots {
		if snapshot.Host == "" {
			return nil, fmt.Errorf("route snapshot has no host")
		}
		dials, err := g.dialsFor(snapshot)
		if err != nil {
			return nil, err
		}
		everybody := map[string]any{"host": snapshot.Names()}
		if snapshot.Path != "" {
			everybody["path"] = []string{snapshot.Path, snapshot.Path + "/*"}
		}
		match := maps.Clone(everybody)
		if snapshot.Exposure == "tailnet" {
			match["remote_ip"] = map[string]any{"ranges": tailnetSources}
		}
		if snapshot.HSTS != nil && snapshot.HSTS.MaxAge != nil {
			// Ahead of the others and not the end of them, so it is on what they answer.
			// Deferred, because it takes the place of what the workload says.
			routes[snapshot.Port] = append(routes[snapshot.Port], map[string]any{
				"match": []map[string]any{match},
				"handle": []map[string]any{{"handler": "headers", "response": map[string]any{
					"set":      map[string]any{"Strict-Transport-Security": []string{snapshot.HSTS.Header()}},
					"deferred": true,
				}}},
			})
		}
		routes[snapshot.Port] = append(routes[snapshot.Port], blocked(match, snapshot.Block)...)
		forward := []map[string]any{g.forward(snapshot, dials)}
		if snapshot.MaxBodyKB > 0 {
			forward = append([]map[string]any{{"handler": "request_body", "max_size": snapshot.MaxBodyKB * 1024}}, forward...)
		}
		if snapshot.Login != nil {
			routes[snapshot.Port] = append(routes[snapshot.Port], g.guarded(match, snapshot, forward)...)
		} else {
			routes[snapshot.Port] = append(routes[snapshot.Port], map[string]any{
				"match":  []map[string]any{match},
				"handle": forward,
			})
		}
		if snapshot.Exposure == "tailnet" {
			// Anybody else gets no answer. Without this Caddy would send an
			// empty page, which looks like a site.
			routes[snapshot.Port] = append(routes[snapshot.Port], map[string]any{
				"match":  []map[string]any{everybody},
				"handle": []map[string]any{{"handler": "static_response", "abort": true}},
			})
		}
		if snapshot.Port == plainPort {
			continue
		}
		hosts := &publicHosts
		if g.internalCertificate(snapshot) {
			hosts = &internalHosts
		}
		for _, name := range snapshot.Names() {
			if !slices.Contains(*hosts, name) {
				*hosts = append(*hosts, name)
			}
		}
	}
	for _, snapshot := range snapshots {
		// Another goal may have the rest of one of the names and not of all.
		left := slices.DeleteFunc(snapshot.Names(), func(name string) bool {
			return slices.ContainsFunc(snapshots, func(other control.RouteSnapshot) bool {
				return slices.Contains(other.Names(), name) && other.Port == snapshot.Port && other.Path == ""
			})
		})
		if len(left) == 0 {
			continue
		}
		// Nobody has the rest of this host. Caddy would answer with an empty page.
		rest := map[string]any{"handler": "static_response", "status_code": http.StatusNotFound}
		if snapshot.Exposure == "tailnet" {
			rest = map[string]any{"handler": "static_response", "abort": true}
		}
		routes[snapshot.Port] = append(routes[snapshot.Port], map[string]any{
			"match": []map[string]any{{"host": left}}, "handle": []map[string]any{rest},
		})
	}

	servers := map[string]any{}
	for port, served := range routes {
		server := map[string]any{
			"listen": []string{fmt.Sprintf(":%d", port)},
			"routes": served,
		}
		if g.config.AccessLog {
			// It masks passwords and cookies by itself, and says who asked by client_ip.
			server["logs"] = map[string]any{}
			server["routes"] = append([]map[string]any{unlogged}, served...)
		}
		if len(g.config.TrustedProxies) > 0 {
			server["trusted_proxies"] = map[string]any{"source": "static", "ranges": g.config.TrustedProxies}
			server["client_ip_headers"] = []string{g.config.ClientHeader}
		}
		servers[fmt.Sprintf("a4s-%d", port)] = server
	}
	apps := map[string]any{"http": map[string]any{"servers": servers}}
	// Every host is named in a policy. Caddy asks a public authority for the
	// certificate of any host it was given no policy for.
	var policies []map[string]any
	if len(publicHosts) > 0 {
		issuer := map[string]any{"module": "acme"}
		if g.config.ACMEEmail != "" {
			issuer["email"] = g.config.ACMEEmail
		}
		maps.Copy(issuer, g.issuer)
		policies = append(policies, map[string]any{
			"subjects": publicHosts, "issuers": []map[string]any{issuer},
		})
	}
	if len(internalHosts) > 0 {
		policies = append(policies, map[string]any{
			"subjects": internalHosts, "issuers": []map[string]any{{"module": "internal"}},
		})
		// Left to itself, Caddy makes the whole host trust its authority, if it may: as root, or by
		// sudo. Whoever could read its key could then pose as any site towards every program here.
		apps["pki"] = map[string]any{"certificate_authorities": map[string]any{"local": map[string]any{"install_trust": false}}}
	}
	if len(policies) > 0 {
		apps["tls"] = map[string]any{"automation": map[string]any{"policies": policies}}
	}
	// The admin API is named as well, because this replaces everything Caddy
	// runs. Left out, Caddy goes back to its default address, and one that was
	// started on another could never be given a second configuration.
	document := map[string]any{"admin": map[string]any{"listen": g.admin}, "apps": apps}
	if g.config.AccessLog && g.config.AccessLogFile != "" {
		document["logging"] = map[string]any{"logs": map[string]any{
			"default": map[string]any{"exclude": []string{accessLogger}},
			"a4s-access": map[string]any{
				"include": []string{accessLogger},
				"encoder": map[string]any{"format": "json"},
				// At most 120 MB: the one that is written and five old ones.
				"writer": map[string]any{
					"output": "file", "filename": g.config.AccessLogFile,
					"roll_size_mb": 20, "roll_keep": 5, "roll_gzip": false,
				},
			},
		}}
	}
	return json.MarshalIndent(document, "", "  ")
}

// accessLogger is what Caddy calls the origin of the lines about requests.
const accessLogger = "http.log.access"

// unlogged keeps the requests out of the access log that this node makes itself, several
// times a minute for every route. Nobody else can send one like it: the address has to be
// this machine's.
var unlogged = map[string]any{
	"match": []map[string]any{{
		"remote_ip": map[string]any{"ranges": []string{"127.0.0.0/8", "::1/128"}},
		"header":    map[string]any{"User-Agent": []string{probeAgent}},
	}},
	"handle": []map[string]any{{"handler": "vars", "log_skip": true}},
}

// probeAgent is how this node introduces itself to its gateway.
const probeAgent = "a4s-route-probe"

// blocked renders what a route answers with 404, ahead of what it passes on. The matcher
// of the route is part of each, so that nobody learns of a route that is not for them.
func blocked(route map[string]any, rules []control.RouteRule) []map[string]any {
	routes := make([]map[string]any, 0, len(rules))
	for _, rule := range rules {
		match := maps.Clone(route)
		if rule.Path != "" {
			match["path"] = []string{rule.Path}
		}
		if rule.Header != "" {
			match["header"] = map[string]any{rule.Header: []string{"*"}}
		}
		if rule.Unless != "" {
			// All values of the header at once, with commas between them. Caddy's own
			// matcher for headers is content if one of several fits.
			match["not"] = []map[string]any{{"vars_regexp": map[string]any{
				"{http.request.header." + rule.Header + "}": map[string]any{"pattern": rule.Pattern()},
			}}}
		}
		routes = append(routes, map[string]any{
			"match":  []map[string]any{match},
			"handle": []map[string]any{{"handler": "static_response", "status_code": http.StatusNotFound}},
		})
	}
	return routes
}

// plainPort is the one port Caddy serves without TLS.
const plainPort = 80

// internalCertificate reports whether a route is served with a certificate of
// the gateway's own authority. A tailnet name is not in public DNS, so no
// public authority would issue one for it.
func (g *CaddyGateway) internalCertificate(snapshot control.RouteSnapshot) bool {
	return g.config.TLSInternal || snapshot.Exposure == "tailnet"
}

// dialsFor lists where a route's requests go when no canary splits them.
func (g *CaddyGateway) dialsFor(snapshot control.RouteSnapshot) ([]string, error) {
	if g.upstreams.serves(snapshot) {
		return g.upstreams.dials(snapshot)
	}
	dials := make([]string, 0, len(snapshot.Endpoints))
	for _, endpoint := range snapshot.Endpoints {
		dials = append(dials, g.dial(snapshot, endpoint))
	}
	return dials, nil
}

// dial is where the gateway connects to for a copy. The address of one on another
// node belongs to nobody here, or to somebody else.
func (g *CaddyGateway) dial(snapshot control.RouteSnapshot, endpoint control.Endpoint) string {
	if g.config.NodeID == "" || endpoint.Node == "" || endpoint.Node == g.config.NodeID {
		return endpoint.HostPort()
	}
	return "unix/" + gatewaySocket(g.config.SocketDir, snapshot, endpoint)
}

// forward renders the handler that passes a route's requests on to these addresses.
func (g *CaddyGateway) forward(snapshot control.RouteSnapshot, dials []string) map[string]any {
	// Caddy takes the weights of a canary by position. So the upstreams come
	// from the weighted list then: a weight applied to the wrong one would send
	// traffic to the version it was meant to hold back.
	weighted := weightedUpstreams(snapshot)
	upstreams := make([]map[string]any, 0, len(snapshot.Endpoints))
	weights := make([]any, 0, len(weighted))
	for _, endpoint := range weighted {
		upstreams = append(upstreams, map[string]any{"dial": g.dial(snapshot, endpoint.Endpoint)})
		weights = append(weights, endpoint.Weight)
	}
	if len(weighted) == 0 {
		for _, dial := range dials {
			upstreams = append(upstreams, map[string]any{"dial": dial})
		}
	}
	if len(upstreams) == 0 {
		// A route with no serving endpoint answers 503 rather than being
		// dropped. Dropping it would make the hostname fall through to an
		// unrelated site, which is a worse failure than an honest error.
		return map[string]any{
			"handler":     "static_response",
			"status_code": http.StatusServiceUnavailable,
			"body":        "no healthy endpoint for " + snapshot.Workload,
		}
	}

	// A copy that stopped is still in this list until the server has noticed. A
	// request that cannot connect is passed to another copy meanwhile.
	balancing := map[string]any{"try_duration": "3s"}
	if len(weights) > 0 {
		balancing["selection_policy"] = map[string]any{
			"policy": "weighted_round_robin", "weights": weights,
		}
	}
	handler := map[string]any{
		"handler":        "reverse_proxy",
		"upstreams":      upstreams,
		"load_balancing": balancing,
		"transport":      map[string]any{"protocol": "http", "dial_timeout": "2s"},
		// In place of whatever the visitor says about it.
		"headers": map[string]any{"request": map[string]any{"set": map[string]any{
			"X-Real-Ip": []string{"{http.vars.client_ip}"},
		}}},
	}
	if len(upstreams) > 1 {
		handler["health_checks"] = map[string]any{"passive": map[string]any{"fail_duration": failDuration}}
	}
	return handler
}

// InSync reports whether Caddy runs what these snapshots render to, and finds the
// addresses they name.
func (g *CaddyGateway) InSync(ctx context.Context, snapshots []control.RouteSnapshot) (bool, error) {
	g.mu.Lock()
	defer g.mu.Unlock()

	accounts := g.logins.open(ctx, snapshots)
	document, err := g.render(snapshots)
	if err != nil {
		return false, err
	}
	if !written(accounts) {
		return false, nil
	}
	addresses, err := g.upstreams.wanted(snapshots, g.dial)
	if err != nil {
		return false, err
	}
	if same, err := g.upstreams.same(addresses); !same || err != nil {
		return false, err
	}
	ctx, cancel := context.WithTimeout(ctx, g.config.Timeout)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, g.config.AdminAddress+"/config/", nil)
	if err != nil {
		return false, fmt.Errorf("build gateway request: %w", err)
	}
	response, err := g.config.Client.Do(request)
	if err != nil {
		return false, fmt.Errorf("read gateway config: %w", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return false, fmt.Errorf("read gateway config: %s", response.Status)
	}
	var running, wanted any
	if err := json.NewDecoder(response.Body).Decode(&running); err != nil {
		return false, fmt.Errorf("read gateway config: %w", err)
	}
	if err := json.Unmarshal(document, &wanted); err != nil {
		return false, err
	}
	if !reflect.DeepEqual(running, wanted) {
		return false, nil
	}
	return true, g.upstreams.prune(addresses)
}

// Check requests a route from the gateway on this node, by the name and the
// port a client uses, and verifies its certificate as one would.
//
// Every name of the route has to be answered: each has a certificate of its own, and each
// can lead somewhere else in DNS.
//
// Any answer of the workload will do, an error page included: whether the
// workload is well is what its readiness says. The three statuses with which
// the gateway reports that it got no answer will not. Neither will a gateway that lets
// somebody in without the password of the route.
//
// After that it is asked for whatever its goal expects, by its first name.
func (g *CaddyGateway) Check(ctx context.Context, route control.RouteSnapshot) string {
	var login *account
	if route.Login != nil {
		opened, err := g.logins.account(ctx, *route.Login)
		if err != nil {
			return err.Error()
		}
		login = &opened
	}
	for _, name := range route.Names() {
		if problem := g.checkName(ctx, route, name, login); problem != "" {
			if name != route.Host {
				problem = name + ": " + problem
			}
			return problem
		}
	}
	return ""
}

func (g *CaddyGateway) checkName(ctx context.Context, route control.RouteSnapshot, name string, login *account) string {
	if route.Port == plainPort || !g.internalCertificate(route) {
		problem, _ := g.ask(ctx, route, name, login, g.roots)
		return problem
	}
	roots, _, err := g.authority(ctx, false)
	if err != nil {
		return "the gateway does not say who vouches for its own certificates: " + failure(err)
	}
	problem, untrusted := g.ask(ctx, route, name, login, roots)
	if untrusted {
		// It may have lost what it had, and be somebody else since.
		if roots, changed, err := g.authority(ctx, true); err == nil && changed {
			problem, _ = g.ask(ctx, route, name, login, roots)
		}
	}
	return problem
}

// ask makes the request, and reports what is wrong and whether that is the certificate.
func (g *CaddyGateway) ask(ctx context.Context, route control.RouteSnapshot, name string, login *account, roots *x509.CertPool) (problem string, untrusted bool) {
	host := probeHost(name)
	scheme := "https"
	if route.Port == plainPort {
		scheme = "http"
	}
	client := &http.Client{
		Transport: &http.Transport{
			DisableKeepAlives: true,
			TLSClientConfig:   &tls.Config{ServerName: host, RootCAs: roots},
			DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, network, net.JoinHostPort("127.0.0.1", strconv.Itoa(route.Port)))
			},
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	// Right after a reload the certificate may not be there yet, so a request
	// that gets no answer at all is made again for a moment.
	for giveUp := time.Now().Add(routeCheckLimit / 2); ; time.Sleep(checkInterval) {
		status, err := probe(ctx, client, scheme+"://"+net.JoinHostPort(host, strconv.Itoa(route.Port))+cmp.Or(route.Path, "/"), route.Host, login)
		switch {
		case err != nil:
			var wrong *tls.CertificateVerificationError
			if untrusted := errors.As(err, &wrong); untrusted || ctx.Err() != nil || time.Now().After(giveUp) {
				return failure(err), untrusted
			}
		case status == http.StatusBadGateway || status == http.StatusServiceUnavailable ||
			status == http.StatusGatewayTimeout:
			return fmt.Sprintf("the gateway answers %d", status), false
		case name == route.Host:
			return expected(ctx, client, scheme+"://"+net.JoinHostPort(host, strconv.Itoa(route.Port)), route, login), false
		default:
			return "", false
		}
	}
}

// probeHost is the name to ask for. A request for a wildcard route has to name
// something.
func probeHost(name string) string {
	return strings.Replace(name, "*", "a4s-probe", 1)
}

// failure names what went wrong with a request without the parts that differ
// every time, such as the local port. The same fault then reads the same, and
// is recorded once.
func failure(err error) string {
	if withoutCertificate(err) {
		return "the gateway has no certificate for this name"
	}
	var operation *net.OpError
	if errors.As(err, &operation) {
		return operation.Op + ": " + operation.Err.Error()
	}
	var request *url.Error
	if errors.As(err, &request) {
		return request.Err.Error()
	}
	return err.Error()
}

// checkInterval separates the attempts of one measurement.
const checkInterval = time.Second

func head(ctx context.Context, client *http.Client, url string, login *account) (*http.Response, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodHead, url, nil)
	if err != nil {
		return nil, err
	}
	request.Header.Set("User-Agent", probeAgent)
	if login != nil {
		request.SetBasicAuth(login.user, string(login.password.Bytes()))
	}
	response, err := client.Do(request)
	if err != nil {
		return nil, err
	}
	return response, response.Body.Close()
}

// push replaces the running configuration through Caddy's admin API. Caddy
// skips one that it runs already, unless it is made to start over.
func (g *CaddyGateway) push(ctx context.Context, document []byte, startOver bool) error {
	ctx, cancel := context.WithTimeout(ctx, g.config.Timeout)
	defer cancel()

	request, err := http.NewRequestWithContext(ctx, http.MethodPost,
		g.config.AdminAddress+"/load", bytes.NewReader(document))
	if err != nil {
		return fmt.Errorf("build gateway request: %w", err)
	}
	request.Header.Set("Content-Type", "application/json")
	if startOver {
		request.Header.Set("Cache-Control", "must-revalidate")
	}

	response, err := g.config.Client.Do(request)
	if err != nil {
		return fmt.Errorf("push gateway config: %w", err)
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		body := make([]byte, 512)
		n, _ := response.Body.Read(body)
		return fmt.Errorf("gateway refused config: %s: %s", response.Status, string(body[:n]))
	}
	return nil
}

// writeAtomic replaces a file in one step, so a crash mid-write cannot leave a
// partial file behind. It syncs the file and its directory: the previous
// version renamed an unsynced temporary into place, which a power loss can
// turn into an empty file under the final name.
func writeAtomic(path string, content []byte) error {
	return fsutil.WriteFileAtomic(path, content, 0o600)
}

// weightedUpstreams reports the weights to apply, or nothing when the snapshot
// carries no canary split.
//
// A zero-weight upstream would be configured but never selected, which reads as a
// healthy endpoint receiving no traffic for no visible reason. Anything at or
// below zero is treated as no split at all rather than silently black-holed.
func weightedUpstreams(snapshot control.RouteSnapshot) []control.WeightedEndpoint {
	if len(snapshot.Weighted) < 2 {
		return nil
	}
	for _, endpoint := range snapshot.Weighted {
		if endpoint.Weight <= 0 {
			return nil
		}
	}
	return snapshot.Weighted
}
