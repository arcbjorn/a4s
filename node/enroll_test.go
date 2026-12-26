package node

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"io"
	"net"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/arcbjorn/a4s/control"
)

type enrollFixture struct {
	registry   *Registry
	listener   *Listener
	nodeKey    ed25519.PrivateKey
	serverKey  ed25519.PrivateKey
	dispatcher *Dispatcher
	backend    *supervisedBackend
	errs       chan error
	stop       func()
}

func newEnrollFixture(t *testing.T) *enrollFixture {
	t.Helper()
	nodePublic, nodePrivate, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	serverPublic, serverPrivate, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	registry := NewRegistry()
	errs := make(chan error, 8)
	listener, err := Listen("tcp", "127.0.0.1:0", registry, ListenerConfig{
		NodeKeys:         map[string]ed25519.PublicKey{"base": nodePublic},
		ServerKeyID:      "control-1",
		ServerKey:        serverPrivate,
		HandshakeTimeout: 2 * time.Second,
		OnError:          func(err error) { errs <- err },
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		_ = listener.Serve(ctx)
	}()

	dir := t.TempDir()
	ledger, err := OpenFileLedger(filepath.Join(dir, "ledger.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	desired, err := OpenDesiredState(filepath.Join(dir, "desired.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	backend := &supervisedBackend{states: map[string]BackendState{}}
	dispatcher := &Dispatcher{
		NodeID: "base", Keys: map[string]ed25519.PublicKey{"control-1": serverPublic},
		Runtime: NewContainerRuntime(backend), Ledger: ledger, Desired: desired, Now: time.Now,
	}

	return &enrollFixture{
		registry: registry, listener: listener, nodeKey: nodePrivate,
		serverKey: serverPrivate, dispatcher: dispatcher, backend: backend, errs: errs,
		stop: func() {
			cancel()
			_ = listener.Close()
			registry.CloseAll()
			wg.Wait()
			_ = ledger.Close()
		},
	}
}

// waitForNode blocks until the node registers or the deadline passes.
func waitForNode(t *testing.T, registry *Registry, nodeID string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if _, ok := registry.Get(nodeID); ok {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("node %q never enrolled", nodeID)
}

// A node that holds its enrolled key is admitted, and the server can then issue
// capabilities to it over the same connection.
func TestEnrolledNodeReceivesCapabilities(t *testing.T) {
	fixture := newEnrollFixture(t)
	defer fixture.stop()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		_ = DialServer(ctx, "tcp", fixture.listener.Addr().String(), "base",
			fixture.nodeKey, fixture.dispatcher, 2*time.Second)
	}()
	waitForNode(t, fixture.registry, "base")

	executor := NewRegistryExecutor(fixture.registry, "control-1", fixture.serverKey)
	executor.Bind("web-public", "placement-r0", 0, "lease-1")
	evidence, err := executor.Execute(control.Action{
		ID: "create-web-0", Kind: control.ActionCreateAllocation, Target: "web-0",
		Workload: "web", Node: "base", Image: testImage,
		Resources: control.Resources{CPUMillis: 100, MemoryMB: 128},
	})
	if err != nil {
		t.Fatalf("enrolled node did not accept a capability: %v", err)
	}
	if evidence.Kind != control.EvidenceAllocationCreated {
		t.Fatalf("unexpected evidence: %+v", evidence)
	}
}

// A node whose key is not enrolled must be refused, and must never appear in the
// registry where it could be issued capabilities.
func TestUnenrolledNodeIsRefused(t *testing.T) {
	fixture := newEnrollFixture(t)
	defer fixture.stop()

	_, impostorKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	conn, err := net.Dial("tcp", fixture.listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	// The impostor claims an enrolled identity but holds the wrong key.
	_, err = ConnectToServer(conn, "base", impostorKey, ControllerTrust{Keys: fixture.dispatcher.Keys}, 2*time.Second)
	if err == nil {
		t.Fatal("an impostor completed enrollment")
	}
	if !strings.Contains(err.Error(), "refused") {
		t.Fatalf("unexpected enrollment error: %v", err)
	}
	if _, registered := fixture.registry.Get("base"); registered {
		t.Fatal("a refused connection was registered")
	}
}

// A node claiming an identity that was never enrolled is refused with the same
// generic reason, so an attacker cannot enumerate valid node identities.
func TestUnknownNodeIdentityIsRefusedGenerically(t *testing.T) {
	fixture := newEnrollFixture(t)
	defer fixture.stop()

	conn, err := net.Dial("tcp", fixture.listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	_, err = ConnectToServer(conn, "does-not-exist", fixture.nodeKey, ControllerTrust{Keys: fixture.dispatcher.Keys}, 2*time.Second)
	if err == nil {
		t.Fatal("an unknown node completed enrollment")
	}
	// The wire reason must not distinguish "unknown node" from "bad signature".
	if !strings.Contains(err.Error(), "enrollment refused") {
		t.Fatalf("refusal leaked why it failed: %v", err)
	}
}

// A node must refuse a server that names a signing key the node does not
// already trust, or a reachable impostor could nominate its own key.
func TestNodeRefusesUntrustedServerKey(t *testing.T) {
	nodePublic, nodePrivate, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	registry := NewRegistry()
	rogue, _ := testController(t)
	listener, err := Listen("tcp", "127.0.0.1:0", registry, ListenerConfig{
		NodeKeys: map[string]ed25519.PublicKey{"base": nodePublic},
		// The server names a key the node's trust map does not contain.
		ServerKeyID:      "rogue-key",
		ServerKey:        rogue.Key,
		HandshakeTimeout: 2 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = listener.Serve(ctx) }()

	dir := t.TempDir()
	ledger, err := OpenFileLedger(filepath.Join(dir, "ledger.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	defer ledger.Close()
	trusted, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	dispatcher := &Dispatcher{
		NodeID: "base", Keys: map[string]ed25519.PublicKey{"control-1": trusted},
		Runtime: NewContainerRuntime(&supervisedBackend{states: map[string]BackendState{}}),
		Ledger:  ledger, Now: time.Now,
	}

	err = DialServer(ctx, "tcp", listener.Addr().String(), "base", nodePrivate, dispatcher, 2*time.Second)
	if err == nil || !strings.Contains(err.Error(), "untrusted signing key") {
		t.Fatalf("node accepted an untrusted server key: %v", err)
	}
}

// A capability for a node that is not connected must fail rather than silently
// doing nothing.
func TestRegistryExecutorRefusesDisconnectedNode(t *testing.T) {
	registry := NewRegistry()
	_, serverKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	executor := NewRegistryExecutor(registry, "control-1", serverKey)
	executor.Bind("web-public", "placement-r0", 0, "lease-1")

	_, err = executor.Execute(control.Action{
		ID: "create-web-0", Kind: control.ActionCreateAllocation,
		Target: "web-0", Workload: "web", Node: "absent",
	})
	if err == nil || !strings.Contains(err.Error(), "not connected") {
		t.Fatalf("expected a disconnected-node error, got %v", err)
	}
}

// An action with no node cannot be routed and must be reported rather than
// guessed at.
func TestRegistryExecutorRefusesUnroutableAction(t *testing.T) {
	registry := NewRegistry()
	_, serverKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	executor := NewRegistryExecutor(registry, "control-1", serverKey)
	executor.Bind("web-public", "placement-r0", 0, "lease-1")

	_, err = executor.Execute(control.Action{
		ID: "start-web-0", Kind: control.ActionStartAllocation, Target: "web-0",
	})
	if err == nil || !strings.Contains(err.Error(), "does not name a node") {
		t.Fatalf("expected an unroutable-action error, got %v", err)
	}
}

// A reconnecting node replaces its previous session, so a stale peer cannot keep
// receiving capabilities after the node has reconnected.
func TestReconnectReplacesPriorSession(t *testing.T) {
	fixture := newEnrollFixture(t)
	defer fixture.stop()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		_ = DialServer(ctx, "tcp", fixture.listener.Addr().String(), "base",
			fixture.nodeKey, fixture.dispatcher, 2*time.Second)
	}()
	waitForNode(t, fixture.registry, "base")
	first, _ := fixture.registry.Get("base")

	go func() {
		_ = DialServer(ctx, "tcp", fixture.listener.Addr().String(), "base",
			fixture.nodeKey, fixture.dispatcher, 2*time.Second)
	}()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if current, ok := fixture.registry.Get("base"); ok && current != first {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("reconnecting node did not replace its prior session")
}

// The server reads the hello before any authentication. An unenrolled peer
// must not be able to make it buffer an arbitrarily large message.
func TestHandshakeBoundsHelloSize(t *testing.T) {
	public, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	serverConn, nodeConn := net.Pipe()
	defer serverConn.Close()
	defer nodeConn.Close()
	result := make(chan error, 1)
	self, _ := testController(t)
	go func() {
		_, _, err := acceptNode(serverConn, map[string]ed25519.PublicKey{"base": public}, self, 5*time.Second)
		result <- err
	}()
	go func() {
		_ = json.NewEncoder(nodeConn).Encode(Hello{Version: HandshakeVersion,
			NodeID: strings.Repeat("a", 4*maxHandshakeBytes)})
	}()
	select {
	case err := <-result:
		if err == nil {
			t.Fatal("an oversized hello was accepted")
		}
	case <-time.After(2 * time.Second):
		// The handshake deadline is 5s; refusing the hello must not wait for it.
		t.Fatal("the server accepted an oversized hello and carried on")
	}
}

// slowConn delays every read, so the server's first encrypted record arrives
// in the same read as its last handshake message.
type slowConn struct {
	net.Conn
	delay time.Duration
}

func (c slowConn) Read(p []byte) (int, error) {
	time.Sleep(c.delay)
	return c.Conn.Read(p)
}

// The first record after enrollment must reach the channel even when it was
// read together with the handshake's last message.
func TestHandshakeCarriesCoalescedFirstRecord(t *testing.T) {
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	payload := bytes.Repeat([]byte("x"), 3000)
	self, trust := testController(t)
	release := make(chan struct{})
	defer close(release)
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		negotiated, _, err := acceptNode(conn, map[string]ed25519.PublicKey{"node-a": public}, self, 5*time.Second)
		if err != nil {
			t.Error(err)
			return
		}
		secure, err := newSecureConn(conn, negotiated.sendKey, negotiated.receiveKey, negotiated.buffered)
		if err != nil {
			t.Error(err)
			return
		}
		_, _ = secure.Write(payload)
		<-release
	}()
	raw, err := net.Dial("tcp", listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	conn := slowConn{Conn: raw, delay: 100 * time.Millisecond}
	negotiated, _, err := connectToServer(conn, "node-a", private, trust, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	secure, err := newSecureConn(conn, negotiated.sendKey, negotiated.receiveKey, negotiated.buffered)
	if err != nil {
		t.Fatal(err)
	}
	if err := raw.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatal(err)
	}
	got := make([]byte, len(payload))
	if _, err := io.ReadFull(secure, got); err != nil {
		t.Fatalf("the first record after enrollment was lost: %v", err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatal("the first record arrived corrupted")
	}
}

// waitForNewSession blocks until the registry holds a session for nodeID other
// than previous.
func waitForNewSession(t *testing.T, registry *Registry, nodeID string, previous *NodeConnection) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if current, ok := registry.Get(nodeID); ok && current != previous {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("node %q never reconnected", nodeID)
}

// After a node reconnects, the server must reach it over the new session. A
// cached executor bound to the closed one made every later action fail until
// the control plane restarted.
func TestRegistryExecutorFollowsReconnect(t *testing.T) {
	fixture := newEnrollFixture(t)
	defer fixture.stop()
	address := fixture.listener.Addr().String()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		_ = DialServer(ctx, "tcp", address, "base", fixture.nodeKey, fixture.dispatcher, 2*time.Second)
	}()
	waitForNode(t, fixture.registry, "base")
	first, _ := fixture.registry.Get("base")

	executor := NewRegistryExecutor(fixture.registry, "control-1", fixture.serverKey)
	executor.Bind("web-public", "placement-r0", 0, "lease-1")
	create := func(id string) control.Action {
		return control.Action{ID: "create-" + id, Kind: control.ActionCreateAllocation, Target: id,
			Workload: "web", Node: "base", Image: testImage,
			Resources: control.Resources{CPUMillis: 100, MemoryMB: 128}}
	}
	if _, err := executor.Execute(create("web-0")); err != nil {
		t.Fatal(err)
	}

	go func() {
		_ = DialServer(ctx, "tcp", address, "base", fixture.nodeKey, fixture.dispatcher, 2*time.Second)
	}()
	waitForNewSession(t, fixture.registry, "base", first)
	if _, err := executor.Execute(create("web-1")); err != nil {
		t.Fatalf("the executor still used the closed session after a reconnect: %v", err)
	}
}

func TestRegistryObserverFollowsReconnect(t *testing.T) {
	fixture := newEnrollFixture(t)
	defer fixture.stop()
	fixture.dispatcher.Observer = &CompositeObserver{
		Runtime: NewRuntimeObserver(NewContainerRuntime(fixture.backend)),
	}
	address := fixture.listener.Addr().String()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		_ = DialServer(ctx, "tcp", address, "base", fixture.nodeKey, fixture.dispatcher, 2*time.Second)
	}()
	waitForNode(t, fixture.registry, "base")
	first, _ := fixture.registry.Get("base")

	observer := NewRegistryObserver(fixture.registry, "control-1", fixture.serverKey)
	target := control.ProbeTarget{Allocation: "web-0", Node: "base", Kind: control.ProbeProcess}
	if _, _, err := observer.ObserveReadiness(target); err != nil {
		t.Fatal(err)
	}
	go func() {
		_ = DialServer(ctx, "tcp", address, "base", fixture.nodeKey, fixture.dispatcher, 2*time.Second)
	}()
	waitForNewSession(t, fixture.registry, "base", first)
	if _, _, err := observer.ObserveReadiness(target); err != nil {
		t.Fatalf("the observer still used the closed session after a reconnect: %v", err)
	}
}

// A node that is not connected is reported as such, not measured.
func TestRegistryObserverReportsDisconnectedNode(t *testing.T) {
	observer := NewRegistryObserver(NewRegistry(), "control-1", nil)
	if _, _, err := observer.ObserveReadiness(control.ProbeTarget{Allocation: "web-0", Node: "ghost"}); err == nil {
		t.Fatal("a disconnected node produced a measurement")
	}
	if _, _, err := observer.ObserveReadiness(control.ProbeTarget{Allocation: "web-0"}); err == nil {
		t.Fatal("a target with no node produced a measurement")
	}
}

// A cancelled context must end the node's session promptly, which is what lets
// SIGTERM stop the daemon.
func TestDialServerHonorsCancellation(t *testing.T) {
	fixture := newEnrollFixture(t)
	defer fixture.stop()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- DialServer(ctx, "tcp", fixture.listener.Addr().String(), "base",
			fixture.nodeKey, fixture.dispatcher, 2*time.Second)
	}()
	waitForNode(t, fixture.registry, "base")
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("a requested shutdown was reported as an error: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("DialServer did not return after its context was cancelled")
	}
}
