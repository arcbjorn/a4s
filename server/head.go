package server

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/arcbjorn/a4s/eventlog"
)

// Authenticated replication.
//
// A standby signs what it asks, and used to believe whatever answered. The chain of hashes
// says that the records belong together, and not whose they are: anybody can compute one
// from the first record on. So the server signs the last hash of every batch, together with
// the nonce of the request. Because each hash covers all records before it, one signature
// is enough for the batch and for everything the follower has already.

// HeadHeader carries the signed end of a batch of records.
const HeadHeader = "X-A4s-Head"

// headPurpose keeps this signature from standing for anything else the key signs.
const headPurpose = "a4s replicated history v1"

// Signer is the controller's signing key and its name.
type Signer struct {
	KeyID string
	Key   ed25519.PrivateKey
}

// HeadStatement says where a batch of records ends.
type HeadStatement struct {
	Purpose  string    `json:"purpose"`
	Sequence uint64    `json:"sequence"`
	Hash     string    `json:"hash"`
	Epoch    string    `json:"epoch,omitempty"`
	Nonce    string    `json:"nonce"`
	IssuedAt time.Time `json:"issued_at"`
}

type signedHead struct {
	Statement []byte `json:"statement"`
	KeyID     string `json:"key_id"`
	Signature string `json:"signature"`
}

// signHead renders the header for a batch that was asked for with a nonce.
func (s *Server) signHead(signer Signer, after uint64, records []eventlog.Record, nonce string) (string, error) {
	statement := HeadStatement{
		Purpose: headPurpose, Sequence: after, Epoch: s.Epoch(), Nonce: nonce, IssuedAt: time.Now().UTC(),
	}
	if len(records) > 0 {
		last := records[len(records)-1]
		statement.Sequence, statement.Hash = last.Sequence, last.Hash
	} else if after > 0 {
		s.mu.Lock()
		if s.log != nil {
			statement.Hash, _ = s.log.HashAt(after)
		}
		s.mu.Unlock()
	}
	raw, err := json.Marshal(statement)
	if err != nil {
		return "", fmt.Errorf("encode history head: %w", err)
	}
	header, err := json.Marshal(signedHead{
		Statement: raw, KeyID: signer.KeyID,
		Signature: base64.StdEncoding.EncodeToString(ed25519.Sign(signer.Key, raw)),
	})
	return string(header), err
}

// VerifyHead checks that a batch of records is what a trusted controller sent in answer to
// one request. The records are not to be stored before.
func VerifyHead(header, nonce string, keys map[string]ed25519.PublicKey, follower eventlog.Record, records []eventlog.Record) error {
	if header == "" {
		return errors.New("the answer is not signed; the primary may run an older version of a4s")
	}
	var signed signedHead
	if err := json.Unmarshal([]byte(header), &signed); err != nil {
		return fmt.Errorf("decode signed head: %w", err)
	}
	signature, err := base64.StdEncoding.DecodeString(signed.Signature)
	key, known := keys[signed.KeyID]
	if err != nil || !known || !ed25519.Verify(key, signed.Statement, signature) {
		return errors.New("the answer is not signed by a controller key that is trusted here")
	}
	var statement HeadStatement
	if err := json.Unmarshal(signed.Statement, &statement); err != nil {
		return fmt.Errorf("decode signed head: %w", err)
	}
	if statement.Purpose != headPurpose || statement.Nonce != nonce {
		return errors.New("the signature belongs to another answer")
	}
	last := follower
	if len(records) > 0 {
		if err := eventlog.VerifyBatch(follower, records); err != nil {
			return err
		}
		last = records[len(records)-1]
	}
	if statement.Sequence != last.Sequence || statement.Hash != last.Hash {
		return fmt.Errorf("%w: the controller has %s at sequence %d, and this is %s at %d",
			eventlog.ErrDiverged, statement.Hash, statement.Sequence, last.Hash, last.Sequence)
	}
	return nil
}
