package node

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/arcbjorn/a4s/control"
	"github.com/arcbjorn/a4s/internal/secretfile"
)

// DefaultEnvelopeTTL is how long an issued envelope remains valid. It is short
// so a captured envelope has little replay value, and it is well under the
// five-minute ceiling the node enforces.
const DefaultEnvelopeTTL = 60 * time.Second

// DefaultAttestationMaxAge bounds how long a node's signed observation may
// travel. It is more generous than the envelope TTL because evidence is produced
// after the work completes and may wait for a reconnect, but still short enough
// that a captured attestation stops being useful quickly.
const DefaultAttestationMaxAge = 5 * time.Minute

// Transport carries signed actions to a node and returns its responses. It is
// deliberately a byte-stream contract so the same executor works over a pipe, a
// subprocess, or a network connection over the tailnet.
type Transport interface {
	Send(SignedAction) (DispatchResponse, error)
	Close() error
}

// Issuer is a transport on which an action may have to wait before it is sent, and can be
// given up. It has the action signed when its turn has come, as the node can read it.
type Issuer interface {
	Issue(ctx context.Context, action control.Action, sign func(control.Action) (SignedAction, error)) (DispatchResponse, error)
}

// envelopes numbers every envelope this process issues. A session tells the answers to
// several requests apart by their envelope, so no two may have the same id, whichever
// executors they come from.
var envelopes atomic.Uint64

// RemoteExecutor implements control.Executor by issuing signed envelopes to a
// node and returning the evidence the node reports.
//
// This is the seam that separates the control plane from the data plane: the
// kernel authorizes, the executor issues a narrow signed capability, and the
// node performs the mutation. The server never touches containerd itself.
type RemoteExecutor struct {
	NodeID     string
	KeyID      string
	PrivateKey ed25519.PrivateKey
	Transport  Transport
	TTL        time.Duration
	Now        func() time.Time
	// GoalID and ProposalID identify the authorization this action belongs to.
	// They are set by the caller before dispatching a proposal's actions.
	GoalID     string
	ProposalID string
	Revision   uint64
	LeaseID    string
	// NodeKeys are the enrolled node public keys used to verify returned
	// evidence. Without them the executor cannot check an attestation.
	NodeKeys map[string]ed25519.PublicKey
	// RequireAttestation refuses evidence that carries no verifiable node
	// signature. Leave it off only for a fleet mid-upgrade; a control plane that
	// accepts unattested evidence is trusting the transport for the one thing the
	// transport cannot establish.
	RequireAttestation bool
	// AttestationMaxAge bounds how long a signed observation may travel before it
	// is refused, which stops a captured attestation being replayed later.
	AttestationMaxAge time.Duration
	// Files holds the encrypted files that nodes are sent with the action that names
	// them. Nil sends none.
	Files *secretfile.Store
	// Epoch is that of this controller. It may be empty.
	Epoch string

	mu sync.Mutex
}

func NewRemoteExecutor(nodeID, keyID string, key ed25519.PrivateKey, transport Transport) *RemoteExecutor {
	return &RemoteExecutor{
		NodeID: nodeID, KeyID: keyID, PrivateKey: key,
		Transport: transport, TTL: DefaultEnvelopeTTL, Now: time.Now,
	}
}

// Bind records which authorization the following actions belong to. The kernel
// approves a whole proposal, so every envelope it produces carries that
// proposal's identity and the revision it was authorized against.
func (e *RemoteExecutor) Bind(goalID, proposalID string, revision uint64, leaseID string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.GoalID, e.ProposalID, e.Revision, e.LeaseID = goalID, proposalID, revision, leaseID
}

func (e *RemoteExecutor) Execute(action control.Action) (control.Evidence, error) {
	return e.ExecuteContext(context.Background(), action)
}

// ExecuteContext carries out an action under the authorization that Bind recorded.
func (e *RemoteExecutor) ExecuteContext(ctx context.Context, action control.Action) (control.Evidence, error) {
	e.mu.Lock()
	by := authorization{e.GoalID, e.ProposalID, e.Revision, e.LeaseID}
	e.mu.Unlock()
	return e.execute(ctx, by, action)
}

// authorization is what an action is carried out on behalf of.
type authorization struct {
	goalID, proposalID string
	revision           uint64
	leaseID            string
}

func (e *RemoteExecutor) execute(ctx context.Context, by authorization, action control.Action) (control.Evidence, error) {
	goalID, proposalID, revision, leaseID := by.goalID, by.proposalID, by.revision, by.leaseID
	if e.Transport == nil {
		return control.Evidence{}, fmt.Errorf("remote executor has no transport")
	}
	if goalID == "" || proposalID == "" {
		return control.Evidence{}, fmt.Errorf("remote executor was not bound to an authorized proposal")
	}
	// A control-plane-local action never reaches a node. Taking an unresponsive
	// node out of service must not require that node's cooperation, and asking
	// it to attest to a scheduling decision it cannot observe would be asking
	// for a signature on something it does not know.
	if action.Kind.ControlPlaneLocal() {
		return control.LocalEvidence(action)
	}

	ttl := e.TTL
	if ttl <= 0 {
		ttl = DefaultEnvelopeTTL
	}
	if leaseID == "" {
		leaseID = proposalID
	}
	sign := func(action control.Action) (SignedAction, error) {
		now := e.now()
		signed, err := Sign(ActionEnvelope{
			Version: EnvelopeVersion,
			// The envelope ID is unique per issuance; the idempotency key is not.
			ID:     fmt.Sprintf("%s-%d", proposalID, envelopes.Add(1)),
			NodeID: e.NodeID, GoalID: goalID, ProposalID: proposalID,
			WorldRevision: revision, LeaseID: leaseID,
			// The idempotency key is derived from the authorization, not the
			// attempt, so a retried action is recognized as the same work. The goal
			// is part of it: proposals are numbered by revision, and two goals that
			// are driven side by side make theirs at the same one. So is the epoch: a
			// controller restored from a backup counts revisions that were used before.
			IdempotencyKey: e.workKey(goalID, proposalID, action.ID),
			IssuedAt:       now, ExpiresAt: now.Add(ttl),
			Action: action,
		}, e.KeyID, e.PrivateKey)
		if err != nil {
			return SignedAction{}, fmt.Errorf("sign action %q: %w", action.ID, err)
		}
		if signed.File, err = e.fileFor(action); err != nil {
			return SignedAction{}, fmt.Errorf("secret file for action %q: %w", action.ID, err)
		}
		return signed, nil
	}
	var response DispatchResponse
	var err error
	if transport, ok := e.Transport.(Issuer); ok {
		response, err = transport.Issue(ctx, action, sign)
	} else {
		var signed SignedAction
		if signed, err = sign(action); err != nil {
			return control.Evidence{}, err
		}
		response, err = e.Transport.Send(signed)
	}
	if err != nil {
		return control.Evidence{}, fmt.Errorf("dispatch action %q: %w", action.ID, err)
	}
	if response.Error != "" {
		return control.Evidence{}, fmt.Errorf("node rejected action %q: %s", action.ID, response.Error)
	}
	if response.Result == nil {
		return control.Evidence{}, fmt.Errorf("node returned no result for action %q", action.ID)
	}
	return e.trustedEvidence(*response.Result, action)
}

func (e *RemoteExecutor) workKey(parts ...string) string {
	if e.Epoch != "" {
		parts = append([]string{e.Epoch}, parts...)
	}
	return strings.Join(parts, "/")
}

// fileFor returns the encrypted file an action names. The node may have one that is
// missing here, and says so if it does not.
func (e *RemoteExecutor) fileFor(action control.Action) ([]byte, error) {
	version := action.SecretFile()
	if e.Files == nil || version == "" {
		return nil, nil
	}
	file, err := e.Files.Get(version)
	if errors.Is(err, secretfile.ErrMissing) {
		return nil, nil
	}
	return file, err
}

// trustedEvidence returns the evidence only if it is attributable to the node
// that was supposed to produce it.
//
// This is the point where a node's claim becomes the control plane's belief.
// Without the attestation check, the transport's authentication is all that
// stands behind every readiness, spend, and ownership fact — which means a
// compromised node, or anything that got hold of a session, could move the world
// by asserting whatever it liked.
func (e *RemoteExecutor) trustedEvidence(result DispatchResult,
	action control.Action) (control.Evidence, error) {

	if len(e.NodeKeys) == 0 {
		if e.RequireAttestation {
			return control.Evidence{}, fmt.Errorf(
				"attestation is required but no enrolled node keys are configured")
		}
		return result.Evidence, nil
	}
	if result.Attested == nil {
		if e.RequireAttestation {
			return control.Evidence{}, fmt.Errorf(
				"node %q returned unattested evidence for action %q", e.NodeID, action.ID)
		}
		return result.Evidence, nil
	}
	evidence, err := control.VerifyEvidence(*result.Attested, e.NodeKeys, e.now(), e.attestationMaxAge())
	if err != nil {
		return control.Evidence{}, fmt.Errorf("evidence for action %q: %w", action.ID, err)
	}
	// The attestation must come from the node this executor addressed, or a
	// different enrolled node could answer for work it never performed.
	if result.Attested.NodeID != e.NodeID {
		return control.Evidence{}, fmt.Errorf(
			"evidence for action %q is attested by %q, expected %q",
			action.ID, result.Attested.NodeID, e.NodeID)
	}
	return evidence, nil
}

func (e *RemoteExecutor) attestationMaxAge() time.Duration {
	if e.AttestationMaxAge > 0 {
		return e.AttestationMaxAge
	}
	return DefaultAttestationMaxAge
}

func (e *RemoteExecutor) Close() error {
	if e.Transport == nil {
		return nil
	}
	return e.Transport.Close()
}

func (e *RemoteExecutor) now() time.Time {
	if e.Now == nil {
		return time.Now().UTC()
	}
	return e.Now().UTC()
}

// Encrypted records can be split or coalesced. Bound the JSON message
// independently on both sides, including the plaintext stream harness.
const maxSessionBytes = 4 << 20

func sessionFrames(reader io.Reader) *bufio.Scanner {
	frames := bufio.NewScanner(reader)
	// Allow a full payload followed by CRLF. ScanLines removes the delimiter.
	frames.Buffer(nil, maxSessionBytes+2)
	return frames
}

func readFrame(frames *bufio.Scanner, value any) error {
	if !frames.Scan() {
		if err := frames.Err(); err != nil {
			return err
		}
		return io.EOF
	}
	frame := frames.Bytes()
	if len(frame) > maxSessionBytes {
		return fmt.Errorf("session message exceeds %d bytes", maxSessionBytes)
	}
	decoder := json.NewDecoder(bytes.NewReader(frame))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(value); err != nil {
		return fmt.Errorf("decode JSON frame: %w", err)
	}
	if err := decoder.Decode(new(json.RawMessage)); err != io.EOF {
		return fmt.Errorf("trailing content in session frame")
	}
	return nil
}

func writeFrame(writer io.Writer, value any) error {
	frame, err := encodeFrame(value)
	if err != nil {
		return err
	}
	return sendFrame(writer, frame)
}

// encodeFrame renders one message. A failure here has sent nothing, which is
// what separates a message that cannot be sent from a connection that broke.
func encodeFrame(value any) ([]byte, error) {
	payload, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	if len(payload) > maxSessionBytes {
		return nil, fmt.Errorf("session message exceeds %d bytes", maxSessionBytes)
	}
	return append(payload, '\n'), nil
}

func sendFrame(writer io.Writer, frame []byte) error {
	n, err := writer.Write(frame)
	if err != nil {
		return err
	}
	if n != len(frame) {
		return io.ErrShortWrite
	}
	if flusher, ok := writer.(interface{ Flush() error }); ok {
		return flusher.Flush()
	}
	return nil
}

// StreamTransport speaks the node's newline-delimited JSON protocol over any
// reader/writer pair. The same framing works across a pipe to a subprocess and
// a connection over the tailnet, so the transport can change without the
// control plane noticing.
type StreamTransport struct {
	mu     sync.Mutex
	writer io.Writer
	frames *bufio.Scanner
	closer io.Closer
}

func NewStreamTransport(writer io.Writer, reader io.Reader, closer io.Closer) *StreamTransport {
	return &StreamTransport{writer: writer, frames: sessionFrames(reader), closer: closer}
}

func (t *StreamTransport) Send(signed SignedAction) (DispatchResponse, error) {
	// Serialize request/response pairs: the protocol is a synchronous stream,
	// so concurrent senders would interleave and mismatch replies.
	t.mu.Lock()
	defer t.mu.Unlock()
	if err := writeFrame(t.writer, signed); err != nil {
		return DispatchResponse{}, fmt.Errorf("write signed action: %w", err)
	}
	var response DispatchResponse
	if err := readFrame(t.frames, &response); err != nil {
		return DispatchResponse{}, fmt.Errorf("read dispatch response: %w", err)
	}
	return response, nil
}

func (t *StreamTransport) Close() error {
	if t.closer == nil {
		return nil
	}
	return t.closer.Close()
}

// sessionRequest is one message from the server: an action, or the envelope of one
// that it no longer wants. Taking an action back needs no signature of its own, because
// it can only undo what came over the same authenticated connection.
type sessionRequest struct {
	SignedAction
	Withdraw string `json:"withdraw,omitempty"`
}

// maxConcurrentActions bounds what one session has under way. A server that sends more
// waits for its turn.
const maxConcurrentActions = 32

// Serve reads signed actions from a stream and writes one response per message, in
// order. It is the node side of the same protocol and never terminates because of a
// rejected or failed action.
func Serve(ctx context.Context, dispatcher *Dispatcher, reader io.Reader, writer io.Writer) error {
	return serve(ctx, dispatcher, reader, writer, false)
}

// serve is Serve for a peer that can also take several answers in any order.
//
// When the stream ends, what can be given up is, and the rest is finished: a copy that
// is half started helps nobody, and the ledger has the answer for whoever asks again.
func serve(ctx context.Context, dispatcher *Dispatcher, reader io.Reader, writer io.Writer, concurrent bool) error {
	frames := sessionFrames(reader)
	var (
		writing sync.Mutex
		work    sync.WaitGroup
		mu      sync.Mutex
		running = make(map[string]context.CancelFunc)
		slots   = make(chan struct{}, maxConcurrentActions)
	)
	defer work.Wait()
	defer func() {
		mu.Lock()
		defer mu.Unlock()
		for _, giveUp := range running {
			giveUp()
		}
	}()
	answer := func(ctx context.Context, signed SignedAction, envelope ActionEnvelope) error {
		response := DispatchResponse{EnvelopeID: envelope.ID}
		result, err := dispatcher.Dispatch(ctx, signed)
		if err != nil {
			response.Error = err.Error()
		} else {
			response.Result = &result
		}
		writing.Lock()
		defer writing.Unlock()
		if err := writeFrame(writer, response); err != nil {
			return fmt.Errorf("encode dispatch response: %w", err)
		}
		return nil
	}
	for {
		var request sessionRequest
		if err := readFrame(frames, &request); err != nil {
			if err == io.EOF {
				return nil
			}
			// A malformed frame desynchronizes the stream; the reader cannot
			// know where the next envelope begins.
			return fmt.Errorf("decode signed action: %w", err)
		}
		if request.Withdraw != "" {
			mu.Lock()
			if giveUp := running[request.Withdraw]; giveUp != nil {
				giveUp()
			}
			mu.Unlock()
			continue
		}
		envelope := request.Envelope()
		if !concurrent {
			if err := answer(ctx, request.SignedAction, envelope); err != nil {
				return err
			}
			continue
		}
		actionCtx, done := ctx, context.CancelFunc(func() {})
		if withdrawable[envelope.Action.Kind] {
			actionCtx, done = context.WithCancel(ctx)
			mu.Lock()
			running[envelope.ID] = done
			mu.Unlock()
		}
		slots <- struct{}{}
		work.Go(func() {
			defer func() {
				done()
				mu.Lock()
				delete(running, envelope.ID)
				mu.Unlock()
				<-slots
			}()
			// A connection that takes no answers is about to end for the reader too.
			_ = answer(actionCtx, request.SignedAction, envelope)
		})
	}
}
