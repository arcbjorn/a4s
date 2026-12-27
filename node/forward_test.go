package node

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"time"

	"github.com/arcbjorn/a4s/control"
)

// forwardPair is a gateway on alpha with copies of api on beta, and maybe on alpha.
type forwardPair struct {
	*servicePair
	forwarder *Forwarder
	route     control.RouteSnapshot
	served    []string
}

const apiHost = "api.example.com"

func newForwardPair(t *testing.T, serve func(*net.TCPConn)) *forwardPair {
	t.Helper()
	p := &forwardPair{servicePair: newServicePair(t, serve), served: []string{"alpha"}}
	p.beta.runs(FilteredAllocation{ID: "api-0", Workload: "api", Address: "127.0.0.50", Port: p.port})
	// The directory of a test has a name too long for a socket.
	dir, err := os.MkdirTemp("", "s")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	forwarder, err := NewForwarder(p.alpha.Services, dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = forwarder.Close() })
	p.forwarder = forwarder
	p.route = control.RouteSnapshot{Host: apiHost, Port: 443, Workload: "api", Exposure: "public",
		Endpoints: []control.Endpoint{{Allocation: "api-0", Node: "beta", Address: "127.0.0.50", Port: p.port}}}
	p.tell()
	return p
}

// tell publishes the zones with the gateways that serve a route, and the route.
func (p *forwardPair) tell() {
	p.t.Helper()
	p.gateways = map[string][]string{"api": p.served}
	p.publish()
	if err := p.forwarder.Apply([]control.RouteSnapshot{p.route}); err != nil {
		p.t.Fatal(err)
	}
}

// ask connects as the gateway does, to the copy at a position of the route.
func (p *forwardPair) ask(position int) net.Conn {
	p.t.Helper()
	conn, err := net.Dial("unix", gatewaySocket(p.forwarder.dir, p.route, p.route.Endpoints[position]))
	if err != nil {
		p.t.Fatal(err)
	}
	p.t.Cleanup(func() { conn.Close() })
	_ = conn.SetDeadline(time.Now().Add(20 * time.Second))
	return conn
}

func (p *forwardPair) refusedHere(why string) {
	p.t.Helper()
	if err := exchange(p.ask(0)); err == nil {
		p.t.Fatalf("got through: %s", why)
	}
}

// copyAt runs one more copy somewhere, which says its name and echoes.
func (p *forwardPair) copyAt(node *serviceNode, id, address string) {
	p.t.Helper()
	listener, err := net.Listen("tcp4", net.JoinHostPort(address, netPort(p.port)))
	if err != nil {
		p.t.Fatal(err)
	}
	p.t.Cleanup(func() { listener.Close() })
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				_, _ = io.WriteString(conn, id+"\n")
				_, _ = io.Copy(conn, conn)
				conn.Close()
			}()
		}
	}()
	node.runs(append(slices.Clone(node.allocations), FilteredAllocation{ID: id, Workload: "api", Address: address, Port: p.port})...)
	p.route.Endpoints = append(p.route.Endpoints, control.Endpoint{Allocation: id, Node: node.id, Address: address, Port: p.port})
	p.tell()
}

func said(t *testing.T, conn net.Conn) string {
	t.Helper()
	line, err := bufio.NewReader(conn).ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(line)
}

func TestGatewayReachesACopyOnAnotherNode(t *testing.T) {
	p := newForwardPair(t, echoServer)
	conn := p.ask(0)
	sent := bytes.Repeat([]byte("0123456789abcdef"), 1<<16)
	go func() { _, _ = conn.Write(sent); _ = conn.(*net.UnixConn).CloseWrite() }()
	if got, err := io.ReadAll(conn); err != nil || !bytes.Equal(got, sent) {
		t.Fatalf("%d of %d bytes came back: %v", len(got), len(sent), err)
	}
}

// The gateway balances and splits a canary, so it has to get the copy that it asked
// for, and not any on that node.
func TestGatewayGetsTheCopyItAskedFor(t *testing.T) {
	p := newForwardPair(t, echoServer)
	p.copyAt(p.beta, "api-1", "127.0.0.51")
	p.copyAt(p.beta, "api-2", "127.0.0.52")
	for range 5 {
		for position, want := range map[int]string{1: "api-1", 2: "api-2"} {
			if got := said(t, p.ask(position)); got != want {
				t.Fatalf("asked for %s, got %s", want, got)
			}
		}
	}
}

// A node takes requests only from the gateway that a route to the workload was given
// to, only for a copy that is here, and only on the port it serves on.
func TestOnlyTheGatewayOfARouteIsLetIn(t *testing.T) {
	p := newForwardPair(t, echoServer)
	open := p.ask(0)
	if err := exchange(open); err != nil {
		t.Fatal(err)
	}
	p.served = nil
	p.tell()
	ends(t, open, "a connection outlives its route")
	p.refusedHere("without a route")
	p.served = []string{"gamma"}
	p.tell()
	p.refusedHere("the route of another gateway")

	p.served = []string{"alpha"}
	good := p.route
	for why, change := range map[string]func(*control.Endpoint){
		"another port": func(e *control.Endpoint) { e.Port++ },
		"another copy": func(e *control.Endpoint) { e.Allocation = "api-7" },
	} {
		p.route.Endpoints = []control.Endpoint{good.Endpoints[0]}
		change(&p.route.Endpoints[0])
		p.tell()
		p.refusedHere(why)
	}
	p.route = good
	// Either a workload is calling, whom the policy judges, or a gateway is.
	for _, caller := range []string{"web", ""} {
		stream, err := p.alpha.open(t.Context(), "beta", serviceCall{workload: "api", port: p.port,
			caller: caller, route: apiHost, allocation: "api-0"}, p.ask(0).(*net.UnixConn))
		if (err == nil) != (caller == "") {
			t.Fatalf("a gateway that calls as %q: %v", caller, err)
		}
		if err == nil {
			_ = stream.Close()
		}
	}
	p.beta.runs(FilteredAllocation{ID: "api-0", Workload: "other", Address: "127.0.0.50", Port: p.port})
	p.refusedHere("a copy of something else")
	p.beta.runs(FilteredAllocation{ID: "api-0", Workload: "api", Address: "127.0.0.50", Port: p.port})
	if err := exchange(p.ask(0)); err != nil {
		t.Fatalf("in the end: %v", err)
	}
}

// Missing one measurement takes a copy off the names, and not away from the gateway.
func TestGatewayGoesOnWithACopyNobodyMeasured(t *testing.T) {
	p := newForwardPair(t, echoServer)
	zone := p.beta.zone
	zone.Records = nil
	if err := p.beta.Apply(zone); err != nil {
		t.Fatal(err)
	}
	if err := exchange(p.ask(0)); err != nil {
		t.Fatal(err)
	}
}

// What the gateway sends is read only once a copy takes it. So a request that must
// not be repeated reaches another copy whole, and exactly once.
func TestRequestGoesToAnotherCopy(t *testing.T) {
	p := newForwardPair(t, echoServer)
	p.copyAt(p.alpha, "api-1", "127.0.0.60")
	for _, step := range []struct {
		why  string
		harm func()
	}{
		{"a copy that is gone", func() { p.beta.runs() }},
		{"a node that is gone", func() { _ = p.beta.Close() }},
		{"asked again at once", func() {}},
		{"a node nobody knows", func() { p.peers = map[string]control.ServicePeer{"alpha": p.alpha.peer}; p.publish() }},
	} {
		step.harm()
		begun := time.Now()
		conn := p.ask(0)
		if _, err := conn.Write([]byte("only once")); err != nil {
			t.Fatal(err)
		}
		_ = conn.(*net.UnixConn).CloseWrite()
		if got, err := io.ReadAll(conn); err != nil || string(got) != "api-1\nonly once" {
			t.Fatalf("%s: got %q, %v", step.why, got, err)
		}
		if took := time.Since(begun); took > 4*time.Second {
			t.Fatalf("%s: it took %s", step.why, took)
		}
	}
	// The address may have been given to another workload meanwhile.
	p.alpha.runs(FilteredAllocation{ID: "other-0", Workload: "other", Address: "127.0.0.60", Port: p.port})
	p.refusedHere("nobody is left")
}

func TestStandInAnswersOnce(t *testing.T) {
	for sent, want := range map[string]string{
		"GET / HTTP/1.1\r\nHost: a\r\n\r\n":                           "GET / HTTP/1.1\r\nConnection: close\r\nHost: a\r\n\r\n",
		"POST / HTTP/1.1\r\nHost: a\r\n\r\nconnection: x\r\n\r\n":     "POST / HTTP/1.1\r\nConnection: close\r\nHost: a\r\n\r\nconnection: x\r\n\r\n",
		"GET / HTTP/1.1\r\nConnection: Upgrade\r\nHost: a\r\n\r\nraw": "GET / HTTP/1.1\r\nConnection: Upgrade\r\nHost: a\r\n\r\nraw",
		"cut sh":                               "cut sh",
		"GET /" + strings.Repeat("x", 100<<10): "GET /" + strings.Repeat("x", 100<<10),
	} {
		// Byte by byte, as it may arrive.
		got, err := io.ReadAll(closing(bufio.NewReaderSize(iotest.OneByteReader(strings.NewReader(sent)), 64<<10)))
		if err != nil || string(got) != want {
			t.Errorf("%.60q became %.90q, %v", sent, got, err)
		}
	}
}

// A node that says nothing holds up the requests that were on their way, and no more.
// What the gateway keeps open for later is closed soon, so that none waits on it for long.
func TestSilentNodeHoldsUpOneRequest(t *testing.T) {
	t.Parallel() // it waits, and nothing else has to
	p := newForwardPair(t, echoServer)
	p.copyAt(p.alpha, "api-1", "127.0.0.60")
	cut := p.cable(true)
	kept := p.ask(0)
	if err := exchange(kept); err != nil {
		t.Fatal(err)
	}
	cut.Store(true)
	begun := time.Now()
	if got := said(t, p.ask(0)); got != "api-1" || time.Since(begun) > 8*time.Second {
		t.Fatalf("%s after %s", got, time.Since(begun))
	}
	if _, err := kept.Read(make([]byte, 1)); err == nil || time.Since(begun) > 8*time.Second {
		t.Fatalf("a connection to the silent node is kept: %v after %s", err, time.Since(begun))
	}
	begun = time.Now()
	for range 10 {
		if got := said(t, p.ask(0)); got != "api-1" {
			t.Fatal(got)
		}
	}
	if took := time.Since(begun); took > time.Second {
		t.Fatalf("the next ten took %s", took)
	}
	// After the pause one of them tries, and the others do not wait for it.
	p.alpha.mu.Lock()
	p.alpha.beyond["beta"].failedAt = time.Now().Add(-servicePeerPause)
	p.alpha.mu.Unlock()
	first := p.alpha.inOrder(p.route.Endpoints)
	second := p.alpha.inOrder(p.route.Endpoints)
	if first[0].Node != "beta" || second[0].Node != "alpha" {
		t.Fatalf("after the pause %v and %v", first, second)
	}
}

// cable puts a proxy between the nodes that can go dead without a word. A connection
// made while it is dead goes through, unless it stays cut.
func (p *servicePair) cable(stays bool) *atomic.Bool {
	p.t.Helper()
	front, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		p.t.Fatal(err)
	}
	p.t.Cleanup(func() { front.Close() })
	cut := &atomic.Bool{}
	go func() {
		for {
			conn, err := front.Accept()
			if err != nil {
				return
			}
			back, err := net.Dial("tcp4", net.JoinHostPort(p.beta.peer.Address, netPort(p.beta.peer.Port)))
			if err != nil {
				return
			}
			dead := cut
			if cut.Load() && !stays {
				dead = &atomic.Bool{} // the cable is mended, the old connection is not
			}
			pass := func(to, from net.Conn) {
				buffer := make([]byte, 32<<10)
				for {
					n, err := from.Read(buffer)
					if err != nil {
						return
					}
					if !dead.Load() {
						_, _ = to.Write(buffer[:n])
					}
				}
			}
			go pass(back, conn)
			go pass(conn, back)
			p.t.Cleanup(func() { conn.Close(); back.Close() })
		}
	}()
	zone := p.alpha.zone
	zone.Peers = maps.Clone(zone.Peers)
	zone.Peers["beta"] = control.ServicePeer{Address: "127.0.0.1", Port: front.Addr().(*net.TCPAddr).Port, Identity: p.beta.peer.Identity}
	if err := p.alpha.Apply(zone); err != nil {
		p.t.Fatal(err)
	}
	return cut
}

func TestSocketsFollowTheRoutes(t *testing.T) {
	p := newForwardPair(t, echoServer)
	now := time.Now()
	p.forwarder.now = func() time.Time { return now }
	path := gatewaySocket(p.forwarder.dir, p.route, p.route.Endpoints[0])
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0o666 {
		t.Fatalf("the gateway cannot use it: %v, %v", info, err)
	}
	// What the gateway keeps open to a copy must not be taken for its successor.
	moved := p.route
	moved.Endpoints = []control.Endpoint{p.route.Endpoints[0]}
	moved.Endpoints[0].Address = "10.42.0.99"
	if gatewaySocket(p.forwarder.dir, moved, moved.Endpoints[0]) == path {
		t.Fatal("a copy that was replaced is reached at the same place")
	}

	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	p.tell()
	if err := exchange(p.ask(0)); err != nil {
		t.Fatalf("after somebody cleaned up: %v", err)
	}
	apply := func(routes ...control.RouteSnapshot) {
		t.Helper()
		if err := p.forwarder.Apply(routes); err != nil {
			t.Fatal(err)
		}
	}
	apply()
	now = now.Add(upstreamGrace - time.Second)
	apply()
	if err := exchange(p.ask(0)); err != nil {
		t.Fatalf("a request that was on its way: %v", err)
	}
	now = now.Add(time.Second)
	apply()
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("still there: %v", err)
	}

	// What an operator put there stays, and what a killed process left does not.
	for name, stays := range map[string]bool{"README": true, "copy-x.sock": true, filepath.Base(path): false} {
		if err := os.WriteFile(filepath.Join(p.forwarder.dir, name), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		again, err := NewForwarder(p.alpha.Services, p.forwarder.dir)
		if err != nil {
			t.Fatal(err)
		}
		if err := again.Apply(nil); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(filepath.Join(p.forwarder.dir, name)); (err == nil) != stays {
			t.Errorf("%s: %v", name, err)
		}
	}
	for _, dir := range []string{"relative", "/a b", "/" + strings.Repeat("x", 80)} {
		if _, err := NewForwarder(p.alpha.Services, dir); err == nil {
			t.Errorf("%q was accepted", dir)
		}
	}
}

// Of a copy elsewhere the node knows nothing but where it is. It takes it only when
// there is a way, and never as an address.
func TestRouterAndCopiesOnOtherNodes(t *testing.T) {
	p := newForwardPair(t, echoServer)
	p.route.Endpoints = append(p.route.Endpoints, control.Endpoint{Allocation: "api-1", Node: "alpha", Address: "127.0.0.60", Port: 80})
	action := control.Action{Kind: control.ActionPublishRoute, Target: apiHost, Workload: "api", Node: "alpha",
		Port: 443, Exposure: "public", Route: &p.route}
	gateway := &recordingGateway{}
	router := NewRouter(gateway)
	router.Endpoints = func(string) []control.Endpoint { return p.route.Endpoints[1:] }
	if _, err := router.Execute(t.Context(), action); err == nil {
		t.Fatal("published without a way to the copy")
	}
	router.Forwarder = p.forwarder
	if _, err := router.Execute(t.Context(), action); err != nil {
		t.Fatal(err)
	}
	path := gatewaySocket(p.forwarder.dir, p.route, p.route.Endpoints[0])
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if _, err := router.Reassert(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(path); err != nil {
		t.Fatalf("a socket that somebody removed: %v", err)
	}
	claimed := p.route
	claimed.Endpoints = []control.Endpoint{{Allocation: "api-9", Node: "alpha", Address: "127.0.0.61", Port: 80}}
	action.Route = &claimed
	if _, err := router.Execute(t.Context(), action); err == nil {
		t.Fatal("published a copy that is said to be here and is not")
	}
}

func TestGatewayIsNeverGivenAForeignAddress(t *testing.T) {
	route := routeTo("10.0.0.2", "10.0.0.3")
	route.Endpoints[1].Node = "other"
	split := route
	for i, weight := range []int{9, 1} {
		split.Weighted = append(split.Weighted, control.WeightedEndpoint{Endpoint: route.Endpoints[i], Weight: weight})
	}
	socket := "unix/" + gatewaySocket("/run/x", route, route.Endpoints[1])
	for name, test := range map[string]struct {
		route control.RouteSnapshot
		files bool
	}{"configuration": {route, false}, "canary": {split, false}, "files": {route, true}} {
		caddy := newFakeCaddy(t)
		dir := filepath.Join(t.TempDir(), "u")
		gateway := gatewayFor(t, caddy, func(c *CaddyConfig) {
			c.NodeID, c.SocketDir = "base", "/run/x"
			if test.files {
				c.UpstreamDir = dir
			}
		})
		if err := gateway.Apply(t.Context(), []control.RouteSnapshot{test.route}); err != nil {
			t.Fatal(err)
		}
		given := string(caddy.payloads[len(caddy.payloads)-1])
		if test.files {
			raw, _ := os.ReadFile(filepath.Join(dir, "app.example.com_80.1"))
			given = string(raw)
		}
		if !strings.Contains(given, socket) || strings.Contains(given, "10.0.0.3") {
			t.Errorf("%s:\n%s", name, given)
		}
	}
}

// All of it with the Caddy that A4S_CADDY_TEST names. One copy is beside the gateway
// and one on another node, which is replaced, restarted, cut off and lost while
// clients read and write. See TestCaddyFollowsCopiesWithoutAReload for how to run it.
func TestCaddyReachesCopiesOnOtherNodes(t *testing.T) {
	caddy := startCaddy(t)
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		address, _, _ := net.SplitHostPort(r.Context().Value(http.LocalAddrContextKey).(net.Addr).String())
		fmt.Fprintf(w, "%s %s", address, body)
	})
	p := newForwardPair(t, func(conn *net.TCPConn) { conn.Close() })
	serve := func(node *serviceNode, id, address string) *http.Server {
		listener, err := net.Listen("tcp4", net.JoinHostPort(address, "8080"))
		if err != nil {
			t.Fatal(err)
		}
		server := &http.Server{Handler: handler}
		go server.Serve(listener)
		t.Cleanup(func() { server.Close() })
		node.runs(append(slices.Clone(node.allocations), FilteredAllocation{ID: id, Workload: "api", Address: address, Port: 8080})...)
		return server
	}
	p.alpha.runs()
	p.beta.runs()
	here, there := serve(p.alpha, "api-0", "127.0.0.70"), serve(p.beta, "api-1", "127.0.0.71")
	p.route.Port, p.route.Endpoints = 80, []control.Endpoint{
		{Allocation: "api-0", Node: "alpha", Address: "127.0.0.70", Port: 8080},
		{Allocation: "api-1", Node: "beta", Address: "127.0.0.71", Port: 8080}}
	p.tell()
	gateway, err := NewCaddyGateway(CaddyConfig{AdminAddress: caddy.admin, UpstreamDir: caddy.dir + "/upstreams",
		NodeID: "alpha", SocketDir: p.forwarder.dir})
	if err != nil {
		t.Fatal(err)
	}
	apply := func() {
		t.Helper()
		p.tell()
		if err := gateway.Apply(t.Context(), []control.RouteSnapshot{p.route}); err != nil {
			t.Fatal(err)
		}
	}
	for end := time.Now().Add(30 * time.Second); gateway.Apply(t.Context(), []control.RouteSnapshot{p.route}) != nil; time.Sleep(100 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("Caddy does not take a configuration")
		}
	}
	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}, Timeout: 12 * time.Second}
	var sent atomic.Int64
	ask := func() (string, time.Duration, error) {
		method, body := http.MethodGet, ""
		if n := sent.Add(1); n%2 == 0 {
			method, body = http.MethodPost, fmt.Sprint("order ", n)
		}
		request, err := http.NewRequest(method, "http://127.0.0.1/", strings.NewReader(body))
		if err != nil {
			return "", 0, err
		}
		begun := time.Now()
		request.Host = apiHost
		response, err := client.Do(request)
		if err != nil {
			return "", time.Since(begun), err
		}
		defer response.Body.Close()
		raw, err := io.ReadAll(response.Body)
		from, echoed, _ := strings.Cut(string(raw), " ")
		if err == nil && (response.StatusCode != http.StatusOK || echoed != body) {
			err = fmt.Errorf("%s %s: %q", method, response.Status, raw)
		}
		return from, time.Since(begun), err
	}
	// during asks all the time and returns who answered.
	during := func(when string, allowed int, change func()) map[string]int {
		t.Helper()
		type answer struct {
			from string
			took time.Duration
			err  error
		}
		answers, done := make(chan answer, 1<<16), make(chan struct{})
		finished := make(chan struct{}, 4)
		for range 4 {
			go func() {
				defer func() { finished <- struct{}{} }()
				for {
					select {
					case <-done:
						return
					case <-time.After(3 * time.Millisecond):
					}
					from, took, err := ask()
					answers <- answer{from, took, err}
				}
			}()
		}
		change()
		close(done)
		for range 4 {
			<-finished
		}
		close(answers)
		by, failed, longest := map[string]int{}, 0, time.Duration(0)
		for a := range answers {
			longest = max(longest, a.took)
			if a.err != nil {
				if failed++; failed > allowed {
					t.Errorf("%s: %v after %s", when, a.err, a.took)
				}
				continue
			}
			by[a.from]++
		}
		t.Logf("%s: %v, %d failed, longest %s", when, by, failed, longest.Round(time.Millisecond))
		return by
	}
	during("warming up", 1<<16, func() { time.Sleep(time.Second) })
	if by := during("both", 0, func() { time.Sleep(2 * time.Second) }); by["127.0.0.70"]*3 < by["127.0.0.71"] || by["127.0.0.71"]*3 < by["127.0.0.70"] {
		t.Errorf("not shared: %v", by)
	}
	reloads := caddy.reloads()
	during("the copy there is replaced", 0, func() {
		local := p.route.Endpoints[:1]
		for n := range 10 {
			address := fmt.Sprintf("127.0.0.%d", 80+n)
			p.route.Endpoints = local
			apply()
			time.Sleep(50 * time.Millisecond)
			_ = there.Shutdown(t.Context())
			p.beta.runs()
			there = serve(p.beta, "api-1", address)
			p.route.Endpoints = []control.Endpoint{local[0], {Allocation: "api-1", Node: "beta", Address: address, Port: 8080}}
			apply()
			time.Sleep(50 * time.Millisecond)
		}
	})
	if got := caddy.reloads(); got != reloads {
		t.Errorf("Caddy was reloaded %d times", got-reloads)
	}
	// A POST that was with the node when it went away may have been carried out, so
	// it must not be sent again.
	during("the node there restarts", 4, func() {
		time.Sleep(300 * time.Millisecond)
		_ = p.beta.Close()
		time.Sleep(time.Second)
		p.beta.start(t)
		p.tell()
		time.Sleep(time.Second)
	})
	// Whoever stood in for it must not go on doing so.
	p.alpha.mu.Lock()
	if peer := p.alpha.beyond["beta"]; peer != nil && !peer.failedAt.IsZero() {
		peer.failedAt = time.Now().Add(-servicePeerPause)
	}
	p.alpha.mu.Unlock()
	if by := during("the node there is back", 0, func() { time.Sleep(2 * time.Second) }); by["127.0.0.89"]*3 < by["127.0.0.70"] {
		t.Errorf("not shared again: %v", by)
	}
	during("the copy here stops", 4, func() {
		time.Sleep(300 * time.Millisecond)
		_ = here.Close()
		time.Sleep(2 * time.Second)
	})
	p.alpha.runs()
	here = serve(p.alpha, "api-0", "127.0.0.70")
	time.Sleep(failedFor)
	// What Caddy has open does not go over the cable.
	_ = p.beta.Close()
	p.beta.start(t)
	p.tell()
	cut := p.cable(true)
	during("on the cable", 0, func() { time.Sleep(time.Second) })
	during("the cable is cut", 8, func() { cut.Store(true); time.Sleep(9 * time.Second) })
	during("the next requests", 0, func() { time.Sleep(2 * time.Second) })
}

const failedFor = 2500 * time.Millisecond
