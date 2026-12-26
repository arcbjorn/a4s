package node

import (
	"context"
	"crypto/ed25519"
	"fmt"
	"math/rand/v2"
	"net"
	"sync"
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
	// restartAnswerLimit covers a stop that takes all the time a goal may give it, and
	// the start after that.
	restartAnswerLimit = 4 * time.Minute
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
	case control.ActionRestartAllocation:
		return restartAnswerLimit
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

// withdrawable lists the actions that can be given up halfway and leave nothing that
// anybody would have to know about. The rest are waited for: a server that stopped
// waiting would not know whether a copy was started.
var withdrawable = map[control.ActionKind]bool{
	control.ActionPullImage:   true,
	control.ActionLookupImage: true,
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
	// build is what the node says it runs.
	build string

	conn   net.Conn
	stream net.Conn

	// concurrent says that the node answers requests as they are done and not one
	// after another, and that it takes back what is withdrawn.
	concurrent bool
	// turn admits one change at a time, and one request of any kind to a node that is not
	// concurrent. The node carries them out one after another in any case, and only here
	// can the wait be kept out of the time an answer may take.
	turn chan struct{}
	// writing keeps the messages apart.
	writing sync.Mutex
	// waiting holds who waits for the answer to each envelope, and nobody for one
	// that was withdrawn and may be answered still.
	waitingMu sync.Mutex
	waiting   map[string]chan DispatchResponse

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
		waiting: make(map[string]chan DispatchResponse), ended: make(chan struct{}),
		turn:   make(chan struct{}, 1),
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
		c.waitingMu.Lock()
		waiter, asked := c.waiting[response.EnvelopeID]
		delete(c.waiting, response.EnvelopeID)
		c.waitingMu.Unlock()
		// The two sides no longer agree on what was asked, and nothing that
		// follows can be trusted to be about what it says.
		if !asked {
			c.end(fmt.Errorf("node answered envelope %q, which nobody waits for", response.EnvelopeID))
			return
		}
		if waiter != nil {
			// There is room for the one answer that comes.
			waiter <- response
		}
	}
}

// await registers a request before it leaves.
func (c *NodeConnection) await(envelope string) (<-chan DispatchResponse, error) {
	c.waitingMu.Lock()
	defer c.waitingMu.Unlock()
	if _, taken := c.waiting[envelope]; taken {
		return nil, fmt.Errorf("envelope %q was sent already", envelope)
	}
	answer := make(chan DispatchResponse, 1)
	c.waiting[envelope] = answer
	return answer, nil
}

// withdraw tells the node to give a request up, and stops waiting for it. An answer
// that is on its way already is dropped.
func (c *NodeConnection) withdraw(envelope string) {
	c.waitingMu.Lock()
	if _, open := c.waiting[envelope]; open {
		c.waiting[envelope] = nil
	}
	c.waitingMu.Unlock()
	frame, err := encodeFrame(sessionRequest{Withdraw: envelope})
	if err == nil {
		err = c.write(frame)
	}
	if err != nil {
		c.end(fmt.Errorf("withdraw action: %w", err))
	}
}

func (c *NodeConnection) write(frame []byte) error {
	c.writing.Lock()
	defer c.writing.Unlock()
	if err := c.conn.SetWriteDeadline(time.Now().Add(sendLimit)); err != nil {
		return fmt.Errorf("bound write: %w", err)
	}
	return sendFrame(c.stream, frame)
}

// Send issues one signed action and waits for its result.
func (c *NodeConnection) Send(signed SignedAction) (DispatchResponse, error) {
	return c.Issue(context.Background(), signed.Envelope().Action, func(control.Action) (SignedAction, error) { return signed, nil })
}

// beside reports whether a node carries an action out while it is at another one.
func beside(kind control.ActionKind) bool {
	return apart[kind] || kind == control.ActionProbeReadiness || kind == control.ActionLookupImage
}

// Issue sends an action once its turn has come and waits for the result. It may be given
// up before it is sent, and while it is under way if it is one that can be.
//
// It is signed only when it leaves. An envelope is valid for a minute, and the action
// before it on this node may take longer than that.
//
// Images and measurements go over the same connection meanwhile, so an image that takes an
// hour keeps nothing else from this node. What cannot be withdrawn is waited for whatever
// the context says, and a node that does not answer it in time loses its session: it may be
// stuck, and re-enrolls over a new connection if it is not.
func (c *NodeConnection) Issue(ctx context.Context, action control.Action,
	sign func(control.Action) (SignedAction, error)) (DispatchResponse, error) {

	if !c.concurrent {
		var err error
		if action, err = forOldNode(c.NodeID, action); err != nil {
			return DispatchResponse{}, &control.NotSent{Reason: err}
		}
	}
	limit := c.limits(action.Kind)
	if !c.concurrent || !beside(action.Kind) {
		// Whoever waits here may keep the other goals from deciding anything, see
		// control/turn.go, so that ends as well.
		patience := time.NewTimer(limit)
		defer patience.Stop()
		select {
		case c.turn <- struct{}{}:
			defer func() { <-c.turn }()
		case <-patience.C:
			return DispatchResponse{}, &control.NotSent{Reason: fmt.Errorf("node %q is busy with another action, so %s was not sent", c.NodeID, action.Kind)}
		case <-c.ended:
			return DispatchResponse{}, &control.NotSent{Reason: c.endedError()}
		case <-ctx.Done():
			return DispatchResponse{}, &control.NotSent{Reason: fmt.Errorf("gave %s up before it was sent: %w", action.Kind, context.Cause(ctx))}
		}
	}
	select {
	case <-c.ended:
		return DispatchResponse{}, &control.NotSent{Reason: c.endedError()}
	default:
	}

	signed, err := sign(action)
	if err != nil {
		return DispatchResponse{}, err
	}
	frame, err := encodeFrame(sessionRequest{SignedAction: signed})
	if err != nil {
		// Nothing was sent, so the session is still in step.
		return DispatchResponse{}, fmt.Errorf("write signed action: %w", err)
	}
	envelope := signed.Envelope()
	mayWithdraw := c.concurrent && withdrawable[action.Kind]
	var givenUp <-chan struct{}
	if mayWithdraw {
		givenUp = ctx.Done()
	}
	answer, err := c.await(envelope.ID)
	if err != nil {
		return DispatchResponse{}, err
	}
	if err := c.write(frame); err != nil {
		c.end(fmt.Errorf("write signed action: %w", err))
		return DispatchResponse{}, c.endedError()
	}

	timer := time.NewTimer(limit)
	defer timer.Stop()
	select {
	case response := <-answer:
		return response, nil
	case <-givenUp:
		c.withdraw(envelope.ID)
		return DispatchResponse{}, fmt.Errorf("gave %s up: %w", action.Kind, context.Cause(ctx))
	case <-c.ended:
		return DispatchResponse{}, c.endedError()
	case <-timer.C:
		if mayWithdraw {
			c.withdraw(envelope.ID)
			return DispatchResponse{}, fmt.Errorf("no answer to %s within %s", action.Kind, limit)
		}
		c.end(fmt.Errorf("no answer to %s within %s", action.Kind, limit))
		return DispatchResponse{}, c.endedError()
	}
}

// forOldNode leaves out of an action what a node of the version before cannot read, or says
// that it has to be upgraded for it. A node refuses a message with a field that it does not
// know, so without this a server could do nothing on its nodes until all of them are new.
//
// A copy that such a node makes has no uid, like all copies from before there was one, and
// is taken for the one that is meant.
func forOldNode(nodeID string, action control.Action) (control.Action, error) {
	probe := action.Probe
	if action.Kind == control.ActionRestartAllocation || action.Kind == control.ActionStartInit || action.Group != nil ||
		probe != nil && (probe.Init != nil || probe.TimeoutSeconds != 0 || probe.Failures != 0 || probe.Successes != 0) {
		return action, fmt.Errorf("node %q runs an older version of a4s, which has no %s like this; upgrade it", nodeID, action.Kind)
	}
	action.UID = ""
	return action, nil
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
	// Epochs remembers the latest controller served, see ControllerTrust.
	Epochs *ControllerEpochs
	// Build is what this node says it runs.
	Build string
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
