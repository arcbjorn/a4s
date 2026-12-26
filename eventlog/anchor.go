package eventlog

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"time"
)

// ErrAnchorContended means something other than this process has written to the
// anchor since it was opened.
//
// One event log has one writer, and so does its anchor. A second one is another
// control plane, usually a primary that was believed dead when its standby was
// promoted, and from then on two servers are extending two different histories.
var ErrAnchorContended = errors.New("another server is writing to this anchor")

// Anchor records chain heads outside the event store.
//
// The hash chain detects an edit or a reordering, because every record commits to
// its predecessor. What it cannot detect is replacement of the whole store: a
// forged database with an internally consistent chain verifies perfectly, since
// the only copy of the real head lived inside the file that was swapped. The
// anchor is the outside witness that closes that gap.
//
// It is a separate append-only file rather than a row in the database, and that
// separation is the entire point. Storing it alongside the records would put the
// witness inside the thing it witnesses.
type Anchor struct {
	mu   sync.Mutex
	path string
	last AnchorRecord
	// tail is how the file ended when this process last looked at it.
	tail anchorTail
	// attempted is the record this process last tried to write. If the write
	// reported an error the file may hold it all the same, and finding it there
	// must not be taken for another server's work.
	attempted AnchorRecord
}

// anchorTail describes the end of an anchor file.
type anchorTail struct {
	// size is the length of the file.
	size int64
	// end is where the last complete record stops. It is less than size when an
	// append was cut short.
	end int64
	// terminated reports whether that record is followed by a newline.
	terminated bool
}

// AnchorRecord is one witnessed chain head.
type AnchorRecord struct {
	Sequence    uint64    `json:"sequence"`
	Hash        string    `json:"hash"`
	WitnessedAt time.Time `json:"witnessed_at"`
}

func (r AnchorRecord) sameHead(other AnchorRecord) bool {
	return r.Sequence == other.Sequence && r.Hash == other.Hash
}

// ReplaceAnchor moves an anchor aside that has seen history which is given up, and starts
// another one at the head that goes on. It returns where the old one is. The new one
// belongs to whoever the old one did, because the server may run as somebody else.
func ReplaceAnchor(path string, sequence uint64, hash string) (string, error) {
	before, err := os.Stat(path)
	if err != nil {
		return "", fmt.Errorf("look at the anchor: %w", err)
	}
	aside, err := supersededPath(path)
	if err != nil {
		return "", err
	}
	if err := os.Rename(path, aside); err != nil {
		return "", fmt.Errorf("move the anchor aside: %w", err)
	}
	anchor, err := OpenAnchor(path)
	if err != nil {
		return aside, err
	}
	if err := anchor.Witness(sequence, hash); err != nil {
		return aside, err
	}
	if err := os.Chmod(path, before.Mode().Perm()); err != nil {
		return aside, fmt.Errorf("give the new anchor its mode: %w", err)
	}
	if owner, ok := before.Sys().(*syscall.Stat_t); ok && os.Geteuid() == 0 {
		if err := os.Lchown(path, int(owner.Uid), int(owner.Gid)); err != nil {
			return aside, fmt.Errorf("give the new anchor to its owner: %w", err)
		}
	}
	return aside, nil
}

// OpenAnchor opens or creates an anchor file.
//
// The file is read fully so the highest witnessed head is known before the store
// is checked against it. A malformed line is fatal: an anchor that cannot be
// read is not evidence of anything, and treating it as empty would silently
// discard the protection it exists to provide.
//
// The one exception is a last line with no newline, which is an append that a
// crash cut short, or one the primary is in the middle of making while a standby
// reads. It witnessed nothing yet, and every head before it still stands.
// Opening never repairs it, because a reader must not write to the anchor.
func OpenAnchor(path string) (*Anchor, error) {
	if !filepath.IsAbs(path) {
		return nil, fmt.Errorf("anchor path must be absolute")
	}
	// The directory is never created here. The anchor usually lives on storage
	// shared with another machine, and a missing directory is exactly what an
	// unmounted share or a mistyped path looks like. Creating it would quietly
	// replace the real witness with an empty local one that contradicts
	// nothing, which is the failure the anchor exists to prevent.
	if info, err := os.Stat(filepath.Dir(path)); err != nil || !info.IsDir() {
		return nil, fmt.Errorf("anchor directory %s does not exist; create it, or mount the storage it lives on",
			filepath.Dir(path))
	}
	last, tail, err := readAnchor(path)
	if err != nil {
		return nil, err
	}
	return &Anchor{path: path, last: last, tail: tail}, nil
}

// readAnchor returns the highest witnessed head in a file and how it ends.
func readAnchor(path string) (AnchorRecord, anchorTail, error) {
	var last AnchorRecord
	content, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return last, anchorTail{terminated: true}, nil
	}
	if err != nil {
		return last, anchorTail{}, fmt.Errorf("read anchor: %w", err)
	}
	tail := anchorTail{size: int64(len(content)), terminated: true}
	for line := 1; len(content) > 0; line++ {
		text, rest, terminated := bytes.Cut(content, []byte{'\n'})
		record, err := decodeAnchorRecord(text)
		if err != nil {
			if !terminated {
				return last, tail, nil
			}
			return AnchorRecord{}, anchorTail{}, fmt.Errorf("anchor line %d %w", line, err)
		}
		// The highest sequence is the witness that matters, whatever order the
		// file happens to be in.
		if record.Sequence >= last.Sequence && record.Hash != "" {
			last = record
		}
		tail.end = tail.size - int64(len(rest))
		tail.terminated = terminated
		content = rest
	}
	return last, tail, nil
}

// decodeAnchorRecord reads one line. A blank line is a record of nothing.
func decodeAnchorRecord(text []byte) (AnchorRecord, error) {
	var record AnchorRecord
	if len(bytes.TrimSpace(text)) == 0 {
		return record, nil
	}
	if err := json.Unmarshal(text, &record); err != nil {
		return record, fmt.Errorf("is malformed: %w", err)
	}
	if record.Hash == "" {
		return record, errors.New("has no hash")
	}
	return record, nil
}

// Last reports the highest witnessed head, or a zero record when none exists.
func (a *Anchor) Last() AnchorRecord {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.last
}

// Contended reports ErrAnchorContended if another process has written to the
// anchor. It answers only that: an anchor that cannot be reached right now is
// not evidence of a second server, and Witness reports it.
func (a *Anchor) Contended() error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if err := a.refresh(); errors.Is(err, ErrAnchorContended) {
		return err
	}
	return nil
}

// refresh confirms that the file still ends the way this process left it. The
// caller holds the mutex.
func (a *Anchor) refresh() error {
	info, err := os.Stat(a.path)
	if errors.Is(err, os.ErrNotExist) {
		if a.tail.size == 0 {
			return nil
		}
		// Recreating it would replace the real witness with one that has seen
		// nothing, which is what an unmounted share would lead to.
		return fmt.Errorf("the anchor at %s is gone; restore it, or mount the storage it lives on", a.path)
	}
	if err != nil {
		return fmt.Errorf("inspect anchor: %w", err)
	}
	if info.Size() == a.tail.size {
		return nil
	}
	last, tail, err := readAnchor(a.path)
	if err != nil {
		return err
	}
	switch {
	case last.sameHead(a.last), a.attempted.Hash != "" && last.sameHead(a.attempted):
		// An append of ours that failed, partly or only in the sync.
		a.last, a.tail = last, tail
		return nil
	case last.Sequence < a.last.Sequence:
		return fmt.Errorf("the anchor has lost records: it holds sequence %d and this server witnessed %d",
			last.Sequence, a.last.Sequence)
	default:
		return fmt.Errorf("%w: it witnessed sequence %d, and this server last witnessed %d; stop one of them",
			ErrAnchorContended, last.Sequence, a.last.Sequence)
	}
}

// Witness appends a chain head to the anchor.
//
// Going backwards is refused. An anchor that accepted a lower sequence would let
// a rolled-back or truncated store re-witness itself into looking current, which
// is one of the attacks this is here to catch.
func (a *Anchor) Witness(sequence uint64, hash string) error {
	if hash == "" {
		return fmt.Errorf("anchor requires a chain hash")
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if err := a.refresh(); err != nil {
		return err
	}
	if sequence < a.last.Sequence {
		return fmt.Errorf("anchor already witnessed sequence %d, refusing to record %d",
			a.last.Sequence, sequence)
	}
	if sequence == a.last.Sequence && hash != a.last.Hash {
		return fmt.Errorf("anchor witnessed a different hash at sequence %d", sequence)
	}
	if sequence == a.last.Sequence {
		// Already witnessed exactly this head; nothing to record.
		return nil
	}

	record := AnchorRecord{Sequence: sequence, Hash: hash, WitnessedAt: time.Now().UTC()}
	payload, err := json.Marshal(record)
	if err != nil {
		return fmt.Errorf("encode anchor record: %w", err)
	}
	line := append(payload, '\n')
	if !a.tail.terminated {
		line = append([]byte{'\n'}, line...)
	}
	handle, err := os.OpenFile(a.path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("open anchor for append: %w", err)
	}
	defer handle.Close()
	if a.tail.end < a.tail.size {
		// Left in place, the remains of a cut-short append would become a
		// malformed line in the middle of the file.
		if err := handle.Truncate(a.tail.end); err != nil {
			return fmt.Errorf("remove an unfinished anchor record: %w", err)
		}
		a.tail.size = a.tail.end
	}
	a.attempted = record
	if _, err := handle.Write(line); err != nil {
		return fmt.Errorf("append anchor record: %w", err)
	}
	// Synced before returning: an anchor that is still in the page cache when the
	// machine dies witnesses nothing.
	if err := handle.Sync(); err != nil {
		return fmt.Errorf("sync anchor: %w", err)
	}
	written := a.tail.end + int64(len(line))
	a.tail = anchorTail{size: written, end: written, terminated: true}
	a.last = record
	return nil
}

// Check verifies a store's head against the anchor.
//
// Three outcomes are distinguished because they mean different things:
//
//   - The store is at or ahead of the witnessed head with a matching hash at that
//     point: normal, including a store that has appended since the last witness.
//   - The store is behind the witnessed head: it was truncated, rolled back, or
//     replaced with an older copy.
//   - The store's hash at the witnessed sequence differs: history was rewritten
//     or the whole store was substituted.
func (a *Anchor) Check(store *File) error {
	a.mu.Lock()
	witnessed := a.last
	a.mu.Unlock()
	if witnessed.Hash == "" {
		// Nothing witnessed yet, so there is nothing to contradict.
		return nil
	}
	head := store.Head()
	if head.Sequence < witnessed.Sequence {
		return fmt.Errorf(
			"event log is at sequence %d but the anchor witnessed %d: the log was truncated or replaced",
			head.Sequence, witnessed.Sequence)
	}

	// The witnessed record is read from the records table even when the store
	// has not grown since, rather than trusting the cached head. The head is a
	// separate row, and comparing against it would let a rewrite that left
	// that row alone pass. One indexed read answers it, which matters because
	// this runs on every server start.
	hash, err := store.HashAt(witnessed.Sequence)
	if err != nil {
		return err
	}
	if hash == "" {
		return fmt.Errorf("event log has no record at anchored sequence %d", witnessed.Sequence)
	}
	if hash != witnessed.Hash {
		return fmt.Errorf(
			"event log hash at sequence %d does not match the anchor: history was rewritten",
			witnessed.Sequence)
	}
	return nil
}
