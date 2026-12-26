package node

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"time"

	"github.com/arcbjorn/a4s/control"
)

// HandshakeVersion is the enrollment protocol version. It is independent of
// both the goal API version and the action envelope version.
//
// In version 2 the server proves that it holds the signing key it names, before
// the node says anything about itself, the session is always encrypted, and it
// says which controller this is, see ControllerIdentity.Epoch. A session of
// version 2 also carries several requests at a time and can withdraw one.
const HandshakeVersion = 2

// unprovenHandshake is the version before that. A server still takes it, so that
// it can be upgraded before its nodes. A node never offers it: whoever sits on the
// path could otherwise ask for the old version and be believed without a key.
const unprovenHandshake = 1

// DefaultHandshakeTimeout bounds how long a peer may take to complete
// enrollment, so a stalled or hostile connection cannot hold resources.
const DefaultHandshakeTimeout = 10 * time.Second

// challengeSize is the nonce length. Thirty-two random bytes make replaying a
// previously observed proof computationally hopeless.
const challengeSize = 32

// maxHandshakeBytes bounds everything one side reads during a handshake. The
// messages are a few hundred bytes; the server reads the hello before any
// authentication, so without a bound an unenrolled peer could make it buffer
// arbitrarily large JSON for the length of the handshake deadline.
const maxHandshakeBytes = 16 << 10

// Hello is the node's opening claim. It is only a claim: the server does not
// act on it until the node proves possession of the matching private key.
type Hello struct {
	Version int    `json:"version"`
	NodeID  string `json:"node_id"`
	// EphemeralKey is the node's X25519 public share for this session. It is
	// ephemeral so a later compromise of the identity key cannot decrypt a
	// recorded session.
	EphemeralKey string `json:"ephemeral_key,omitempty"`
}

// Challenge is the server's random nonce. Binding the proof to a fresh nonce is
// what makes the handshake resistant to replay: a captured proof authenticates
// only the one connection it was produced for.
type Challenge struct {
	Version   int    `json:"version"`
	Nonce     string `json:"nonce"`
	ServerKey string `json:"server_key_id"`
	// EphemeralKey is the server's X25519 public share for this session.
	EphemeralKey string `json:"ephemeral_key,omitempty"`
	// Epoch says which controller this is, and Signature proves both that and the
	// key above. It covers the node's own ephemeral share, which is new for every
	// connection, so an answer recorded from another one proves nothing.
	Epoch     string `json:"epoch,omitempty"`
	Signature string `json:"signature,omitempty"`
}

// Proof is the node's signature over the challenge, demonstrating it holds the
// private key for the identity it claimed.
type Proof struct {
	Version   int    `json:"version"`
	NodeID    string `json:"node_id"`
	Signature string `json:"signature"`
	// SupersededBy is set by a node that has served a later controller. It is
	// covered by the signature: the word of one enrolled node is enough to make a
	// controller stand down, so it has to be that node's word.
	SupersededBy string `json:"superseded_by,omitempty"`
	// Build is the version of a4s that the node runs, for whoever wants to know.
	Build string `json:"build,omitempty"`
}

// Enrolled is the server's acceptance, naming the key the node should trust for
// action envelopes.
type Enrolled struct {
	Version     int    `json:"version"`
	Accepted    bool   `json:"accepted"`
	Reason      string `json:"reason,omitempty"`
	ServerKeyID string `json:"server_key_id,omitempty"`
}

// challengePayload is the exact byte sequence a node of version 1 signs over. Building it
// from typed fields rather than concatenating strings keeps a node ID that
// contains delimiters from shifting the boundary between fields.
//
// The ephemeral public keys are part of the signed payload, which is what makes
// the key agreement authenticated. Signing only the nonce would let an attacker
// in the middle substitute their own shares, agree separate keys with each side,
// and read everything while both ends believed the channel was private.
func challengePayload(nodeID string, nonce []byte, nodeEphemeral, serverEphemeral []byte) ([]byte, error) {
	return json.Marshal(struct {
		Version         int    `json:"version"`
		NodeID          string `json:"node_id"`
		Nonce           []byte `json:"nonce"`
		NodeEphemeral   []byte `json:"node_ephemeral,omitempty"`
		ServerEphemeral []byte `json:"server_ephemeral,omitempty"`
	}{
		Version: unprovenHandshake, NodeID: nodeID, Nonce: nonce,
		NodeEphemeral: nodeEphemeral, ServerEphemeral: serverEphemeral,
	})
}

// ControllerIdentity is what a server proves to a node.
type ControllerIdentity struct {
	KeyID string
	Key   ed25519.PrivateKey
	// Epoch changes when control is taken over, by a restored backup or by a promoted
	// standby, see control.NextEpoch. A node that has served one never goes back to
	// an earlier one, so the machine that was replaced cannot go on where it had
	// stopped.
	Epoch string
}

// ControllerTrust is what a node judges a server by.
type ControllerTrust struct {
	// Keys are the signing keys this node takes actions from, by key id.
	Keys map[string]ed25519.PublicKey
	// Epochs remembers the latest controller this node has served. Nil remembers
	// nothing, which leaves a replaced controller able to come back.
	Epochs *ControllerEpochs
	// Build is what the node says it runs.
	Build string
}

// maxBuildName bounds that.
const maxBuildName = 128

// SupersededError says that a node has served a later controller than this one.
type SupersededError struct {
	NodeID string
	// Epoch is that of the later controller, and Own that of this one.
	Epoch, Own string
}

func (e *SupersededError) Error() string {
	return fmt.Sprintf("node %q has served controller epoch %q, and this one is epoch %q: control was taken over",
		e.NodeID, e.Epoch, e.Own)
}

// statement is what one side of a version 2 handshake signs. The purpose keeps a
// signature made by one side from standing for the other's.
type statement struct {
	Purpose         string `json:"purpose"`
	NodeID          string `json:"node_id"`
	Nonce           []byte `json:"nonce"`
	NodeEphemeral   []byte `json:"node_ephemeral"`
	ServerEphemeral []byte `json:"server_ephemeral"`
	ServerKeyID     string `json:"server_key_id"`
	Epoch           string `json:"epoch"`
	SupersededBy    string `json:"superseded_by,omitempty"`
	Build           string `json:"build,omitempty"`
}

const (
	controllerPurpose = "a4s controller challenge v2"
	nodePurpose       = "a4s node proof v2"
)

func (s statement) bytes(purpose string) ([]byte, error) {
	s.Purpose = purpose
	return json.Marshal(s)
}

// AcceptNode runs the server side of enrollment over an established connection.
//
// The server learns which node it is talking to by verification, never by
// assertion. A connection that cannot prove possession of an enrolled node key
// is closed without ever being issued a capability.
func AcceptNode(conn net.Conn, nodeKeys map[string]ed25519.PublicKey, self ControllerIdentity, timeout time.Duration) (string, error) {
	_, nodeID, err := acceptNode(conn, nodeKeys, self, timeout)
	return nodeID, err
}

// acceptNode runs the server handshake and also returns the negotiated session,
// which is nil when the peer did not offer an ephemeral key.
func acceptNode(conn net.Conn, nodeKeys map[string]ed25519.PublicKey,
	self ControllerIdentity, timeout time.Duration) (*session, string, error) {

	if timeout <= 0 {
		timeout = DefaultHandshakeTimeout
	}
	if err := conn.SetDeadline(time.Now().Add(timeout)); err != nil {
		return nil, "", fmt.Errorf("set handshake deadline: %w", err)
	}
	// Clear the handshake deadline so it does not later expire mid-session.
	defer conn.SetDeadline(time.Time{})

	// The decoder reads the connection directly. It already buffers, and
	// decoder.Buffered is carried into the channel afterward; an extra
	// buffered reader underneath would hold bytes that Buffered never sees, so
	// a first record arriving with the last handshake message was lost.
	decoder := json.NewDecoder(io.LimitReader(conn, maxHandshakeBytes))
	decoder.DisallowUnknownFields()
	encoder := json.NewEncoder(conn)

	var hello Hello
	if err := decoder.Decode(&hello); err != nil {
		return nil, "", fmt.Errorf("read hello: %w", err)
	}
	if hello.Version != HandshakeVersion && hello.Version != unprovenHandshake {
		return nil, "", fmt.Errorf("unsupported handshake version %d", hello.Version)
	}
	proven := hello.Version == HandshakeVersion
	if hello.NodeID == "" {
		return nil, "", fmt.Errorf("hello carries no node id")
	}
	nodeEphemeral, err := decodeEphemeral(hello.EphemeralKey)
	if err != nil {
		return nil, "", err
	}
	if proven && nodeEphemeral == nil {
		return nil, "", fmt.Errorf("node offers no key to encrypt the session with")
	}
	if proven && len(self.Key) != ed25519.PrivateKeySize {
		return nil, "", fmt.Errorf("this server has no key to prove itself to a node with")
	}

	nonce := make([]byte, challengeSize)
	if _, err := rand.Read(nonce); err != nil {
		return nil, "", fmt.Errorf("generate challenge: %w", err)
	}
	challenge := Challenge{
		Version:   hello.Version,
		Nonce:     base64.RawStdEncoding.EncodeToString(nonce),
		ServerKey: self.KeyID,
	}
	// Only offer an ephemeral share if the node did. A node built before
	// channel encryption existed still enrolls, it just gets no encryption.
	var serverEphemeralPrivate []byte
	var serverEphemeralPublic []byte
	if nodeEphemeral != nil {
		serverEphemeralPrivate, serverEphemeralPublic, err = generateEphemeral()
		if err != nil {
			return nil, "", err
		}
		challenge.EphemeralKey = base64.RawStdEncoding.EncodeToString(serverEphemeralPublic)
	}
	said := statement{
		NodeID: hello.NodeID, Nonce: nonce, NodeEphemeral: nodeEphemeral,
		ServerEphemeral: serverEphemeralPublic, ServerKeyID: self.KeyID, Epoch: self.Epoch,
	}
	if proven {
		payload, err := said.bytes(controllerPurpose)
		if err != nil {
			return nil, "", err
		}
		challenge.Epoch = self.Epoch
		challenge.Signature = base64.RawStdEncoding.EncodeToString(ed25519.Sign(self.Key, payload))
	}
	if err := encoder.Encode(challenge); err != nil {
		return nil, "", fmt.Errorf("send challenge: %w", err)
	}

	var proof Proof
	if err := decoder.Decode(&proof); err != nil {
		return nil, "", fmt.Errorf("read proof: %w", err)
	}
	reject := func(reason string) (*session, string, error) {
		// Tell the peer it was refused, but keep the reason generic on the wire
		// so an unenrolled prober cannot distinguish "unknown node" from "bad
		// signature" and enumerate valid node identities.
		_ = encoder.Encode(Enrolled{Version: hello.Version, Accepted: false, Reason: "enrollment refused"})
		return nil, "", fmt.Errorf("%s", reason)
	}
	if proof.Version != hello.Version {
		return reject(fmt.Sprintf("unsupported proof version %d", proof.Version))
	}
	// The proof must name the same identity as the hello, or a peer could claim
	// one identity and prove another.
	if subtle.ConstantTimeCompare([]byte(proof.NodeID), []byte(hello.NodeID)) != 1 {
		return reject("proof identity does not match hello")
	}
	publicKey, enrolled := nodeKeys[hello.NodeID]
	if !enrolled || len(publicKey) != ed25519.PublicKeySize {
		return reject(fmt.Sprintf("node %q is not enrolled", hello.NodeID))
	}
	signature, err := base64.RawStdEncoding.DecodeString(proof.Signature)
	if err != nil {
		return reject("proof signature is not valid base64")
	}
	var payload []byte
	if proven {
		if len(proof.Build) > maxBuildName {
			return reject("the node's build has no such long name")
		}
		said.SupersededBy, said.Build = proof.SupersededBy, proof.Build
		payload, err = said.bytes(nodePurpose)
	} else {
		if proof.SupersededBy != "" || proof.Build != "" {
			// The signature of that version does not cover them, so anybody on the way
			// could have added them, and one of them stops this controller.
			return reject("the proof says more than it signs")
		}
		payload, err = challengePayload(hello.NodeID, nonce, nodeEphemeral, serverEphemeralPublic)
	}
	if err != nil {
		return nil, "", err
	}
	// Verifying this signature authenticates the ephemeral shares as well as the
	// identity, because both are inside the signed payload.
	if !ed25519.Verify(publicKey, payload, signature) {
		return reject(fmt.Sprintf("node %q failed to prove its identity", hello.NodeID))
	}
	if control.Outranks(proof.SupersededBy, self.Epoch) {
		return nil, "", &SupersededError{NodeID: hello.NodeID, Epoch: proof.SupersededBy, Own: self.Epoch}
	}

	if err := encoder.Encode(Enrolled{
		Version: hello.Version, Accepted: true, ServerKeyID: self.KeyID,
	}); err != nil {
		return nil, "", fmt.Errorf("send enrollment result: %w", err)
	}

	if nodeEphemeral == nil {
		return nil, hello.NodeID, nil
	}
	// The server receives on the client-to-server key and sends on the other.
	shared, err := sharedSecret(serverEphemeralPrivate, nodeEphemeral)
	if err != nil {
		return nil, "", err
	}
	clientToServer, serverToClient, err := deriveChannelKeys(shared, payload)
	if err != nil {
		return nil, "", err
	}
	// Bytes already buffered by the handshake decoder must be carried into the
	// channel rather than dropped, because the peer may have written its first
	// encrypted record immediately after the handshake. Buffered reports what
	// has already arrived without waiting for more, which More would do on an
	// idle stream and stall until the handshake deadline.
	buffered, err := io.ReadAll(decoder.Buffered())
	if err != nil {
		return nil, "", fmt.Errorf("read buffered handshake bytes: %w", err)
	}
	return &session{
		sendKey: serverToClient, receiveKey: clientToServer,
		buffered: bytes.TrimLeft(buffered, "\r\n"), concurrent: proven, build: proof.Build,
	}, hello.NodeID, nil
}

// session carries the negotiated directional keys out of a handshake, along
// with any ciphertext that arrived while the handshake was completing.
type session struct {
	sendKey    []byte
	receiveKey []byte
	// buffered holds bytes the handshake reader consumed that belong to the
	// encrypted stream. Dropping them would lose the peer's first record.
	buffered []byte
	// concurrent says that both sides tell answers apart by their envelope, so
	// that one slow action does not keep the others waiting.
	concurrent bool
	// build is what the node says it runs.
	build string
}

// ConnectToServer runs the node side of enrollment and returns the server key ID
// the node should trust for action envelopes.
func ConnectToServer(conn net.Conn, nodeID string, nodeKey ed25519.PrivateKey, trust ControllerTrust, timeout time.Duration) (string, error) {
	_, keyID, err := connectToServer(conn, nodeID, nodeKey, trust, timeout)
	return keyID, err
}

// connectToServer runs the node handshake and also returns the negotiated
// session.
//
// The server goes first. Nothing it says counts until it has signed this
// connection with a key the node trusts already, and until it is not an earlier
// controller than one this node has served.
func connectToServer(conn net.Conn, nodeID string, nodeKey ed25519.PrivateKey,
	trust ControllerTrust, timeout time.Duration) (*session, string, error) {

	if timeout <= 0 {
		timeout = DefaultHandshakeTimeout
	}
	if len(nodeKey) != ed25519.PrivateKeySize {
		return nil, "", fmt.Errorf("node identity key is invalid")
	}
	if err := conn.SetDeadline(time.Now().Add(timeout)); err != nil {
		return nil, "", fmt.Errorf("set handshake deadline: %w", err)
	}
	defer conn.SetDeadline(time.Time{})

	// The decoder reads the connection directly. It already buffers, and
	// decoder.Buffered is carried into the channel afterward; an extra
	// buffered reader underneath would hold bytes that Buffered never sees, so
	// a first record arriving with the last handshake message was lost.
	decoder := json.NewDecoder(io.LimitReader(conn, maxHandshakeBytes))
	decoder.DisallowUnknownFields()
	encoder := json.NewEncoder(conn)

	ephemeralPrivate, ephemeralPublic, err := generateEphemeral()
	if err != nil {
		return nil, "", err
	}
	if err := encoder.Encode(Hello{
		Version: HandshakeVersion, NodeID: nodeID,
		EphemeralKey: base64.RawStdEncoding.EncodeToString(ephemeralPublic),
	}); err != nil {
		return nil, "", fmt.Errorf("send hello: %w", err)
	}
	var challenge Challenge
	if err := decoder.Decode(&challenge); err != nil {
		if err == io.EOF {
			// A server from before version 2 hangs up at the hello.
			return nil, "", fmt.Errorf("server closed the connection at the first message; one that cannot prove its key has to be upgraded before its nodes")
		}
		return nil, "", fmt.Errorf("read challenge: %w", err)
	}
	if challenge.Version != HandshakeVersion {
		return nil, "", fmt.Errorf("unsupported challenge version %d", challenge.Version)
	}
	nonce, err := base64.RawStdEncoding.DecodeString(challenge.Nonce)
	if err != nil {
		return nil, "", fmt.Errorf("decode challenge nonce: %w", err)
	}
	// A short nonce would weaken replay resistance, so refuse rather than sign
	// whatever the peer supplied.
	if len(nonce) < challengeSize {
		return nil, "", fmt.Errorf("challenge nonce is too short")
	}
	serverEphemeral, err := decodeEphemeral(challenge.EphemeralKey)
	if err != nil {
		return nil, "", err
	}
	if serverEphemeral == nil {
		return nil, "", fmt.Errorf("server offers no key to encrypt the session with")
	}

	said := statement{
		NodeID: nodeID, Nonce: nonce, NodeEphemeral: ephemeralPublic,
		ServerEphemeral: serverEphemeral, ServerKeyID: challenge.ServerKey, Epoch: challenge.Epoch,
	}
	// The server may only name a key this node already trusts. Otherwise a
	// reachable impostor could nominate its own key and issue capabilities.
	serverKey, trusted := trust.Keys[challenge.ServerKey]
	if !trusted || len(serverKey) != ed25519.PublicKeySize {
		return nil, "", fmt.Errorf("server named untrusted signing key %q", challenge.ServerKey)
	}
	signature, err := base64.RawStdEncoding.DecodeString(challenge.Signature)
	if err != nil {
		return nil, "", fmt.Errorf("server signature is not valid base64")
	}
	payload, err := said.bytes(controllerPurpose)
	if err != nil {
		return nil, "", err
	}
	if !ed25519.Verify(serverKey, payload, signature) {
		return nil, "", fmt.Errorf("server failed to prove that it holds signing key %q", challenge.ServerKey)
	}

	said.Build = trust.Build
	latest := trust.Epochs.Latest()
	if control.Outranks(latest, challenge.Epoch) {
		said.SupersededBy = latest
	}
	if payload, err = said.bytes(nodePurpose); err != nil {
		return nil, "", err
	}
	proof := Proof{
		Version: HandshakeVersion, NodeID: nodeID, SupersededBy: said.SupersededBy, Build: said.Build,
		Signature: base64.RawStdEncoding.EncodeToString(ed25519.Sign(nodeKey, payload)),
	}
	if err := encoder.Encode(proof); err != nil {
		return nil, "", fmt.Errorf("send proof: %w", err)
	}
	if said.SupersededBy != "" {
		return nil, "", &SupersededError{NodeID: nodeID, Epoch: latest, Own: challenge.Epoch}
	}

	var enrolled Enrolled
	if err := decoder.Decode(&enrolled); err != nil {
		if err == io.EOF {
			return nil, "", fmt.Errorf("server closed the connection without enrolling this node")
		}
		return nil, "", fmt.Errorf("read enrollment result: %w", err)
	}
	if !enrolled.Accepted {
		reason := enrolled.Reason
		if reason == "" {
			reason = "enrollment refused"
		}
		return nil, "", fmt.Errorf("server refused enrollment: %s", reason)
	}
	if enrolled.ServerKeyID != challenge.ServerKey {
		return nil, "", fmt.Errorf("server proved key %q and then named %q", challenge.ServerKey, enrolled.ServerKeyID)
	}
	// Before the first action of a later controller is carried out, and so before
	// an earlier one could undo it.
	if err := trust.Epochs.Advance(challenge.Epoch, challenge.ServerKey, time.Now()); err != nil {
		return nil, "", err
	}

	shared, err := sharedSecret(ephemeralPrivate, serverEphemeral)
	if err != nil {
		return nil, "", err
	}
	clientToServer, serverToClient, err := deriveChannelKeys(shared, payload)
	if err != nil {
		return nil, "", err
	}
	// The server may already have written its first encrypted record by the
	// time the node finishes deriving keys, so those bytes are buffered here
	// and must be carried into the channel rather than dropped. They are
	// ciphertext, so treating them as early plaintext would be wrong.
	buffered, err := io.ReadAll(decoder.Buffered())
	if err != nil {
		return nil, "", fmt.Errorf("read buffered handshake bytes: %w", err)
	}
	return &session{
		sendKey: clientToServer, receiveKey: serverToClient,
		buffered: bytes.TrimLeft(buffered, "\r\n"), concurrent: true,
	}, enrolled.ServerKeyID, nil
}
