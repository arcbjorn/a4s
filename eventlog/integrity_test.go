package eventlog

import (
	"database/sql"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/arcbjorn/a4s/control"
)

// rewriteFrom edits the record at sequence `from` and re-derives every hash
// after it, the way an attacker with sqlite3 access would forge history that
// still forms a valid chain. When moveHead is false the chain_head row is left
// at its original value.
func rewriteFrom(t *testing.T, path string, from uint64, moveHead bool) {
	t.Helper()
	db, err := sql.Open(driverName, "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rows, err := db.Query(`SELECT sequence, previous_hash, hash, event FROM records ORDER BY sequence`)
	if err != nil {
		t.Fatal(err)
	}
	records, err := scanRecords(rows)
	rows.Close()
	if err != nil {
		t.Fatal(err)
	}
	records[from-1].Event.Message = "forged"
	previous := records[from-1].PreviousHash
	for index := int(from - 1); index < len(records); index++ {
		hash, err := eventHash(previous, records[index].Event)
		if err != nil {
			t.Fatal(err)
		}
		payload, err := json.Marshal(records[index].Event)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`UPDATE records SET previous_hash = ?, hash = ?, event = ? WHERE sequence = ?`,
			previous, hash, string(payload), records[index].Sequence); err != nil {
			t.Fatal(err)
		}
		previous = hash
	}
	if moveHead {
		if _, err := db.Exec(`UPDATE chain_head SET hash = ? WHERE id = 1`, previous); err != nil {
			t.Fatal(err)
		}
	}
}

func TestOpenRefusesRewrittenHistoryUnderUnchangedHead(t *testing.T) {
	store, _, logPath, _ := anchoredStore(t, 3)
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	// Every record still links to its predecessor, so the chain alone verifies.
	// Only the head row, which still names the original tip, gives it away.
	rewriteFrom(t, logPath, 2, false)

	reopened, err := Open(logPath)
	if err == nil {
		reopened.Close()
		t.Fatal("a log whose chain head no longer matches its last record must refuse to open")
	}
	if !strings.Contains(err.Error(), "modified outside a4s") {
		t.Fatalf("want a modified-history error, got %v", err)
	}
}

func TestAnchorRefusesRewriteThatAlsoMovedTheHead(t *testing.T) {
	store, _, logPath, anchorPath := anchoredStore(t, 3)
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	// A thorough forger also moves the head row. The log is then internally
	// consistent and opens; only the outside witness can tell.
	rewriteFrom(t, logPath, 2, true)

	reopened, err := Open(logPath)
	if err != nil {
		t.Fatalf("an internally consistent log should open: %v", err)
	}
	defer reopened.Close()
	anchor, err := OpenAnchor(anchorPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := anchor.Check(reopened); err == nil || !strings.Contains(err.Error(), "rewritten") {
		t.Fatalf("the anchor must catch rewritten witnessed history, got %v", err)
	}
}

func TestVerifyAcceptsEmptyAndGrowingLogs(t *testing.T) {
	store, _ := appendedStore(t, 0)
	defer store.Close()
	if err := store.Verify(); err != nil {
		t.Fatalf("an empty log must verify: %v", err)
	}
	for index := 0; index < 3; index++ {
		if err := store.Append(testEvent(store.NextSequence(), "event")); err != nil {
			t.Fatal(err)
		}
		if err := store.Verify(); err != nil {
			t.Fatalf("verify after append %d: %v", index+1, err)
		}
	}
}

// A record that diverges from the follower's chain must be refused before it
// is stored, or the follower holds the other history's record and its own
// chain still verifies around it.
func TestIngestRefusesDivergenceBeforeStoring(t *testing.T) {
	primary, _ := appendedStore(t, 3)
	defer primary.Close()
	other, _ := appendedStore(t, 0)
	defer other.Close()
	for index := 1; index <= 3; index++ {
		if err := other.Append(testEvent(other.NextSequence(), "other history")); err != nil {
			t.Fatal(err)
		}
	}
	follower, _ := appendedStore(t, 0)
	defer follower.Close()
	if _, err := follower.Ingest(primary.Records()[:2]); err != nil {
		t.Fatal(err)
	}
	before := follower.Head()

	_, err := follower.Ingest(other.Records()[2:])
	if !errors.Is(err, ErrDiverged) {
		t.Fatalf("want ErrDiverged, got %v", err)
	}
	if head := follower.Head(); head != before {
		t.Fatalf("a diverged record was stored: head moved from %d to %d", before.Sequence, head.Sequence)
	}
	if hash, err := follower.HashAt(3); err != nil || hash != "" {
		t.Fatalf("record 3 was written despite diverging (hash %q, err %v)", hash, err)
	}
	// The follower keeps following the real primary afterwards.
	if _, err := follower.Ingest(primary.Records()[2:]); err != nil {
		t.Fatalf("the follower could not continue after refusing a divergence: %v", err)
	}
}

func TestIngestRefusesRecordWhoseEventDisagrees(t *testing.T) {
	primary, _ := appendedStore(t, 1)
	defer primary.Close()
	records := primary.Records()
	records[0].Event.Sequence = 7
	follower, _ := appendedStore(t, 0)
	defer follower.Close()
	if _, err := follower.Ingest(records); err == nil {
		t.Fatal("a record carrying a different event sequence was ingested")
	}
}

// Concurrent writers sharing one store must each get a distinct sequence and
// none may fail, which the two-step NextSequence then Append could not ensure.
func TestAppendNextIsAtomicAcrossWriters(t *testing.T) {
	store, _ := appendedStore(t, 0)
	defer store.Close()
	const writers, each = 8, 25
	var wg sync.WaitGroup
	errs := make(chan error, writers*each)
	for writer := 0; writer < writers; writer++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for index := 0; index < each; index++ {
				event := testEvent(0, "concurrent")
				if _, err := store.AppendNext(event); err != nil {
					errs <- err
				}
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("a concurrent append failed: %v", err)
	}
	if head := store.Head(); head.Sequence != writers*each {
		t.Fatalf("head is %d, want %d", head.Sequence, writers*each)
	}
	if err := store.Verify(); err != nil {
		t.Fatal(err)
	}
}

// An acknowledged append must reopen. The chain is verified by re-encoding what
// was decoded, so text that JSON cannot carry unchanged has to be settled
// before it is hashed. Hashing the caller's event instead left a log that
// accepted the record and then refused every later open.
func TestAppendedTextThatJSONRewritesReopens(t *testing.T) {
	for name, event := range map[string]control.Event{
		"invalid message": {Message: "exit status 1: \xff\xfe"},
		"invalid evidence": {Evidence: &control.Evidence{
			Observed: map[string]string{"detail": "\xed\xa0\x80"}}},
		// Both keys decode to the replacement character, so one of them is gone
		// by the time the record is read back.
		"colliding keys": {Evidence: &control.Evidence{
			Observed: map[string]string{"\xff": "a", "\xfe": "b"}}},
	} {
		t.Run(name, func(t *testing.T) {
			store, path := appendedStore(t, 1)
			event.At = time.Unix(1, 0).UTC()
			event.Type = control.EventGoalBlocked
			recorded, err := store.AppendNext(event)
			if err != nil {
				t.Fatalf("append: %v", err)
			}
			records := store.Records()
			if err := store.Close(); err != nil {
				t.Fatal(err)
			}

			reopened, err := Open(path)
			if err != nil {
				t.Fatalf("an acknowledged record made the log unopenable: %v", err)
			}
			defer reopened.Close()
			if got := reopened.Records()[1].Event; !reflect.DeepEqual(got, recorded) {
				t.Fatalf("append reported %+v, but the log holds %+v", recorded, got)
			}

			// A follower re-derives the hash from the decoded record.
			follower, _ := appendedStore(t, 0)
			defer follower.Close()
			if _, err := follower.Ingest(records); err != nil {
				t.Fatalf("follower refused the primary's record: %v", err)
			}
		})
	}
}
