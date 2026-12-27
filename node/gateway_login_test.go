package node

import (
	"bufio"
	"context"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"

	"github.com/arcbjorn/a4s/control"
	"github.com/arcbjorn/a4s/internal/secretfile"
)

const loginPassword = "correct horse: battery"

func adminLogin() *control.RouteLogin {
	return &control.RouteLogin{User: "admin", Secret: "site", Version: "v1"}
}

// passwords is a node's secrets. It counts how often it is asked.
type passwords struct {
	values map[string]string
	err    error
	asked  int
}

func (p *passwords) Fetch(_ context.Context, ref control.SecretRef) (SecretMaterial, error) {
	p.asked++
	if p.err != nil {
		return SecretMaterial{}, p.err
	}
	return SecretMaterial{value: []byte(p.values[ref.Version])}, nil
}

func (*passwords) Close() error { return nil }

func guardedGateway(t *testing.T, caddy *fakeCaddy, dir string, secrets SecretBroker) *CaddyGateway {
	t.Helper()
	return gatewayFor(t, caddy, func(c *CaddyConfig) { c.UpstreamDir, c.Secrets = dir, secrets })
}

func guardedRoute() control.RouteSnapshot {
	route := servingSnapshot()[0]
	route.Login = adminLogin()
	return route
}

func hashesIn(t *testing.T, dir string) map[string]string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	found := map[string]string{}
	for _, entry := range entries {
		if strings.Contains(entry.Name(), "login") {
			raw, _ := os.ReadFile(filepath.Join(dir, entry.Name()))
			found[entry.Name()] = string(raw)
		}
	}
	return found
}

// Exactly the headers that begin with the name are let through to the password, whatever
// the length of either.
func TestOnlyTheNamedUserIsAsked(t *testing.T) {
	header := func(credentials string) string {
		return "Basic " + base64.StdEncoding.EncodeToString([]byte(credentials))
	}
	for _, user := range []string{"a", "ab", "abc", "abcd", "admin", "ops@example.com"} {
		pattern := regexp.MustCompile(credentialsOf(user))
		for first := range 256 {
			for _, password := range []string{"", string([]byte{byte(first)}), string([]byte{byte(first), byte(first)}), string([]byte{byte(first)}) + loginPassword} {
				if !pattern.MatchString(header(user + ":" + password)) {
					t.Fatalf("%s with %q is turned away", user, password)
				}
			}
			if first != ':' {
				for _, other := range []string{user + string([]byte{byte(first)}) + ":x", user[:len(user)-1] + string([]byte{byte(first)}) + "x:x"} {
					if pattern.MatchString(header(other)) {
						t.Fatalf("%q passes for %s", other, user)
					}
				}
			}
		}
		right := header(user + ":x")
		for _, wrong := range []string{"", "Basic", "Basic ", "Bearer" + right[5:], right + "," + right, header("x:x") + "," + right,
			right + " ", " " + right, "Basic  " + right[6:], header(""), header(":" + user), header(strings.ToUpper(user) + ":x")} {
			if pattern.MatchString(wrong) {
				t.Errorf("%q passes for %s", wrong, user)
			}
		}
		if !pattern.MatchString("bAsIc" + right[5:]) {
			t.Error("the scheme can be written in any way")
		}
	}
}

func TestPasswordsThatAreRefused(t *testing.T) {
	for password, want := range map[string]string{
		loginPassword: "", strings.Repeat("a", 12): "", strings.Repeat("~", 72): "", "$2 is not enough": "",
		"": "12 to 72", "short": "12 to 72", strings.Repeat("a", 73): "12 to 72",
		loginPassword + "\n": "line break", "pässword-pässword": "plain letters", loginPassword + "\x7f": "plain letters",
		"$2a$14$X3ulqf/iGxnf1k6oMZ.RZeJUoqI9PX2PM4rS5lkIKJXduLGXGPrt6": "is a hash",
		"$argon2id$v=19$m=47104,t=1,p=1$c29tZXNhbHQ$abcdef":            "is a hash",
		"$apr1$abcdefgh$abcdefghijklmnopqrstuv":                        "is a hash",
	} {
		err := checkPassword([]byte(password))
		if (err == nil) != (want == "") || err != nil && !strings.Contains(err.Error(), want) {
			t.Errorf("%q: got %v, want %q", password, err, want)
		}
		if err != nil && len(password) > 0 && strings.Contains(err.Error(), password) {
			t.Errorf("%v repeats it", err)
		}
	}
}

// Everything that passes a request on asks before, and nobody learns of a tailnet route
// that is not for them. What is given to Caddy says nothing about the password.
func TestLoginComesBeforeForwarding(t *testing.T) {
	for _, exposure := range []string{"public", "tailnet"} {
		caddy, dir := newFakeCaddy(t), t.TempDir()
		gateway := guardedGateway(t, caddy, dir, &passwords{values: map[string]string{"v1": loginPassword}})
		route := guardedRoute()
		route.Exposure, route.Block, route.HSTS = exposure, testRules, aYear()
		if err := gateway.Apply(t.Context(), []control.RouteSnapshot{route}); err != nil {
			t.Fatal(err)
		}
		servers := caddy.last(t)["apps"].(map[string]any)["http"].(map[string]any)["servers"].(map[string]any)
		var kinds []string
		for _, entry := range servers["a4s-443"].(map[string]any)["routes"].([]any) {
			raw, _ := json.Marshal(entry)
			text := string(raw)
			for _, kind := range []string{"Strict-Transport-Security", `"status_code":404`, `"status_code":401`, "http_basic", `"abort":true`} {
				if strings.Contains(text, kind) {
					kinds = append(kinds, kind)
				}
			}
			if abort := strings.Contains(text, "abort"); strings.Contains(text, "remote_ip") != (exposure == "tailnet" && !abort) {
				t.Errorf("%s: %s", exposure, text)
			}
			if strings.Contains(text, "reverse_proxy") {
				asks, strips, passes := strings.Index(text, `"handler":"authentication"`), strings.Index(text, `"delete":["Authorization"]`), strings.Index(text, `"handler":"reverse_proxy"`)
				if asks < 0 || strips < asks || passes < strips {
					t.Errorf("%s: passed on without asking: %s", exposure, text)
				}
			}
		}
		want := append([]string{"Strict-Transport-Security"}, slices.Repeat([]string{`"status_code":404`}, len(testRules))...)
		want = append(want, `"status_code":401`, "http_basic")
		if exposure == "tailnet" {
			want = append(want, `"abort":true`)
		}
		if !slices.Equal(kinds, want) {
			t.Errorf("%s: got %q, want %q", exposure, kinds, want)
		}
		kept, err := os.ReadFile(gateway.config.ConfigPath)
		if err != nil {
			t.Fatal(err)
		}
		hashes := hashesIn(t, dir)
		if len(hashes) != 1 {
			t.Fatalf("the directory has %v", hashes)
		}
		for name, hash := range hashes {
			if bcrypt.CompareHashAndPassword([]byte(hash), []byte(loginPassword)) != nil {
				t.Errorf("%s holds no hash of the password", name)
			}
			if !strings.Contains(string(kept), `"{file.`+dir+"/"+name+`}"`) {
				t.Errorf("Caddy is not told to read %s", name)
			}
			for _, secret := range []string{hash, loginPassword, base64.StdEncoding.EncodeToString([]byte("admin:" + loginPassword))} {
				if strings.Contains(string(kept), secret) {
					t.Errorf("the configuration says %q", secret)
				}
			}
			if info, err := os.Stat(filepath.Join(dir, name)); err != nil || info.Mode().Perm() != 0o644 {
				t.Errorf("Caddy cannot read it: %v, %v", info.Mode(), err)
			}
		}
	}
}

func TestRouteWithoutLoginIsRenderedAsBefore(t *testing.T) {
	raw, _ := json.Marshal(rendered(t, servingSnapshot()[0]))
	for _, word := range []string{"authentication", "Authorization", "401"} {
		if strings.Contains(string(raw), word) {
			t.Errorf("it has %q: %s", word, raw)
		}
	}
}

// A route whose password cannot be opened is closed, and no other one is.
func TestPasswordThatCannotBeOpened(t *testing.T) {
	closed := func(t *testing.T, caddy *fakeCaddy) string {
		t.Helper()
		raw, _ := json.Marshal(caddy.last(t))
		if count := strings.Count(string(raw), `"handler":"reverse_proxy"`); count != 1 {
			t.Errorf("%d routes are passed on", count)
		}
		return string(raw)
	}
	free := servingSnapshot()[0]
	free.Host = "free.example.com"
	routes := []control.RouteSnapshot{guardedRoute(), free}
	for name, test := range map[string]struct {
		secrets SecretBroker
		change  func(*CaddyConfig)
		want    string
	}{
		"not for this node":    {secrets: &passwords{err: errors.New("not encrypted for this node")}, want: `password "site" version "v1": not encrypted for this node`},
		"too short":            {secrets: &passwords{values: map[string]string{"v1": "short"}}, want: "12 to 72"},
		"no secrets at all":    {want: "opens no secrets"},
		"nowhere for the hash": {secrets: &passwords{values: map[string]string{"v1": loginPassword}}, change: func(c *CaddyConfig) { c.UpstreamDir = "" }, want: "--gateway-upstreams"},
	} {
		t.Run(name, func(t *testing.T) {
			caddy := newFakeCaddy(t)
			gateway := gatewayFor(t, caddy, func(c *CaddyConfig) {
				c.UpstreamDir, c.Secrets = t.TempDir(), test.secrets
				if test.change != nil {
					test.change(c)
				}
			})
			if err := gateway.Apply(t.Context(), routes); err != nil {
				t.Fatal(err)
			}
			if raw := closed(t, caddy); !strings.Contains(raw, `"status_code":503`) || strings.Contains(raw, "http_basic") {
				t.Errorf("Caddy got %s", raw)
			}
			if same, err := gateway.InSync(t.Context(), routes); err != nil || !same {
				t.Errorf("it is given the same again and again: %t, %v", same, err)
			}
			if got := gateway.Check(t.Context(), routes[0]); !strings.Contains(got, test.want) {
				t.Errorf("the check finds %q", got)
			}
			// Asked for by the server, it is refused with the reason.
			action := publication("app.example.com")
			action.Route.Login = adminLogin()
			before := len(caddy.payloads)
			router := NewRouter(gateway)
			if _, err := router.Execute(t.Context(), action); err == nil || !strings.Contains(err.Error(), test.want) || !strings.Contains(err.Error(), "app.example.com") {
				t.Errorf("got %v, want %q", err, test.want)
			}
			if len(router.routes) != 0 || len(caddy.payloads) != before {
				t.Error("the gateway was given it all the same")
			}
		})
	}
	action := publication("app.example.com")
	action.Route.Login = adminLogin()
	if _, err := NewRouter(&recordingGateway{}).Execute(t.Context(), action); err == nil || !strings.Contains(err.Error(), "cannot ask for a password") {
		t.Errorf("a gateway without logins: %v", err)
	}
}

// The password is opened once and the hash made once, a changed one is taken over, and
// nothing stays of one that is not used.
func TestLoginFilesFollowTheRoutes(t *testing.T) {
	caddy, dir := newFakeCaddy(t), t.TempDir()
	secrets := &passwords{values: map[string]string{"v1": loginPassword, "v2": "another password"}}
	gateway := guardedGateway(t, caddy, dir, secrets)
	first, second := guardedRoute(), guardedRoute()
	second.Host = "second.example.com"
	routes := []control.RouteSnapshot{first, second}
	same := func(step string, want bool) {
		t.Helper()
		if got, err := gateway.InSync(t.Context(), routes); err != nil || got != want {
			t.Errorf("%s: in sync %t, %v", step, got, err)
		}
	}
	apply := func() {
		t.Helper()
		if err := gateway.Apply(t.Context(), routes); err != nil {
			t.Fatal(err)
		}
	}
	apply()
	before := hashesIn(t, dir)
	same("at first", true)
	apply()
	if after := hashesIn(t, dir); len(after) != 1 || secrets.asked != 1 || fmt.Sprint(after) != fmt.Sprint(before) {
		t.Errorf("asked %d times, hashes %v and %v", secrets.asked, before, after)
	}

	// Another program's file and an unfinished one of this.
	stranger, unfinished := filepath.Join(dir, "login-notes"), filepath.Join(dir, ".login-"+strings.Repeat("0a", 16)+".tmp-12")
	for _, path := range []string{stranger, unfinished} {
		if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	routes[0].Login = &control.RouteLogin{User: "admin", Secret: "site", Version: "v2"}
	same("with another password", false)
	apply()
	same("once it has it", true)
	if after := hashesIn(t, dir); len(after) != 3 || after["login-notes"] == "" {
		t.Errorf("with two passwords: %v", after)
	}
	// Caddy refuses this configuration, and goes on with the hashes it has.
	routes = []control.RouteSnapshot{servingSnapshot()[0]}
	caddy.status = http.StatusBadRequest
	if err := gateway.Apply(t.Context(), routes); err == nil || len(hashesIn(t, dir)) != 3 {
		t.Errorf("%v, hashes %v", err, hashesIn(t, dir))
	}
	caddy.status = http.StatusOK
	apply()
	if after := hashesIn(t, dir); len(after) != 1 || len(gateway.logins.held) != 0 {
		t.Errorf("left behind: %v, and %d passwords in memory", after, len(gateway.logins.held))
	}
}

// Caddy reads a hash with its configuration and skips a configuration that it has. So a
// secret that was sealed again under the same version needs more than that.
func TestCaddyIsMadeToReadANewHash(t *testing.T) {
	var forced []bool
	caddy, dir := newFakeCaddy(t), t.TempDir()
	open := func(password string) *CaddyGateway {
		gateway := guardedGateway(t, caddy, dir, &passwords{values: map[string]string{"v1": password}})
		gateway.config.Client = &http.Client{Transport: noting(func(r *http.Request) {
			if r.Method == http.MethodPost {
				forced = append(forced, r.Header.Get("Cache-Control") == "must-revalidate")
			}
		})}
		return gateway
	}
	routes := []control.RouteSnapshot{guardedRoute()}
	if err := open(loginPassword).Apply(t.Context(), routes); err != nil {
		t.Fatal(err)
	}
	gateway := open(loginPassword)
	if same, err := gateway.InSync(t.Context(), routes); err != nil || !same {
		t.Fatalf("after a restart: %t, %v", same, err)
	}
	if err := gateway.Apply(t.Context(), routes); err != nil {
		t.Fatal(err)
	}
	gateway = open("sealed once more")
	if same, err := gateway.InSync(t.Context(), routes); err != nil || same {
		t.Fatalf("with another password behind the same version: %t, %v", same, err)
	}
	if err := gateway.StartOver(t.Context(), routes); err != nil {
		t.Fatal(err)
	}
	if same, err := gateway.InSync(t.Context(), routes); err != nil || !same {
		t.Fatalf("once it was given: %t, %v", same, err)
	}
	if err := open(loginPassword).Apply(t.Context(), routes); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(forced, []bool{true, false, true, true}) {
		t.Errorf("made to read again: %v", forced)
	}
}

type noting func(*http.Request)

func (n noting) RoundTrip(r *http.Request) (*http.Response, error) {
	n(r)
	return http.DefaultTransport.RoundTrip(r)
}

// A node that was restarted and cannot open the password any more leaves a site that works
// as it is, with its login.
func TestLoginOutlivesANodeThatCannotOpenIt(t *testing.T) {
	caddy, dir := newFakeCaddy(t), t.TempDir()
	routes := []control.RouteSnapshot{guardedRoute()}
	if err := guardedGateway(t, caddy, dir, &passwords{values: map[string]string{"v1": loginPassword}}).Apply(t.Context(), routes); err != nil {
		t.Fatal(err)
	}
	before := hashesIn(t, dir)
	broken := guardedGateway(t, caddy, dir, &passwords{err: errors.New("no key")})
	if same, err := broken.InSync(t.Context(), routes); err != nil || !same {
		t.Errorf("it is taken away: %t, %v", same, err)
	}
	if err := broken.Apply(t.Context(), routes); err != nil || fmt.Sprint(hashesIn(t, dir)) != fmt.Sprint(before) {
		t.Errorf("%v, %v", err, hashesIn(t, dir))
	}
	if raw, _ := json.Marshal(caddy.last(t)); !strings.Contains(string(raw), "http_basic") {
		t.Errorf("it is open: %s", raw)
	}
	if got := broken.Check(t.Context(), routes[0]); !strings.Contains(got, "no key") {
		t.Errorf("nobody hears of it: %q", got)
	}
}

// A build from before logins would leave the login out of what it reads and serve the site
// to everybody. It must not be able to read the file.
func TestOlderNodeCannotReadARouteWithALogin(t *testing.T) {
	path := filepath.Join(t.TempDir(), "routes.json")
	gateway := guardedGateway(t, newFakeCaddy(t), t.TempDir(), &passwords{values: map[string]string{"v1": loginPassword}})
	router := NewRouter(gateway)
	router.StatePath = path
	older := func() ([]map[string]any, error) {
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var routes []map[string]any
		return routes, json.Unmarshal(raw, &routes)
	}
	restored := func() map[string]control.RouteSnapshot {
		again := NewRouter(gateway)
		again.StatePath = path
		if err := again.Restore(); err != nil {
			t.Fatal(err)
		}
		return again.routes
	}
	if _, err := router.Execute(t.Context(), publication("free.example.com")); err != nil {
		t.Fatal(err)
	}
	if routes, err := older(); err != nil || len(routes) != 1 || len(restored()) != 1 {
		t.Fatalf("without a login it stays as it was: %v, %v", routes, err)
	}
	action := publication("app.example.com")
	action.Route.Login = adminLogin()
	if _, err := router.Execute(t.Context(), action); err != nil {
		t.Fatal(err)
	}
	if routes, err := older(); err == nil {
		t.Errorf("an older node reads %v", routes)
	}
	if routes := restored(); len(routes) != 2 || routes["app.example.com"].Login == nil {
		t.Errorf("this one reads %+v", routes)
	}
	// Neither does this build guess what a later one means.
	for _, later := range []string{`[{"host":"a","login2":{}}]`, `{"routes":[{"host":"a","login2":{}}]}`, `{"routes":[],"more":1}`} {
		if err := os.WriteFile(path, []byte(later), 0o600); err != nil {
			t.Fatal(err)
		}
		again := NewRouter(gateway)
		again.StatePath = path
		if err := again.Restore(); err == nil || len(again.routes) != 0 {
			t.Errorf("%s: %v, %+v", later, err, again.routes)
		}
	}
}

// A route with a login answers only if it asks, and lets the right one through to a
// workload that is there.
func TestCheckOfALogin(t *testing.T) {
	asks := func(w http.ResponseWriter) {
		w.Header().Set("Www-Authenticate", challenge("www.example.com"))
		w.WriteHeader(http.StatusUnauthorized)
	}
	for name, test := range map[string]struct {
		answer func(w http.ResponseWriter, allowed bool)
		want   string
	}{
		"as it should be": {answer: func(w http.ResponseWriter, allowed bool) {
			if !allowed {
				asks(w)
			}
		}},
		"the workload asks as well": {answer: func(w http.ResponseWriter, allowed bool) {
			if allowed {
				w.Header().Set("Www-Authenticate", `Basic realm="app"`)
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			asks(w)
		}},
		"open to everybody":          {answer: func(http.ResponseWriter, bool) {}, want: "lets everybody in without a login, it answers 200"},
		"only the workload asks":     {answer: func(w http.ResponseWriter, _ bool) { w.WriteHeader(http.StatusUnauthorized) }, want: "lets everybody in"},
		"the password does not work": {answer: func(w http.ResponseWriter, _ bool) { asks(w) }, want: "refuses the login"},
		"nothing behind the password": {want: "answers 502", answer: func(w http.ResponseWriter, allowed bool) {
			if allowed {
				w.WriteHeader(http.StatusBadGateway)
				return
			}
			asks(w)
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				user, password, _ := r.BasicAuth()
				test.answer(w, user == "admin" && password == loginPassword)
			}))
			defer server.Close()
			address, _ := url.Parse(server.URL)
			port, _ := strconv.Atoi(address.Port())
			gateway, err := NewCaddyGateway(CaddyConfig{UpstreamDir: t.TempDir(), TLSInternal: true,
				Secrets: &passwords{values: map[string]string{"v1": loginPassword}}})
			if err != nil {
				t.Fatal(err)
			}
			gateway.own.roots = x509.NewCertPool()
			gateway.own.roots.AddCert(server.Certificate())
			route := control.RouteSnapshot{Host: "www.example.com", Workload: "web", Port: port, Exposure: "public", Login: adminLogin()}
			problem := gateway.Check(t.Context(), route)
			if (problem == "") != (test.want == "") || !strings.Contains(problem, test.want) {
				t.Errorf("found %q, want %q", problem, test.want)
			}
			if strings.Contains(problem, loginPassword) {
				t.Errorf("%q says the password", problem)
			}
		})
	}
}

// The encrypted file with the password comes with the route.
func TestLoginFileComesWithTheRoute(t *testing.T) {
	trip := newRoundTrip(t)
	defer trip.stop()
	trip.executor.Files = &secretfile.Store{Dir: filepath.Join(t.TempDir(), "server")}
	version, err := trip.executor.Files.Put([]byte(encrypted))
	if err != nil {
		t.Fatal(err)
	}
	files, _, _ := fakeSops(t, `{"password":"`+loginPassword+`"}`, 0)
	files.Files.Dir = filepath.Join(t.TempDir(), "node")
	trip.dispatcher.Files = &files.Files
	caddy := newFakeCaddy(t)
	trip.dispatcher.Runtime = &CompositeRuntime{Routes: NewRouter(guardedGateway(t, caddy, t.TempDir(), &FileBroker{Sops: files}))}
	action := publication("app.example.com")
	action.ID, action.Node = "publish", "base"
	action.Route.Login = &control.RouteLogin{User: "admin", Secret: "site", Version: version, Key: "password"}
	evidence, err := trip.executor.Execute(action)
	if err != nil {
		t.Fatal(err)
	}
	if evidence.Observed["login"] != control.LoginFingerprint(action.Route.Login) {
		t.Errorf("%+v", evidence)
	}
	if _, err := files.Files.Get(version); err != nil {
		t.Errorf("the node does not keep it: %v", err)
	}
	if raw, _ := json.Marshal(caddy.last(t)); !strings.Contains(string(raw), "http_basic") {
		t.Errorf("Caddy got %s", raw)
	}
}

// Requests as a browser and as an attacker write them, by hand, to the Caddy that
// A4S_CADDY_TEST names.
func TestCaddyAsksForThePassword(t *testing.T) {
	caddy := startCaddy(t)
	var got []http.Header
	workload := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = append(got, r.Header)
		fmt.Fprint(w, "workload")
	}))
	defer workload.Close()
	address, _ := url.Parse(workload.URL)
	port, _ := strconv.Atoi(address.Port())
	secrets := &passwords{values: map[string]string{"v1": loginPassword, "v2": "another password"}}
	gateway, err := NewCaddyGateway(CaddyConfig{AdminAddress: caddy.admin, TLSInternal: true, UpstreamDir: t.TempDir(), Secrets: secrets})
	if err != nil {
		t.Fatal(err)
	}
	// Port 80 has no login in a goal. Here it spares the test the encryption.
	route := control.RouteSnapshot{Host: "app.example.com", Workload: "app", Port: 80, Exposure: "public", Login: adminLogin(),
		Endpoints: []control.Endpoint{{Allocation: "app-0", Address: "127.0.0.1", Port: port}}}
	secure, free := route, route
	secure.Host, secure.Port = "secure.example.com", 443
	free.Host, free.Login = "free.example.com", nil
	routes := []control.RouteSnapshot{route, free, secure}
	for start := time.Now(); ; time.Sleep(200 * time.Millisecond) {
		if err = gateway.Apply(t.Context(), routes); err == nil {
			break
		}
		if time.Since(start) > 30*time.Second {
			t.Fatalf("%v; Caddy said:\n%s", err, caddy.said())
		}
	}
	basic := func(user, password string) string {
		return "Authorization: Basic " + base64.StdEncoding.EncodeToString([]byte(user+":"+password))
	}
	ask := func(host string, headers ...string) (int, string, string) {
		t.Helper()
		connection, err := net.Dial("tcp", "127.0.0.1:80")
		if err != nil {
			t.Fatal(err)
		}
		defer connection.Close()
		fmt.Fprintf(connection, "GET /any HTTP/1.1\r\nHost: %s\r\nConnection: close\r\n", host)
		for _, header := range headers {
			fmt.Fprintf(connection, "%s\r\n", header)
		}
		fmt.Fprint(connection, "\r\n")
		response, err := http.ReadResponse(bufio.NewReader(connection), nil)
		if err != nil {
			t.Fatalf("%v: %v", headers, err)
		}
		defer response.Body.Close()
		body, _ := io.ReadAll(response.Body)
		return response.StatusCode, response.Header.Get("Www-Authenticate"), string(body)
	}
	right := basic("admin", loginPassword)
	for name, test := range map[string]struct {
		headers []string
		allowed bool
	}{
		"the right one":       {[]string{right}, true},
		"in small letters":    {[]string{strings.ToLower(right[:21]) + right[21:]}, true},
		"nothing":             {nil, false},
		"a wrong password":    {[]string{basic("admin", "correct horse: batterx")}, false},
		"no password":         {[]string{basic("admin", "")}, false},
		"the hash":            {[]string{basic("admin", "$2a$04$")}, false},
		"another user":        {[]string{basic("root", loginPassword)}, false},
		"almost the user":     {[]string{basic("admin2", loginPassword)}, false},
		"capitals":            {[]string{basic("Admin", loginPassword)}, false},
		"a bearer":            {[]string{"Authorization: Bearer abc"}, false},
		"not a header":        {[]string{"Authorization: Basic ???"}, false},
		"empty":               {[]string{"Authorization:"}, false},
		"after another":       {[]string{basic("root", "x"), right}, false},
		"before another":      {[]string{right, basic("root", "x")}, false},
		"in a header of ours": {[]string{"X-Authorization: " + right[15:]}, false},
	} {
		before, begun := len(got), time.Now()
		status, challenged, body := ask(route.Host, test.headers...)
		took := time.Since(begun)
		if test.allowed {
			if status != http.StatusOK || body != "workload" || len(got) != before+1 {
				t.Errorf("%s: %d, %q", name, status, body)
			} else if _, passed := got[before]["Authorization"]; passed {
				t.Errorf("%s: the workload is told the password", name)
			}
			continue
		}
		if status != http.StatusUnauthorized || challenged != challenge(route.Host) || len(got) != before || body != "" {
			t.Errorf("%s: %d, %q, %q", name, status, challenged, body)
		}
		// Caddy by itself takes about a second for a user it does not know.
		if took > 300*time.Millisecond {
			t.Errorf("%s: it took %s of a processor", name, took)
		}
	}
	if status, _, body := ask(free.Host, "Authorization: Bearer for the workload"); status != http.StatusOK || body != "workload" || got[len(got)-1].Get("Authorization") == "" {
		t.Errorf("the site without a login: %d, %q", status, body)
	}
	for _, served := range routes {
		if problem := gateway.Check(t.Context(), served); problem != "" {
			t.Errorf("the check of %s finds %q", served.Host, problem)
		}
	}
	if same, err := gateway.InSync(t.Context(), routes); err != nil || !same {
		t.Errorf("Caddy runs something else than it was given: %t, %v", same, err)
	}

	// Another password behind another version, and then behind the same one.
	routes[0].Login = &control.RouteLogin{User: "admin", Secret: "site", Version: "v2"}
	for step, password := range []string{"another password", "sealed once more"} {
		if step == 1 {
			secrets.values["v2"] = password
			gateway.logins.held = nil
		}
		if err := gateway.Apply(t.Context(), routes); err != nil {
			t.Fatal(err)
		}
		if status, _, _ := ask(route.Host, basic("admin", password)); status != http.StatusOK {
			t.Errorf("%q: %d", password, status)
		}
		if status, _, _ := ask(route.Host, right); status != http.StatusUnauthorized {
			t.Errorf("the old one after %q: %d", password, status)
		}
	}
	response, err := http.Get("http://" + caddy.admin + "/config/")
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if raw, _ := io.ReadAll(response.Body); strings.Contains(string(raw), "$2") || strings.Contains(string(raw), "password\":\"s") {
		t.Errorf("Caddy tells: %s", raw)
	}
}
