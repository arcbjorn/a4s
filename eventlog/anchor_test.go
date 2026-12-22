package eventlog

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// anchoredStore builds a store with a witnessed head, returning both.
func anchoredStore(t *testing.T, count int) (*File, *Anchor, string, string) {
	t.Helper()
	dir := t.TempDir()
	logPath := filepath.Join(dir, "events.db")
	anchorPath := filepath.Join(dir, "anchor.jsonl")

	store, err := Open(logPath)
	if err != nil {
		t.Fatal(err)
	}
	for index := 1; index <= count; index++ {
		if err := store.Append(testEvent(store.NextSequence(),
			fmt.Sprintf("event %d", index))); err != nil {
			t.Fatal(err)
		}
	}
	anchor, err := OpenAnchor(anchorPath)
	if err != nil {
		t.Fatal(err)
	}
	head := store.Head()
	if err := anchor.Witness(head.Sequence, head.Hash); err != nil {
		t.Fatal(err)
	}
	return store, anchor, logPath, anchorPath
}

func TestAnchorAcceptsTheStoreItWitnessed(t *testing.T) {
	store, anchor, _, _ := anchoredStore(t, 3)
	defer store.Close()

	if err := anchor.Check(store); err != nil {
		t.Fatalf("the witnessed store was refused: %v", err)
	}
}

// A store that keeps appending after the last witness is normal, not an attack.
func TestAnchorAcceptsAStoreThatGrew(t *testing.T) {
	store, anchor, _, _ := anchoredStore(t, 3)
	defer store.Close()

	for index := 4; index <= 6; index++ {
		if err := store.Append(testEvent(store.NextSequence(),
			fmt.Sprintf("event %d", index))); err != nil {
			t.Fatal(err)
		}
	}
	if err := anchor.Check(store); err != nil {
		t.Fatalf("a store that grew past its witness was refused: %v", err)
	}
}

// The attack the anchor exists for: a forged store whose own chain verifies
// perfectly, because the attacker built it from scratch.
func TestAnchorDetectsWholesaleReplacement(t *testing.T) {
	store, _, logPath, anchorPath := anchoredStore(t, 3)
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	// Replace the store with a different, internally consistent one.
	if err := os.Remove(logPath); err != nil {
		t.Fatal(err)
	}
	forged, err := Open(logPath)
	if err != nil {
		t.Fatal(err)
	}
	defer forged.Close()
	for index := 1; index <= 3; index++ {
		if err := forged.Append(testEvent(forged.NextSequence(),
			fmt.Sprintf("forged %d", index))); err != nil {
			t.Fatal(err)
		}
	}
	// The forgery passes its own integrity check, which is exactly the problem.
	if err := forged.Verify(); err != nil {
		t.Fatalf("the forged chain should verify against itself: %v", err)
	}

	reopened, err := OpenAnchor(anchorPath)
	if err != nil {
		t.Fatal(err)
	}
	err = reopened.Check(forged)
	if err == nil {
		t.Fatal("a replaced event log passed the anchor check")
	}
	if !strings.Contains(err.Error(), "rewritten") {
		t.Fatalf("unexpected error: %v", err)
	}
}

// A truncated or rolled-back store is behind its witness.
func TestAnchorDetectsTruncation(t *testing.T) {
	store, _, logPath, anchorPath := anchoredStore(t, 5)
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	if err := os.Remove(logPath); err != nil {
		t.Fatal(err)
	}
	shorter, err := Open(logPath)
	if err != nil {
		t.Fatal(err)
	}
	defer shorter.Close()
	for index := 1; index <= 2; index++ {
		if err := shorter.Append(testEvent(shorter.NextSequence(),
			fmt.Sprintf("event %d", index))); err != nil {
			t.Fatal(err)
		}
	}

	anchor, err := OpenAnchor(anchorPath)
	if err != nil {
		t.Fatal(err)
	}
	err = anchor.Check(shorter)
	if err == nil {
		t.Fatal("a truncated event log passed the anchor check")
	}
	if !strings.Contains(err.Error(), "truncated or replaced") {
		t.Fatalf("unexpected error: %v", err)
	}
}

// The anchor must not be talked backwards, or a rolled-back store could
// re-witness itself into looking current.
func TestAnchorRefusesGoingBackwards(t *testing.T) {
	store, anchor, _, _ := anchoredStore(t, 5)
	defer store.Close()

	if err := anchor.Witness(2, "aaaa"); err == nil {
		t.Fatal("the anchor accepted a lower sequence")
	}
	// Re-witnessing the same head is a no-op rather than an error, so a restart
	// that anchors again does not fail.
	head := store.Head()
	if err := anchor.Witness(head.Sequence, head.Hash); err != nil {
		t.Fatalf("re-witnessing the same head failed: %v", err)
	}
	// The same sequence with a different hash is a contradiction.
	if err := anchor.Witness(head.Sequence, "bbbb"); err == nil {
		t.Fatal("the anchor accepted a conflicting hash at a witnessed sequence")
	}
}

func TestAnchorSurvivesReopen(t *testing.T) {
	store, _, _, anchorPath := anchoredStore(t, 4)
	defer store.Close()

	reopened, err := OpenAnchor(anchorPath)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := reopened.Last().Sequence, store.Head().Sequence; got != want {
		t.Fatalf("reopened anchor is at %d, want %d", got, want)
	}
	if reopened.Last().Hash != store.Head().Hash {
		t.Fatal("reopened anchor lost the witnessed hash")
	}
	if err := reopened.Check(store); err != nil {
		t.Fatalf("reopened anchor refused its own store: %v", err)
	}
}

// An unreadable anchor is fatal rather than treated as empty, since silently
// ignoring it would discard the protection without telling anyone.
func TestMalformedAnchorIsRefused(t *testing.T) {
	path := filepath.Join(t.TempDir(), "anchor.jsonl")
	if err := os.WriteFile(path, []byte("{not json\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenAnchor(path); err == nil {
		t.Fatal("a malformed anchor opened cleanly")
	}
}

func TestAnchorWithoutWitnessAcceptsAnyStore(t *testing.T) {
	dir := t.TempDir()
	store, err := Open(filepath.Join(dir, "events.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if err := store.Append(testEvent(store.NextSequence(), "first")); err != nil {
		t.Fatal(err)
	}

	anchor, err := OpenAnchor(filepath.Join(dir, "anchor.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	// Nothing witnessed yet, so there is nothing to contradict.
	if err := anchor.Check(store); err != nil {
		t.Fatalf("an unwitnessed anchor refused a store: %v", err)
	}
}

func TestAnchorRequiresAbsolutePath(t *testing.T) {
	if _, err := OpenAnchor("relative/anchor.jsonl"); err == nil {
		t.Fatal("a relative anchor path was accepted")
	}
}

func TestOpenAnchorRefusesMissingDirectory(t *testing.T) {
	path := filepath.Join(t.TempDir(), "unmounted", "anchor.jsonl")
	if _, err := OpenAnchor(path); err == nil {
		t.Fatal("an anchor opened in a directory that does not exist")
	}
	if _, err := os.Stat(filepath.Dir(path)); !os.IsNotExist(err) {
		t.Fatal("OpenAnchor created the missing directory")
	}
}

func appendTo(t *testing.T, path, text string) {
	t.Helper()
	handle, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer handle.Close()
	if _, err := handle.WriteString(text); err != nil {
		t.Fatal(err)
	}
}

func hashFor(sequence uint64) string { return fmt.Sprintf("%064d", sequence) }

// A crash in the middle of an append used to leave a file that stopped the
// server from starting until somebody edited the witness by hand.
func TestCutShortAppendIsIgnoredThenRepaired(t *testing.T) {
	full := `{"sequence":4,"hash":"` + hashFor(4) + `","witnessed_at":"2026-07-01T12:00:00Z"}`
	for _, length := range []int{1, 10, len(full) / 2, len(full) - 1} {
		path := filepath.Join(t.TempDir(), "anchor.jsonl")
		first, err := OpenAnchor(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := first.Witness(3, hashFor(3)); err != nil {
			t.Fatal(err)
		}
		appendTo(t, path, full[:length])
		before, _ := os.ReadFile(path)

		anchor, err := OpenAnchor(path)
		if err != nil {
			t.Fatalf("%d bytes of an unfinished record stopped the anchor opening: %v", length, err)
		}
		if anchor.Last().Sequence != 3 {
			t.Fatalf("the last complete witness is %d", anchor.Last().Sequence)
		}
		// A standby opens the primary's anchor and must not write to it.
		if after, _ := os.ReadFile(path); string(after) != string(before) {
			t.Fatal("opening the anchor changed it")
		}
		if err := anchor.Witness(5, hashFor(5)); err != nil {
			t.Fatal(err)
		}
		reopened, err := OpenAnchor(path)
		if err != nil {
			t.Fatalf("the repaired anchor does not open: %v", err)
		}
		if reopened.Last().Sequence != 5 {
			t.Fatalf("the repaired anchor ends at %d", reopened.Last().Sequence)
		}
	}
}

// Only the newline was lost, so the witness itself is good.
func TestUnterminatedRecordStillCounts(t *testing.T) {
	path := filepath.Join(t.TempDir(), "anchor.jsonl")
	record := `{"sequence":7,"hash":"` + hashFor(7) + `","witnessed_at":"2026-07-01T12:00:00Z"}`
	if err := os.WriteFile(path, []byte(record), 0o600); err != nil {
		t.Fatal(err)
	}
	anchor, err := OpenAnchor(path)
	if err != nil || anchor.Last().Sequence != 7 {
		t.Fatalf("last %d, %v", anchor.Last().Sequence, err)
	}
	if err := anchor.Witness(8, hashFor(8)); err != nil {
		t.Fatal(err)
	}
	reopened, err := OpenAnchor(path)
	if err != nil || reopened.Last().Sequence != 8 {
		t.Fatalf("after appending: %v", err)
	}
	if content, _ := os.ReadFile(path); strings.Count(string(content), "\n") != 2 {
		t.Fatalf("records ran together:\n%s", content)
	}
}

func TestDamageBeforeTheLastLineIsStillFatal(t *testing.T) {
	good := `{"sequence":1,"hash":"` + hashFor(1) + `","witnessed_at":"2026-07-01T12:00:00Z"}` + "\n"
	for name, content := range map[string]string{
		"malformed middle":        "{\"sequ\n" + good,
		"malformed but finished":  good + "{\"sequ\n",
		"no hash":                 good + `{"sequence":2}` + "\n",
		"malformed, then cut off": "{\"sequ\n" + good + "{",
	} {
		path := filepath.Join(t.TempDir(), "anchor.jsonl")
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := OpenAnchor(path); err == nil {
			t.Errorf("%s: opened", name)
		}
	}
}

func TestAnchorNoticesASecondWriter(t *testing.T) {
	path := filepath.Join(t.TempDir(), "anchor.jsonl")
	open := func() *Anchor {
		t.Helper()
		anchor, err := OpenAnchor(path)
		if err != nil {
			t.Fatal(err)
		}
		return anchor
	}
	// The first server has witnessed nothing yet, which must not blind it.
	idle := open()
	first := open()
	if err := first.Witness(1, hashFor(1)); err != nil {
		t.Fatal(err)
	}
	if err := first.Contended(); err != nil {
		t.Fatalf("a server contends with itself: %v", err)
	}
	second := open()
	if err := second.Contended(); err != nil {
		t.Fatalf("opening an anchor counts as writing to it: %v", err)
	}
	if err := second.Witness(2, hashFor(2)); err != nil {
		t.Fatal(err)
	}

	for name, anchor := range map[string]*Anchor{"first": first, "idle": idle} {
		// Asked twice, because knowing must not make it go away.
		for range 2 {
			if err := anchor.Contended(); !errors.Is(err, ErrAnchorContended) {
				t.Fatalf("%s server did not notice the second: %v", name, err)
			}
			// A higher sequence used to be accepted, hiding the fork.
			if err := anchor.Witness(9, hashFor(9)); !errors.Is(err, ErrAnchorContended) {
				t.Fatalf("%s server witnessed over the second: %v", name, err)
			}
		}
	}
	if err := second.Contended(); err != nil {
		t.Fatalf("the refused writes reached the file: %v", err)
	}
}

// A failed append of this server's own is not a second server.
func TestOwnFailedAppendIsNotContention(t *testing.T) {
	path := filepath.Join(t.TempDir(), "anchor.jsonl")
	anchor, err := OpenAnchor(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := anchor.Witness(1, hashFor(1)); err != nil {
		t.Fatal(err)
	}
	// The disk filled up part of the way through.
	appendTo(t, path, `{"sequence":2,"ha`)
	if err := anchor.Contended(); err != nil {
		t.Fatalf("a partial write reads as contention: %v", err)
	}
	if err := anchor.Witness(2, hashFor(2)); err != nil {
		t.Fatal(err)
	}
	// The write arrived whole and the sync reported an error.
	anchor.attempted = AnchorRecord{Sequence: 3, Hash: hashFor(3)}
	appendTo(t, path, `{"sequence":3,"hash":"`+hashFor(3)+`","witnessed_at":"2026-07-01T12:00:00Z"}`+"\n")
	if err := anchor.Contended(); err != nil {
		t.Fatalf("a failed sync reads as contention: %v", err)
	}
	if err := anchor.Witness(4, hashFor(4)); err != nil {
		t.Fatal(err)
	}
	if reopened, err := OpenAnchor(path); err != nil || reopened.Last().Sequence != 4 {
		t.Fatalf("the anchor ends at %d: %v", reopened.Last().Sequence, err)
	}
}

// An empty directory where the share was mounted must not be given a new anchor.
func TestVanishedAnchorIsNotRecreated(t *testing.T) {
	path := filepath.Join(t.TempDir(), "anchor.jsonl")
	anchor, err := OpenAnchor(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := anchor.Witness(1, hashFor(1)); err != nil {
		t.Fatal(err)
	}
	saved, _ := os.ReadFile(path)
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := anchor.Witness(2, hashFor(2)); err == nil || !strings.Contains(err.Error(), "is gone") {
		t.Fatalf("a vanished anchor was not reported: %v", err)
	}
	if err := anchor.Contended(); err != nil {
		t.Fatalf("a missing share reads as a second server: %v", err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("the anchor was created anew")
	}
	if err := os.WriteFile(path, saved, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := anchor.Witness(2, hashFor(2)); err != nil {
		t.Fatalf("the restored anchor was refused: %v", err)
	}
	// Rolled back to before the last witness.
	if err := os.WriteFile(path, saved, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := anchor.Witness(3, hashFor(3)); err == nil || !strings.Contains(err.Error(), "lost records") {
		t.Fatalf("a rolled back anchor was not reported: %v", err)
	}
}
