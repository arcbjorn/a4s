package node

import (
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"
	"net"
	"sync"
	"time"

	"github.com/arcbjorn/a4s/control"
	"github.com/arcbjorn/a4s/internal/secretfile"
)

// Registry holds the currently connected, authenticated nodes.
//
// A node appears here only after proving possession of its enrolled key, so
// looking a node up in the registry is equivalent to having authenticated it.
// It leaves when its session ends, so the registry is also the control plane's
// answer to which nodes it can reach.
type Registry struct {
	mu    sync.Mutex
	nodes map[string]*NodeConnection
	// accepted counts every session, so that one can be told from the next.
	accepted uint64
}

func NewRegistry() *Registry {
	return &Registry{nodes: make(map[string]*NodeConnection)}
}

func (r *Registry) add(connection *NodeConnection) {
	r.mu.Lock()
	replaced := r.nodes[connection.NodeID]
	r.nodes[connection.NodeID] = connection
	r.accepted++
	connection.session = r.accepted
	r.mu.Unlock()
	// A reconnecting node replaces its prior session; the old connection is
	// closed so a stale peer cannot keep receiving capabilities. Closing reports
	// back to the registry, so it happens outside the lock.
	if replaced != nil {
		_ = replaced.Close()
	}
}

// release drops a session that ended. A node that has already reconnected holds
// a newer one, which must survive the end of the session it replaced.
func (r *Registry) release(connection *NodeConnection) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.nodes[connection.NodeID] == connection {
		delete(r.nodes, connection.NodeID)
	}
}

// Get returns the live connection for a node, if it is currently enrolled.
func (r *Registry) Get(nodeID string) (*NodeConnection, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	connection, ok := r.nodes[nodeID]
	return connection, ok
}

// Nodes lists the currently connected node IDs.
func (r *Registry) Nodes() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	ids := make([]string, 0, len(r.nodes))
	for id := range r.nodes {
		ids = append(ids, id)
	}
	return ids
}

// Sessions names the session each connected node holds. A node that went away
// and came back between two looks has another one, which is the only sign that
// it may have restarted.
func (r *Registry) Sessions() map[string]uint64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	sessions := make(map[string]uint64, len(r.nodes))
	for id, connection := range r.nodes {
		sessions[id] = connection.session
	}
	return sessions
}

// Builds returns what each connected node runs, as far as it has said so.
func (r *Registry) Builds() map[string]string {
	r.mu.Lock()
	defer r.mu.Unlock()
	builds := make(map[string]string, len(r.nodes))
	for id, connection := range r.nodes {
		builds[id] = connection.build
	}
	return builds
}

func (r *Registry) CloseAll() {
	r.mu.Lock()
	connections := make([]*NodeConnection, 0, len(r.nodes))
	for _, connection := range r.nodes {
		connections = append(connections, connection)
	}
	clear(r.nodes)
	r.mu.Unlock()
	for _, connection := range connections {
		_ = connection.Close()
	}
}

// ListenerConfig describes the server's node-facing listener.
type ListenerConfig struct {
	// NodeKeys maps node ID to the public key that node must prove it holds.
	// A node absent from this map cannot enroll.
	NodeKeys map[string]ed25519.PublicKey
	// ServerKeyID names the signing key the server will use for envelopes.
	ServerKeyID string
	// ServerKey is that key. The server proves to every node that it holds it.
	ServerKey ed25519.PrivateKey
	// Epoch says which controller this is, see ControllerIdentity.
	Epoch string
	// OnSuperseded reports that a node has served a later controller. This one must
	// not act any more, on any node.
	OnSuperseded func(*SupersededError)
	// HandshakeTimeout bounds enrollment.
	HandshakeTimeout time.Duration
	// OnError reports rejected or failed connections. Enrollment failures are
	// expected in normal operation and must not stop the listener.
	OnError func(error)
	// OnConnect and OnDisconnect report enrolled sessions starting and ending.
	// Both are optional.
	OnConnect    func(nodeID string)
	OnDisconnect func(nodeID string, cause error)
	// RequireEncryption refuses any node that does not negotiate a channel.
	//
	// The default is permissive so an older node keeps working during an
	// upgrade. On an untrusted network an operator should set this, because
	// otherwise a downgrade to plaintext is available to anyone who can strip
	// the ephemeral key from a hello.
	RequireEncryption bool
}

// Listener accepts node connections, enrolls them, and registers the
// authenticated sessions.
//
// The enrollment handshake establishes who the peer is and, when both sides
// offer an ephemeral key, agrees a session key that encrypts everything after
// it. Set RequireEncryption to refuse peers that do not negotiate a channel.
type Listener struct {
	config   ListenerConfig
	registry *Registry
	listener net.Listener
}

func Listen(network, address string, registry *Registry, config ListenerConfig) (*Listener, error) {
	if config.ServerKeyID == "" {
		return nil, fmt.Errorf("listener requires a server key id")
	}
	if len(config.ServerKey) != ed25519.PrivateKeySize {
		return nil, fmt.Errorf("listener requires the server's signing key, to prove itself to nodes")
	}
	if len(config.NodeKeys) == 0 {
		return nil, fmt.Errorf("listener requires at least one enrolled node key")
	}
	raw, err := net.Listen(network, address)
	if err != nil {
		return nil, fmt.Errorf("listen on %s/%s: %w", network, address, err)
	}
	return &Listener{config: config, registry: registry, listener: raw}, nil
}

func (l *Listener) Addr() net.Addr { return l.listener.Addr() }

func (l *Listener) Close() error { return l.listener.Close() }

// Serve accepts connections until the listener is closed or the context ends.
func (l *Listener) Serve(ctx context.Context) error {
	go func() {
		<-ctx.Done()
		_ = l.listener.Close()
	}()
	for {
		conn, err := l.listener.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return fmt.Errorf("accept node connection: %w", err)
		}
		go l.enroll(conn)
	}
}

func (l *Listener) enroll(conn net.Conn) {
	if err := configureSession(conn); err != nil {
		_ = conn.Close()
		if l.config.OnError != nil {
			l.config.OnError(err)
		}
		return
	}
	negotiated, nodeID, err := acceptNode(conn, l.config.NodeKeys, ControllerIdentity{
		KeyID: l.config.ServerKeyID, Key: l.config.ServerKey, Epoch: l.config.Epoch,
	}, l.config.HandshakeTimeout)
	if err != nil {
		// A refused connection is closed and reported, never registered.
		_ = conn.Close()
		var superseded *SupersededError
		if errors.As(err, &superseded) && l.config.OnSuperseded != nil {
			l.config.OnSuperseded(superseded)
		}
		if l.config.OnError != nil {
			l.config.OnError(err)
		}
		return
	}

	// Once a session was negotiated, every subsequent byte travels encrypted.
	// The signed envelope inside remains the authority boundary; this only
	// removes the assumption that the network path is private.
	stream := net.Conn(conn)
	if negotiated != nil {
		secure, err := newSecureConn(conn, negotiated.sendKey, negotiated.receiveKey, negotiated.buffered)
		if err != nil {
			_ = conn.Close()
			if l.config.OnError != nil {
				l.config.OnError(err)
			}
			return
		}
		stream = secure
	} else if l.config.RequireEncryption {
		// A node that offered no ephemeral key cannot be encrypted. When the
		// operator has demanded encryption, refusing is the only safe answer.
		_ = conn.Close()
		if l.config.OnError != nil {
			l.config.OnError(fmt.Errorf(
				"node %q enrolled without channel encryption, which this server requires", nodeID))
		}
		return
	}

	connection := newNodeConnection(nodeID, conn, stream, func(ended *NodeConnection, cause error) {
		l.registry.release(ended)
		if l.config.OnDisconnect != nil {
			l.config.OnDisconnect(ended.NodeID, cause)
		}
	})
	if negotiated != nil {
		connection.concurrent, connection.build = negotiated.concurrent, negotiated.build
	}
	l.registry.add(connection)
	if l.config.OnConnect != nil {
		l.config.OnConnect(nodeID)
	}
	// Reading starts once the session is registered, so one that ends at once
	// has something to be released from.
	connection.read()
}

// DialServer connects to the server, proves this node's identity, and serves
// the action stream over the same connection until it closes.
//
// The server proves itself first, with a key from the node's local trust map, so one
// that cannot be authenticated by that cannot direct it.
func DialServer(ctx context.Context, network, address string, nodeID string,
	nodeKey ed25519.PrivateKey, dispatcher *Dispatcher, timeout time.Duration) error {
	return serveSession(ctx, SessionConfig{
		Network: network, Address: address, NodeID: nodeID, NodeKey: nodeKey,
		Dispatcher: dispatcher, HandshakeTimeout: timeout,
	})
}

func serveSession(ctx context.Context, config SessionConfig) error {
	timeout := config.HandshakeTimeout
	if timeout <= 0 {
		timeout = DefaultHandshakeTimeout
	}
	dispatcher := config.Dispatcher
	dialer := net.Dialer{Timeout: timeout}
	conn, err := dialer.DialContext(ctx, config.Network, config.Address)
	if err != nil {
		return fmt.Errorf("dial server: %w", err)
	}
	defer conn.Close()
	if err := configureSession(conn); err != nil {
		return err
	}

	negotiated, serverKeyID, err := connectToServer(conn, config.NodeID, config.NodeKey,
		ControllerTrust{Keys: dispatcher.Keys, Epochs: config.Epochs, Build: config.Build}, timeout)
	if err != nil {
		return err
	}
	stream, err := newSecureConn(conn, negotiated.sendKey, negotiated.receiveKey, negotiated.buffered)
	if err != nil {
		return err
	}
	// Serve blocks reading the connection and never sees the context, so the
	// connection is closed when the context ends. Without this a SIGTERM did
	// not stop the node until the server happened to close the socket.
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	if config.OnConnect != nil {
		config.OnConnect(serverKeyID)
	}
	if err := serve(ctx, dispatcher, stream, stream, negotiated.concurrent); err != nil && ctx.Err() == nil {
		return err
	}
	return nil
}

var (
	_ control.ReachabilityChecker = (*RegistryExecutor)(nil)
	_ control.ContextExecutor     = (*RegistryExecutor)(nil)
)

// RegistryExecutor issues capabilities to whichever enrolled node an action
// targets, so one server can drive several nodes.
type RegistryExecutor struct {
	Registry *Registry
	KeyID    string
	Key      ed25519.PrivateKey
	TTL      time.Duration
	Now      func() time.Time
	// NodeKeys verify the evidence enrolled nodes report. These are the same
	// public keys the server checks at enrollment, so no separate distribution is
	// needed for attestation.
	NodeKeys map[string]ed25519.PublicKey
	// RequireAttestation refuses evidence a node did not sign.
	RequireAttestation bool
	AttestationMaxAge  time.Duration
	// Files is where encrypted files for nodes are, see RemoteExecutor.
	Files *secretfile.Store
	// Epoch is that of this controller, see RemoteExecutor.
	Epoch string

	mu         sync.Mutex
	goalID     string
	proposalID string
	revision   uint64
	leaseID    string
	executors  map[string]*RemoteExecutor
}

// Fork returns an executor for one goal that is driven beside others. What an action
// was authorized by is bound to an executor, so two goals cannot share one.
func (e *RegistryExecutor) Fork() *RegistryExecutor {
	fork := NewRegistryExecutor(e.Registry, e.KeyID, e.Key)
	fork.TTL, fork.Now = e.TTL, e.Now
	fork.NodeKeys, fork.RequireAttestation = e.NodeKeys, e.RequireAttestation
	fork.AttestationMaxAge, fork.Files, fork.Epoch = e.AttestationMaxAge, e.Files, e.Epoch
	return fork
}

func NewRegistryExecutor(registry *Registry, keyID string, key ed25519.PrivateKey) *RegistryExecutor {
	return &RegistryExecutor{
		Registry: registry, KeyID: keyID, Key: key,
		TTL: DefaultEnvelopeTTL, Now: time.Now,
		executors: make(map[string]*RemoteExecutor),
	}
}

func (e *RegistryExecutor) Bind(goalID, proposalID string, revision uint64, leaseID string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.goalID, e.proposalID, e.revision, e.leaseID = goalID, proposalID, revision, leaseID
	for _, executor := range e.executors {
		executor.Bind(goalID, proposalID, revision, leaseID)
	}
}

// Reachable reports whether an action could be sent now, without sending it.
func (e *RegistryExecutor) Reachable(action control.Action) error {
	if action.Kind.ControlPlaneLocal() {
		return nil
	}
	if action.Node == "" {
		return fmt.Errorf("action %q does not name a node", action.ID)
	}
	if _, ok := e.Registry.Get(action.Node); !ok {
		return fmt.Errorf("node %q is not connected", action.Node)
	}
	return nil
}

func (e *RegistryExecutor) Execute(action control.Action) (control.Evidence, error) {
	return e.ExecuteContext(context.Background(), action)
}

// ExecuteContext is Execute for an action that is given up when the context ends, if
// it is one that can be.
func (e *RegistryExecutor) ExecuteContext(ctx context.Context, action control.Action) (control.Evidence, error) {
	// Settled here rather than by a node, and usually about one that has
	// stopped answering, so it must not depend on finding a session.
	if action.Kind.ControlPlaneLocal() {
		return control.LocalEvidence(action)
	}
	nodeID := action.Node
	if nodeID == "" {
		// The kernel requires every action on an allocation to name the node
		// holding it, so this is an action that reached here another way.
		return control.Evidence{}, fmt.Errorf("action %q does not name a node", action.ID)
	}
	executor, err := e.executorFor(nodeID)
	if err != nil {
		return control.Evidence{}, err
	}
	return executor.ExecuteContext(ctx, action)
}

// executorFor returns an executor bound to the node's current session.
//
// The registry is consulted on every call and a cached executor is reused only
// while it still speaks over the same connection. A reconnecting node replaces
// its session and the registry closes the old one; an executor cached by node
// id alone kept writing to that closed connection, so after any node restart
// every action to it failed until the control plane itself restarted.
func (e *RegistryExecutor) executorFor(nodeID string) (*RemoteExecutor, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	connection, ok := e.Registry.Get(nodeID)
	if !ok {
		delete(e.executors, nodeID)
		return nil, fmt.Errorf("node %q is not connected", nodeID)
	}
	if executor, ok := e.executors[nodeID]; ok && executor.Transport == Transport(connection) {
		return executor, nil
	}
	executor := NewRemoteExecutor(nodeID, e.KeyID, e.Key, connection)
	executor.TTL, executor.Now = e.TTL, e.Now
	executor.NodeKeys = e.NodeKeys
	executor.RequireAttestation = e.RequireAttestation
	executor.AttestationMaxAge = e.AttestationMaxAge
	executor.Files, executor.Epoch = e.Files, e.Epoch
	executor.Bind(e.goalID, e.proposalID, e.revision, e.leaseID)
	e.executors[nodeID] = executor
	return executor, nil
}
