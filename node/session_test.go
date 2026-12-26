package node

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"net"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/arcbjorn/a4s/control"
)

// enrolledPeer enrolls a node whose behaviour after the handshake is the
// test's, so it can stop answering or answer wrongly.
func enrolledPeer(t *testing.T, fixture *enrollFixture) net.Conn {
	t.Helper()
	conn, err := net.Dial("tcp", fixture.listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	negotiated, _, err := connectToServer(conn, "base", fixture.nodeKey, ControllerTrust{Keys: fixture.dispatcher.Keys}, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	stream, err := newSecureConn(conn, negotiated.sendKey, negotiated.receiveKey, negotiated.buffered)
	if err != nil {
		t.Fatal(err)
	}
	waitForNode(t, fixture.registry, "base")
	return stream
}

func boundExecutor(fixture *enrollFixture) *RegistryExecutor {
	executor := NewRegistryExecutor(fixture.registry, "control-1", fixture.serverKey)
	executor.Bind("web-public", "placement-r0", 0, "lease-1")
	return executor
}

func createOnBase(id string) control.Action {
	return control.Action{ID: "create-" + id, Kind: control.ActionCreateAllocation, Target: id,
		Workload: "web", Node: "base", Image: testImage,
		Resources: control.Resources{CPUMillis: 100, MemoryMB: 128}}
}

func waitForNoNodes(t *testing.T, registry *Registry) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if len(registry.Nodes()) == 0 {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("the registry still lists %v", registry.Nodes())
}

// The registry is what the control plane reports node reachability from. A
// session that ended has to leave it without anyone trying to use it first, or
// an idle node that died keeps attracting work.
func TestEndedSessionLeavesTheRegistry(t *testing.T) {
	fixture := newEnrollFixture(t)
	defer fixture.stop()
	peer := enrolledPeer(t, fixture)
	if err := peer.Close(); err != nil {
		t.Fatal(err)
	}
	waitForNoNodes(t, fixture.registry)

	_, err := boundExecutor(fixture).Execute(createOnBase("web-0"))
	if err == nil || !strings.Contains(err.Error(), "not connected") {
		t.Fatalf("want the node reported as not connected, got %v", err)
	}
}

// A node that accepts an action and never answers must not hold the control
// plane, which drives every goal from one loop.
func TestSilentNodeIsGivenUpOn(t *testing.T) {
	fixture := newEnrollFixture(t)
	defer fixture.stop()
	enrolledPeer(t, fixture)
	session, _ := fixture.registry.Get("base")
	session.limits = func(control.ActionKind) time.Duration { return 50 * time.Millisecond }

	started := time.Now()
	_, err := boundExecutor(fixture).Execute(createOnBase("web-0"))
	if err == nil || !strings.Contains(err.Error(), "no answer to create_allocation") {
		t.Fatalf("want the missing answer reported, got %v", err)
	}
	if took := time.Since(started); took > 2*time.Second {
		t.Fatalf("giving up took %s", took)
	}
	// The late answer would be read as the reply to the next action, so the
	// session cannot be kept.
	waitForNoNodes(t, fixture.registry)
}

func TestSessionEndsWhenRepliesDoNotMatch(t *testing.T) {
	respond := func(t *testing.T, stream net.Conn, response DispatchResponse) {
		t.Helper()
		if err := writeFrame(stream, response); err != nil {
			t.Error(err)
		}
	}

	t.Run("answer to another envelope", func(t *testing.T) {
		fixture := newEnrollFixture(t)
		defer fixture.stop()
		peer := enrolledPeer(t, fixture)
		go func() {
			var signed SignedAction
			if err := readFrame(sessionFrames(peer), &signed); err != nil {
				t.Error(err)
				return
			}
			respond(t, peer, DispatchResponse{EnvelopeID: "placement-r0-999", Result: &DispatchResult{}})
		}()
		_, err := boundExecutor(fixture).Execute(createOnBase("web-0"))
		if err == nil || !strings.Contains(err.Error(), "node answered envelope") {
			t.Fatalf("want the mismatched answer refused, got %v", err)
		}
		waitForNoNodes(t, fixture.registry)
	})

	t.Run("answer to nothing", func(t *testing.T) {
		fixture := newEnrollFixture(t)
		defer fixture.stop()
		peer := enrolledPeer(t, fixture)
		respond(t, peer, DispatchResponse{EnvelopeID: "placement-r0-1", Result: &DispatchResult{}})
		waitForNoNodes(t, fixture.registry)
	})
}

// An action too large to send never leaves, so the session it would have used
// is still good.
func TestOversizedActionKeepsTheSession(t *testing.T) {
	fixture := newEnrollFixture(t)
	defer fixture.stop()
	enrolledPeer(t, fixture)
	session, _ := fixture.registry.Get("base")

	action := createOnBase("web-0")
	action.Reason = strings.Repeat("x", maxSessionBytes)
	_, err := boundExecutor(fixture).Execute(action)
	if err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("want the oversized action refused, got %v", err)
	}
	if current, ok := fixture.registry.Get("base"); !ok || current != session {
		t.Fatal("an action that was never sent ended the session")
	}
}

// The end of a replaced session arrives after the node has already come back,
// and must not take the new session with it.
func TestReplacedSessionDoesNotReleaseItsSuccessor(t *testing.T) {
	registry := NewRegistry()
	open := func() *NodeConnection {
		server, node := net.Pipe()
		t.Cleanup(func() { node.Close() })
		connection := newNodeConnection("base", server, server, func(ended *NodeConnection, _ error) {
			registry.release(ended)
		})
		registry.add(connection)
		return connection
	}
	first, second := open(), open()
	select {
	case <-first.ended:
	default:
		t.Fatal("the replaced session was left open")
	}
	registry.release(first)
	if current, ok := registry.Get("base"); !ok || current != second {
		t.Fatal("releasing the replaced session dropped its successor")
	}
	registry.CloseAll()
	if len(registry.Nodes()) != 0 {
		t.Fatal("CloseAll left a session registered")
	}
}

func TestAnswerLimitAllowsForDataMovement(t *testing.T) {
	if answerLimit(control.ActionDatabaseBackup) <= DefaultPostgresBackupTimeout {
		t.Fatal("the server gives up before the node's own backup limit")
	}
	if answerLimit(control.ActionProbeReadiness) >= answerLimit(control.ActionPullImage) {
		t.Fatal("a probe is allowed as long as an image pull")
	}
}

// listenAt starts a server for the fixture's node on a chosen address, which is
// what a restarted control plane looks like to the node.
func listenAt(t *testing.T, address string, serverKey ed25519.PrivateKey, keys map[string]ed25519.PublicKey) (*Registry, *Listener, func()) {
	t.Helper()
	registry := NewRegistry()
	var listener *Listener
	var err error
	deadline := time.Now().Add(3 * time.Second)
	for {
		listener, err = Listen("tcp", address, registry, ListenerConfig{
			NodeKeys: keys, ServerKeyID: "control-1", ServerKey: serverKey, HandshakeTimeout: 2 * time.Second,
		})
		if err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal(err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = listener.Serve(ctx)
	}()
	return registry, listener, func() {
		cancel()
		<-done
		registry.CloseAll()
	}
}

func sessionDispatcher(t *testing.T, serverKey ed25519.PublicKey) (*Dispatcher, *supervisedBackend) {
	t.Helper()
	ledger, err := OpenFileLedger(filepath.Join(t.TempDir(), "ledger.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ledger.Close() })
	backend := &supervisedBackend{states: map[string]BackendState{}}
	return &Dispatcher{
		NodeID: "base", Keys: map[string]ed25519.PublicKey{"control-1": serverKey},
		Runtime: NewContainerRuntime(backend), Ledger: ledger, Now: time.Now,
	}, backend
}

func keyPair(t *testing.T) (ed25519.PublicKey, ed25519.PrivateKey) {
	t.Helper()
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return public, private
}

// A server restart is routine, and its nodes have to come back by themselves.
// The daemon used to exit cleanly when the server closed its session, which a
// service manager told to restart on failure leaves stopped.
func TestNodeReturnsAfterServerRestart(t *testing.T) {
	nodePublic, nodeKey := keyPair(t)
	serverPublic, serverKey := keyPair(t)
	keys := map[string]ed25519.PublicKey{"base": nodePublic}
	first, listener, stopFirst := listenAt(t, "127.0.0.1:0", serverKey, keys)
	address := listener.Addr().String()
	dispatcher, _ := sessionDispatcher(t, serverPublic)

	ctx, cancel := context.WithCancel(context.Background())
	var connects atomic.Int32
	done := make(chan error, 1)
	go func() {
		done <- MaintainSession(ctx, SessionConfig{
			Network: "tcp", Address: address, NodeID: "base", NodeKey: nodeKey,
			Dispatcher: dispatcher, ReconnectMin: 5 * time.Millisecond, ReconnectMax: 20 * time.Millisecond,
			OnConnect: func(string) { connects.Add(1) },
		})
	}()
	waitForNode(t, first, "base")
	run := func(registry *Registry) control.Evidence {
		t.Helper()
		executor := NewRegistryExecutor(registry, "control-1", serverKey)
		executor.Bind("web-public", "placement-r0", 0, "lease-1")
		evidence, err := executor.Execute(createOnBase("web-0"))
		if err != nil {
			t.Fatal(err)
		}
		return evidence
	}
	before := run(first)
	stopFirst()

	second, _, stopSecond := listenAt(t, address, serverKey, keys)
	defer stopSecond()
	waitForNode(t, second, "base")
	// The dispatcher and its ledger outlived the connection, so work repeated by
	// the new server returns the recorded result.
	if after := run(second); !after.ObservedAt.Equal(before.ObservedAt) {
		t.Fatalf("the repeated action ran again: %s, then %s", before.ObservedAt, after.ObservedAt)
	}
	if connects.Load() != 2 {
		t.Fatalf("expected two enrollments, got %d", connects.Load())
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("a requested shutdown was reported as an error: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("MaintainSession did not stop when its context ended")
	}
}

// A refused node keeps asking, because the refusal is corrected on the server.
func TestRefusedNodeKeepsTrying(t *testing.T) {
	nodePublic, nodeKey := keyPair(t)
	strangerPublic, _ := keyPair(t)
	serverPublic, serverKey := keyPair(t)
	_, listener, stopFirst := listenAt(t, "127.0.0.1:0", serverKey,
		map[string]ed25519.PublicKey{"base": strangerPublic})
	address := listener.Addr().String()
	dispatcher, _ := sessionDispatcher(t, serverPublic)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	refusals := make(chan error, 64)
	go func() {
		_ = MaintainSession(ctx, SessionConfig{
			Network: "tcp", Address: address, NodeID: "base", NodeKey: nodeKey,
			Dispatcher: dispatcher, ReconnectMin: 5 * time.Millisecond, ReconnectMax: 20 * time.Millisecond,
			OnDisconnect: func(err error, _ time.Duration) {
				select {
				case refusals <- err:
				default:
				}
			},
		})
	}()
	for range 2 {
		select {
		case err := <-refusals:
			if err == nil || !strings.Contains(err.Error(), "refused enrollment") {
				t.Fatalf("want a refusal, got %v", err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("the node stopped trying after a refusal")
		}
	}
	stopFirst()
	corrected, _, stopSecond := listenAt(t, address, serverKey, map[string]ed25519.PublicKey{"base": nodePublic})
	defer stopSecond()
	waitForNode(t, corrected, "base")
}

func TestMaintainSessionRefusesWhatRetryingCannotFix(t *testing.T) {
	_, key := keyPair(t)
	if err := MaintainSession(context.Background(), SessionConfig{NodeKey: key}); err == nil {
		t.Fatal("a session without a dispatcher was accepted")
	}
	if err := MaintainSession(context.Background(), SessionConfig{Dispatcher: &Dispatcher{}}); err == nil {
		t.Fatal("a session without an identity key was accepted")
	}
}

// The reply carries the envelope id even for an action the node rejects, which
// is what lets the server tell a refusal from a stream out of step.
func TestRejectedActionKeepsTheSession(t *testing.T) {
	fixture := newEnrollFixture(t)
	defer fixture.stop()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		_ = DialServer(ctx, "tcp", fixture.listener.Addr().String(), "base",
			fixture.nodeKey, fixture.dispatcher, 2*time.Second)
	}()
	waitForNode(t, fixture.registry, "base")
	session, _ := fixture.registry.Get("base")

	_, stranger := keyPair(t)
	executor := NewRegistryExecutor(fixture.registry, "control-1", stranger)
	executor.Bind("web-public", "placement-r0", 0, "lease-1")
	if _, err := executor.Execute(createOnBase("web-0")); err == nil ||
		!strings.Contains(err.Error(), "node rejected action") {
		t.Fatalf("want the forged action rejected by the node, got %v", err)
	}
	if _, err := boundExecutor(fixture).Execute(createOnBase("web-0")); err != nil {
		t.Fatalf("the session did not survive a rejected action: %v", err)
	}
	if current, _ := fixture.registry.Get("base"); current != session {
		t.Fatal("a rejected action cost the node its session")
	}
}
