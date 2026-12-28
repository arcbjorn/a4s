package server

import (
	"strings"
	"sync"
	"time"
)

// nonceLedger remembers recently accepted request nonces so a captured request
// cannot be replayed inside its validity window.
//
// Entries are dropped once the request that carried them could no longer be
// accepted anyway, which bounds the memory a caller can cause the server to
// hold. Expiry is what keeps this a fixed cost rather than a leak.
type nonceLedger struct {
	mu   sync.Mutex
	seen map[string]time.Time
}

// maxReaderNonces is how many requests of one reader key are remembered at a time. A program
// that asks for two things every second and lets a request stand for a minute has 120. A reader
// is trusted with less than an operator, so it must not be able to fill the memory.
const maxReaderNonces = 2000

// full reports whether a key has as many requests as a reader may have.
func (l *nonceLedger) full(keyID string, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	count := 0
	for key, expiry := range l.seen {
		if strings.HasPrefix(key, keyID+"\x00") && !now.After(expiry) {
			count++
		}
	}
	return count >= maxReaderNonces
}

func newNonceLedger() *nonceLedger {
	return &nonceLedger{seen: make(map[string]time.Time)}
}

// observe records a nonce and reports whether it was already used. A nonce is
// scoped to the key that signed it, so two operators choosing the same nonce do
// not lock each other out.
func (l *nonceLedger) observe(keyID, nonce string, expiresAt, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	for key, expiry := range l.seen {
		if now.After(expiry) {
			delete(l.seen, key)
		}
	}
	scoped := keyID + "\x00" + nonce
	if _, used := l.seen[scoped]; used {
		return false
	}
	l.seen[scoped] = expiresAt
	return true
}
