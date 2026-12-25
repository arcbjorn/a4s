package node

import (
	"context"
	"crypto/ed25519"
	"fmt"
	"math/rand/v2"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/arcbjorn/a4s/control"
)

// How long the server waits for a node to answer.
//
// These bound a node that is reachable but stuck. A host that has gone away is
// noticed much sooner by the transport itself; see configureSession. The limits
// are generous because expiring one ends the session: a late answer would
// otherwise be read as the reply to the next action.
const (
	probeAnswerLimit = 30 * time.Second
	quickAnswerLimit = 2 * time.Minute
	// bulkAnswerLimit covers work whose duration depends on how much data there
	// is to move. It outlasts the node's own limit on a database backup, so the
	// node's account of a slow one arrives instead of a closed session.
	bulkAnswerLimit = DefaultPostgresBackupTimeout + 5*time.Minute
	// sendLimit bounds handing one request to the transport.
	sendLimit = 30 * time.Second
)

// deadPeerLimit is how long an unanswering host is tolerated before the
// transport gives up on it.
const deadPeerLimit = 30 * time.Second

func answerLimit(kind control.ActionKind) time.Duration {
	switch kind {
	case control.ActionProbeReadiness, control.ActionLookupImage:
		return probeAnswerLimit
	case control.ActionPullImage, control.ActionCollectImages,
		control.ActionSnapshotVolume, control.ActionRestoreSnapshot,
		control.ActionBackupSnapshot, control.ActionVerifyBackup,
		control.ActionTransferVolume, control.ActionPruneSnapshots,
		control.ActionDatabaseBackup:
		return bulkAnswerLimit
	default:
		return quickAnswerLimit
	}
}

// configureSession makes a connection notice that its peer's host is gone.
//
// A process that exits closes its socket, but a host that loses power or its
// network says nothing, and a read on that connection would otherwise wait
// indefinitely. Keepalive covers a connection with nothing in flight, and
// setUnackedLimit covers one with a request the peer never acknowledged.
func configureSession(conn net.Conn) error {
	tcp, ok := conn.(*net.TCPConn)
	if !ok {
		return nil
	}
	if err := tcp.SetKeepAliveConfig(net.KeepAliveConfig{
		Enable: true, Idle: 15 * time.Second, Interval: 5 * time.Second, Count: 3,
	}); err != nil {
		return fmt.Errorf("enable keepalive: %w", err)
	}
	return setUnackedLimit(tcp, deadPeerLimit)
}

// NodeConnection is an enrolled node's live session. The server holds one per
// connected node and issues capabilities through it.
//
// One goroutine reads the connection for as long as it lives, so a node that
// goes away is noticed when it happens rather than when the next action fails.
type NodeConnection struct {
	NodeID string
	// session is given by the registry; see Registry.Sessions.
	session uint64

	conn   net.Conn
	stream net.Conn

	// exchange admits one request at a time: the protocol is a synchronous
	// stream, so concurrent requests would mismatch their replies.
	exchange sync.Mutex
	awaiting atomic.Bool
	replies  chan DispatchResponse

	once   sync.Once
	ended  chan struct{}
	cause  error
	onEnd  func(*NodeConnection, error)
	limits func(control.ActionKind) time.Duration
}

func newNodeConnection(nodeID string, conn, stream net.Conn,
	onEnd func(*NodeConnection, error)) *NodeConnection {

	return &NodeConnection{
		NodeID: nodeID, conn: conn, stream: stream, onEnd: onEnd,
		replies: make(chan DispatchResponse), ended: make(chan struct{}),
		limits: answerLimit,
	}
}

// read delivers replies until the connection ends.
func (c *NodeConnection) read() {
	frames := sessionFrames(c.stream)
	for {
		var response DispatchResponse
		if err := readFrame(frames, &response); err != nil {
			c.end(fmt.Errorf("read from node: %w", err))
			return
		}
		// A reply nobody asked for would be taken as the answer to whatever is
		// sent next.
		if !c.awaiting.Load() {
			c.end(fmt.Errorf("node sent a response to no request"))
			return
		}
		select {
		case c.replies <- response:
		case <-c.ended:
			return
		}
	}
}

// Send issues one signed action and waits for its result.
//
// Any failure after the request has started to leave ends the session. The two
// sides may no longer agree on which reply belongs to which request, and the
// node re-enrolls over a new connection.
func (c *NodeConnection) Send(signed SignedAction) (DispatchResponse, error) {
	c.exchange.Lock()
	defer c.exchange.Unlock()
	select {
	case <-c.ended:
		return DispatchResponse{}, c.endedError()
	default:
	}

	frame, err := encodeFrame(signed)
	if err != nil {
		// Nothing was sent, so the session is still in step.
		return DispatchResponse{}, fmt.Errorf("write signed action: %w", err)
	}
	envelope := signed.Envelope()
	limit := c.limits(envelope.Action.Kind)

	c.awaiting.Store(true)
	defer c.awaiting.Store(false)
	if err := c.conn.SetWriteDeadline(time.Now().Add(sendLimit)); err != nil {
		c.end(fmt.Errorf("bound write: %w", err))
		return DispatchResponse{}, c.endedError()
	}
	if err := sendFrame(c.stream, frame); err != nil {
		c.end(fmt.Errorf("write signed action: %w", err))
		return DispatchResponse{}, c.endedError()
	}

	timer := time.NewTimer(limit)
	defer timer.Stop()
	select {
	case response := <-c.replies:
		if response.EnvelopeID != envelope.ID {
			c.end(fmt.Errorf("node answered envelope %q, not %q", response.EnvelopeID, envelope.ID))
			return DispatchResponse{}, c.endedError()
		}
		return response, nil
	case <-c.ended:
		return DispatchResponse{}, c.endedError()
	case <-timer.C:
		c.end(fmt.Errorf("no answer to %s within %s", envelope.Action.Kind, limit))
		return DispatchResponse{}, c.endedError()
	}
}

func (c *NodeConnection) endedError() error {
	<-c.ended
	return fmt.Errorf("session with node %q ended: %w", c.NodeID, c.cause)
}

// end closes the connection once, recording why.
func (c *NodeConnection) end(cause error) {
	c.once.Do(func() {
		c.cause = cause
		close(c.ended)
		_ = c.conn.Close()
		if c.onEnd != nil {
			c.onEnd(c, cause)
		}
	})
}

// Close ends the session from the server's side.
func (c *NodeConnection) Close() error {
	c.end(errSessionClosed)
	return nil
}

var errSessionClosed = fmt.Errorf("closed by the server")

// Reconnect delays. The ceiling stays well inside control.NodeFailureGrace, so
// a node that is waiting out its longest delay is back before the control plane
// decides the machine has failed.
const (
	DefaultReconnectMin = time.Second
	DefaultReconnectMax = 30 * time.Second
)

// SessionConfig describes how a node stays connected to its server.
type SessionConfig struct {
	Network string
	Address string
	NodeID  string
	NodeKey ed25519.PrivateKey
	// Dispatcher outlives any one connection, so the idempotency ledger and
	// lease records span a reconnect.
	Dispatcher       *Dispatcher
	HandshakeTimeout time.Duration
	// ReconnectMin and ReconnectMax bound the delay between attempts.
	ReconnectMin time.Duration
	ReconnectMax time.Duration
	// OnConnect reports a completed enrollment, and OnDisconnect why a session
	// or an attempt ended and how long until the next one. Both are optional.
	OnConnect    func(serverKeyID string)
	OnDisconnect func(err error, retryIn time.Duration)
}

// MaintainSession keeps a node connected until the context ends.
//
// Losing the server is an ordinary event for a node: it restarts for an
// upgrade, or the network between them drops. Returning then would end the
// daemon, and with it the supervisor that keeps workloads running precisely
// while the server is away.
//
// A refused enrollment is retried as well. The refusal is fixed on the server,
// and a node that gave up would need a person to visit it afterwards.
func MaintainSession(ctx context.Context, config SessionConfig) error {
	if config.Dispatcher == nil {
		return fmt.Errorf("a node session requires a dispatcher")
	}
	if len(config.NodeKey) != ed25519.PrivateKeySize {
		// Retrying cannot repair a key this process was started with.
		return fmt.Errorf("node identity key is invalid")
	}
	shortest, longest := config.ReconnectMin, config.ReconnectMax
	if shortest <= 0 {
		shortest = DefaultReconnectMin
	}
	if longest < shortest {
		longest = max(shortest, DefaultReconnectMax)
	}

	delay := shortest
	for {
		started := time.Now()
		err := serveSession(ctx, config)
		if ctx.Err() != nil {
			return nil
		}
		// Only a session that held resets the delay. One that is accepted and
		// dropped at once would otherwise be retried at the fastest rate forever.
		if time.Since(started) > longest {
			delay = shortest
		}
		// Jittered, so a fleet cut off at the same moment does not return at the
		// same moment.
		wait := delay/2 + rand.N(delay/2+1)
		if config.OnDisconnect != nil {
			config.OnDisconnect(err, wait)
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil
		case <-timer.C:
		}
		delay = min(delay*2, longest)
	}
}
