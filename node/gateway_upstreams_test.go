package node

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/arcbjorn/a4s/control"
)

func routeTo(addresses ...string) control.RouteSnapshot {
	route := control.RouteSnapshot{Host: "app.example.com", Workload: "app", Port: 80, Exposure: "public"}
	for i, address := range addresses {
		route.Endpoints = append(route.Endpoints, control.Endpoint{
			Allocation: fmt.Sprintf("app-%d", i), Node: "base", Address: address, Port: 8080,
		})
	}
	return route
}

// fileGateway is a gateway with its addresses in files, and what they say.
func fileGateway(t *testing.T, caddy *fakeCaddy) (*CaddyGateway, func() map[string]string) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "upstreams")
	return gatewayFor(t, caddy, func(c *CaddyConfig) { c.UpstreamDir = dir }), func() map[string]string {
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		held := map[string]string{}
		for _, entry := range entries {
			raw, err := os.ReadFile(filepath.Join(dir, entry.Name()))
			if err != nil {
				t.Fatal(err)
			}
			held[entry.Name()] = string(raw)
		}
		return held
	}
}

// Replacing copies must leave the configuration as it is, to the byte: that is what
// makes Caddy skip it.
func TestReplacingACopyKeepsTheConfiguration(t *testing.T) {
	for name, steps := range map[string][][]string{
		"one copy":       {{"10.0.0.2"}, {"10.0.0.3"}, {"10.0.0.4"}},
		"one after two":  {{"10.0.0.2", "10.0.0.3"}, {"10.0.0.3"}, {"10.0.0.4", "10.0.0.3"}, {"10.0.0.4"}, {"10.0.0.4", "10.0.0.5"}},
		"three then one": {{"10.0.0.2", "10.0.0.3", "10.0.0.4"}, {"10.0.0.3"}, {"10.0.0.3", "10.0.0.6"}},
	} {
		t.Run(name, func(t *testing.T) {
			caddy := newFakeCaddy(t)
			gateway, held := fileGateway(t, caddy)
			for i, step := range steps {
				if err := gateway.Apply(context.Background(), []control.RouteSnapshot{routeTo(step...)}); err != nil {
					t.Fatal(err)
				}
				if first, now := string(caddy.payloads[0]), string(caddy.payloads[i]); first != now {
					t.Fatalf("step %d changed the configuration:\n%s\n%s", i, first, now)
				}
				var said []string
				for _, address := range held() {
					said = append(said, strings.TrimSuffix(address, ":8080"))
				}
				if len(said) != len(steps[0]) {
					t.Fatalf("step %d: %d addresses for %d positions", i, len(said), len(steps[0]))
				}
				for _, address := range step {
					if !slices.Contains(said, address) {
						t.Fatalf("step %d: nothing leads to %s: %v", i, address, said)
					}
				}
				for _, address := range said {
					if !slices.Contains(step, address) {
						t.Fatalf("step %d: requests still go to %s", i, address)
					}
				}
			}
			for _, address := range steps[0] {
				if strings.Contains(string(caddy.payloads[0]), address) {
					t.Fatalf("the configuration names %s", address)
				}
			}
		})
	}
}

func TestUpstreamFilesFollowTheRoutes(t *testing.T) {
	caddy := newFakeCaddy(t)
	gateway, held := fileGateway(t, caddy)
	now := time.Now()
	gateway.upstreams.now = func() time.Time { return now }
	apply := func(routes ...control.RouteSnapshot) {
		t.Helper()
		before := len(held())
		for _, passed := range []time.Duration{0, upstreamGrace - time.Second, time.Second} {
			now = now.Add(passed)
			if err := gateway.Apply(context.Background(), routes); err != nil {
				t.Fatal(err)
			}
			// A request that Caddy already had may still ask for the old ones.
			if got := held(); passed != time.Second && len(got) < before {
				t.Fatalf("held %v right after the change", got)
			}
		}
	}
	other := routeTo("10.0.0.9")
	other.Host = "*.other.example.com"
	apply(routeTo("10.0.0.2", "10.0.0.3"), other)
	if len(held()) != 3 {
		t.Fatalf("held %v", held())
	}
	// What an operator put there is not ours. What a crash left is.
	for _, name := range []string{"README", ".app.example.com_80.0.tmp-123"} {
		if err := os.WriteFile(filepath.Join(gateway.config.UpstreamDir, name), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// A route that is gone takes its files with it, and so does one without copies.
	apply(routeTo(), other)
	want := map[string]string{"*.other.example.com_80.0": "10.0.0.9:8080", "README": ""}
	if got := held(); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("held %v, want %v", got, want)
	}
	if !strings.Contains(string(caddy.payloads[len(caddy.payloads)-1]), "no healthy endpoint for app") {
		t.Fatal("a route without copies does not say so")
	}
	// A canary's weights go by position, so its addresses stay in the configuration.
	canary := routeTo("10.0.0.2", "10.0.0.3")
	for i, weight := range []int{9, 1} {
		canary.Weighted = append(canary.Weighted, control.WeightedEndpoint{Endpoint: canary.Endpoints[i], Weight: weight})
	}
	apply(canary)
	if config := string(caddy.payloads[len(caddy.payloads)-1]); !strings.Contains(config, "10.0.0.2:8080") || strings.Contains(config, "{file.") {
		t.Fatalf("a canary is configured as\n%s", config)
	}
	if got := held(); len(got) != 1 {
		t.Fatalf("held %v", got)
	}
	// A host that is no file name works as it did without files.
	odd := routeTo("10.0.0.2")
	odd.Host = "a}/../b"
	apply(odd)
	if got := held(); len(got) != 1 {
		t.Fatalf("held %v", got)
	}
}

func TestFilesOfARefusedConfigurationStay(t *testing.T) {
	caddy := newFakeCaddy(t)
	gateway, held := fileGateway(t, caddy)
	if err := gateway.Apply(context.Background(), []control.RouteSnapshot{routeTo("10.0.0.2")}); err != nil {
		t.Fatal(err)
	}
	caddy.server.Close()
	if err := gateway.Apply(context.Background(), nil); err == nil {
		t.Fatal("a gateway that is gone took a configuration")
	}
	// It still runs the one that names them.
	if got := held(); len(got) != 1 {
		t.Fatalf("held %v", got)
	}
}

func TestUpstreamDirectoryIsRefused(t *testing.T) {
	for _, dir := range []string{"relative", "/a/../b", "/a b", "/a}", "/a/", "/{env.HOME}"} {
		if _, err := NewCaddyGateway(CaddyConfig{UpstreamDir: dir}); err == nil {
			t.Errorf("%q was accepted", dir)
		}
	}
}

// Files that somebody changed or removed are as wrong as a changed configuration.
func TestInSyncReadsTheUpstreamFiles(t *testing.T) {
	config := make(chan []byte, 1)
	admin := http.NewServeMux()
	admin.HandleFunc("POST /load", func(_ http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		select {
		case <-config:
		default:
		}
		config <- raw
	})
	admin.HandleFunc("GET /config/", func(w http.ResponseWriter, _ *http.Request) {
		raw := <-config
		config <- raw
		_, _ = w.Write(raw)
	})
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{Handler: admin}
	go server.Serve(listener)
	defer server.Close()
	dir := filepath.Join(t.TempDir(), "upstreams")
	gateway, err := NewCaddyGateway(CaddyConfig{AdminAddress: listener.Addr().String(), UpstreamDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	routes := []control.RouteSnapshot{routeTo("10.0.0.2", "10.0.0.3")}
	repaired := func(name string, harm func(string) error) {
		t.Helper()
		if err := harm(filepath.Join(dir, "app.example.com_80.1")); err != nil {
			t.Fatal(err)
		}
		if same, err := gateway.InSync(t.Context(), routes); same || err != nil {
			t.Fatalf("%s went unnoticed: %v", name, err)
		}
		if err := gateway.Apply(t.Context(), routes); err != nil {
			t.Fatal(err)
		}
		if same, err := gateway.InSync(t.Context(), routes); !same || err != nil {
			t.Fatalf("%s was not repaired: %v", name, err)
		}
	}
	// What a route has left behind goes without another change.
	now := time.Now()
	gateway.upstreams.now = func() time.Time { return now }
	defer func() {
		left := filepath.Join(dir, "gone.example.com_80.0")
		if err := os.WriteFile(left, nil, 0o644); err != nil {
			t.Fatal(err)
		}
		for _, passed := range []time.Duration{0, upstreamGrace} {
			now = now.Add(passed)
			if same, err := gateway.InSync(t.Context(), routes); !same || err != nil {
				t.Fatalf("not in sync: %v", err)
			}
			if _, err := os.Stat(left); (err == nil) != (passed == 0) {
				t.Fatalf("after %v: %v", passed, err)
			}
		}
	}()
	repaired("the first start", func(string) error { return gateway.Apply(t.Context(), nil) })
	repaired("another address", func(path string) error { return os.WriteFile(path, []byte("10.0.0.66:1"), 0o644) })
	repaired("a missing file", os.Remove)
	repaired("a gateway that restarted", func(string) error { <-config; config <- []byte(`{}`); return nil })
}

// The reason for all of this, with the Caddy that A4S_CADDY_TEST names. Copies are
// replaced while clients open new connections all the time. It takes port 80 and half
// a minute, so run it on a machine that serves nothing.
func TestCaddyFollowsCopiesWithoutAReload(t *testing.T) {
	caddy := startCaddy(t)
	reloads := caddy.reloads
	gateway, err := NewCaddyGateway(CaddyConfig{AdminAddress: caddy.admin, UpstreamDir: filepath.Join(caddy.dir, "upstreams")})
	if err != nil {
		t.Fatal(err)
	}
	// A copy has an address of its own, as it does in a network of its own.
	copies, last := map[string]*http.Server{}, 1
	start := func() string {
		last++
		address := fmt.Sprintf("127.0.0.%d", last)
		listener, err := net.Listen("tcp", address+":8080")
		if err != nil {
			t.Fatal(err)
		}
		copies[address] = &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, address)
		})}
		go copies[address].Serve(listener)
		return address
	}
	stop := func(address string) { _ = copies[address].Close(); delete(copies, address) }
	apply := func(addresses ...string) {
		t.Helper()
		if err := gateway.Apply(t.Context(), []control.RouteSnapshot{routeTo(addresses...)}); err != nil {
			t.Fatal(err)
		}
	}

	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}, Timeout: 8 * time.Second}
	ask := func() (string, error) {
		request, err := http.NewRequest(http.MethodGet, "http://127.0.0.1/", nil)
		if err != nil {
			return "", err
		}
		request.Host = "app.example.com"
		response, err := client.Do(request)
		if err != nil {
			return "", err
		}
		defer response.Body.Close()
		body, err := io.ReadAll(response.Body)
		if err == nil && response.StatusCode != http.StatusOK {
			err = fmt.Errorf("%s", response.Status)
		}
		return string(body), err
	}
	one := start()
	for end := time.Now().Add(30 * time.Second); ; time.Sleep(100 * time.Millisecond) {
		if gateway.Apply(t.Context(), []control.RouteSnapshot{routeTo(one)}) == nil {
			if _, err := ask(); err == nil {
				break
			}
		}
		if time.Now().After(end) {
			t.Fatalf("Caddy does not serve the route:\n%s", caddy.said())
		}
	}

	var answered atomic.Int64
	var failures sync.Map
	visit := func(during func()) {
		t.Helper()
		done, visitors := make(chan struct{}), sync.WaitGroup{}
		for range 4 {
			visitors.Go(func() {
				for {
					select {
					case <-done:
						return
					case <-time.After(3 * time.Millisecond):
					}
					if _, err := ask(); err != nil {
						failures.Store(err.Error(), true)
					} else {
						answered.Add(1)
					}
				}
			})
		}
		during()
		close(done)
		visitors.Wait()
		failures.Range(func(err, _ any) bool { t.Errorf("a request failed: %v", err); return true })
	}

	before := reloads()
	visit(func() {
		for range 40 {
			two := start()
			apply(two)
			// The gateway is told first, and only then the old copy is stopped.
			time.Sleep(50 * time.Millisecond)
			stop(one)
			time.Sleep(50 * time.Millisecond)
			one = two
		}
	})
	if got := reloads(); got != before {
		t.Errorf("Caddy was reloaded %d times for one copy", got-before)
	}

	two := start()
	apply(one, two)
	before = reloads()
	visit(func() {
		for range 20 {
			// Several copies are replaced one at a time, and the server learns that
			// one has stopped only afterwards.
			stop(one)
			time.Sleep(100 * time.Millisecond)
			apply(two)
			time.Sleep(50 * time.Millisecond)
			next := start()
			apply(two, next)
			time.Sleep(50 * time.Millisecond)
			one, two = two, next
		}
	})
	if got := reloads(); got != before {
		t.Errorf("Caddy was reloaded %d times for two copies", got-before)
	}
	t.Logf("%d requests answered", answered.Load())

	// A canary has its addresses in the configuration, so going back and forth between
	// the two reloads Caddy. That can close a connection, but a request Caddy has taken
	// must still find its address.
	canary := routeTo(one, two)
	for i, weight := range []int{9, 1} {
		canary.Weighted = append(canary.Weighted, control.WeightedEndpoint{Endpoint: canary.Endpoints[i], Weight: weight})
	}
	var refused atomic.Int64
	done, visitors := make(chan struct{}), sync.WaitGroup{}
	for range 8 {
		visitors.Go(func() {
			for {
				select {
				case <-done:
					return
				default:
				}
				if _, err := ask(); err != nil && strings.HasPrefix(err.Error(), "50") {
					refused.Add(1)
				}
			}
		})
	}
	for range 100 {
		if err := gateway.Apply(t.Context(), []control.RouteSnapshot{canary}); err != nil {
			t.Fatal(err)
		}
		time.Sleep(20 * time.Millisecond)
		apply(one, two)
		time.Sleep(20 * time.Millisecond)
	}
	close(done)
	visitors.Wait()
	if n := refused.Load(); n > 0 {
		t.Errorf("Caddy found no copy for %d requests while a canary began", n)
	}

	// All of a sudden the last copy is another one: both positions were found dead.
	stop(one)
	stop(two)
	if _, err := ask(); err == nil {
		t.Fatal("somebody answers for copies that are gone")
	}
	one = start()
	apply(one)
	if body, err := ask(); err != nil || body != one {
		t.Fatalf("the new copy was not asked: %q, %v", body, err)
	}
	if reloads() == 0 {
		t.Fatal("reloads are not seen in the log, so nothing was measured")
	}
}

// realCaddy is the one that A4S_CADDY_TEST names, with nothing configured but where it
// is told what to do.
type realCaddy struct{ dir, admin, log string }

func (c *realCaddy) said() string { raw, _ := os.ReadFile(c.log); return string(raw) }

// reloads counts them. It says "load complete" about a configuration that it skipped
// as well.
func (c *realCaddy) reloads() int { return strings.Count(c.said(), `"server running"`) }

func startCaddy(t *testing.T) *realCaddy {
	t.Helper()
	binary := os.Getenv("A4S_CADDY_TEST")
	if binary == "" {
		t.Skip("set A4S_CADDY_TEST to a Caddy binary, on a machine that serves nothing")
	}
	dir := t.TempDir()
	c := &realCaddy{dir: dir, admin: fmt.Sprintf("127.0.0.1:%d", freePort(t)), log: filepath.Join(dir, "caddy.log")}
	first := filepath.Join(dir, "caddy.json")
	if err := os.WriteFile(first, fmt.Appendf(nil, `{"admin":{"listen":%q}}`, c.admin), 0o600); err != nil {
		t.Fatal(err)
	}
	output, err := os.Create(c.log)
	if err != nil {
		t.Fatal(err)
	}
	caddy := exec.Command(binary, "run", "--config", first)
	caddy.Env = append(os.Environ(), "XDG_DATA_HOME="+dir, "XDG_CONFIG_HOME="+dir, "HOME="+dir)
	caddy.Stdout, caddy.Stderr = output, output
	if err := caddy.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = caddy.Process.Kill(); _ = caddy.Wait(); _ = output.Close() })
	return c
}
