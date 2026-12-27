package recovery

import (
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"filippo.io/age"

	"github.com/arcbjorn/a4s/control"
	"github.com/arcbjorn/a4s/eventlog"
)

// controller is a directory tree like the one of a running controller.
type controller struct {
	config   Config
	key      ed25519.PrivateKey
	public   ed25519.PublicKey
	identity *age.X25519Identity
}

func newController(t *testing.T) controller {
	t.Helper()
	root := t.TempDir()
	write := func(name, content string) string {
		path := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	public, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	//lint:ignore SA1019 the usual kind, see parseRecipient
	identity, err := age.GenerateX25519Identity()
	if err != nil {
		t.Fatal(err)
	}
	logPath, anchorPath := filepath.Join(root, "state", "events.log"), filepath.Join(root, "state", "anchor.jsonl")
	log, err := eventlog.Open(logPath)
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()
	anchor, err := eventlog.OpenAnchor(anchorPath)
	if err != nil {
		t.Fatal(err)
	}
	for range 3 {
		if _, err := log.AppendNext(control.Event{At: time.Now().UTC(), Type: "note", Actor: "test", Message: "x"}); err != nil {
			t.Fatal(err)
		}
	}
	if err := anchor.Witness(log.Head().Sequence, log.Head().Hash); err != nil {
		t.Fatal(err)
	}
	signing := write("etc/control-1", "the signing key")
	write("etc/nodes/base.pub", "a node")
	if err := os.Mkdir(filepath.Join(root, "state", "empty"), 0o750); err != nil {
		t.Fatal(err)
	}
	// The last line is being written while the copy is taken.
	write("state/ledger.jsonl", "{\"a\":1}\n{\"b\":")
	return controller{
		config: Config{
			EventLog: logPath, Anchor: anchorPath, SigningKey: signing, KeyID: "control-1",
			Include:    []string{filepath.Join(root, "etc"), filepath.Join(root, "state"), filepath.Join(root, "absent")},
			Binaries:   []string{write("bin/a4s", "a program")},
			Recipients: []string{identity.Recipient().String()},
			Directory:  filepath.Join(root, "archives"), Keep: 2, Status: filepath.Join(root, "archives", "status.json"),
		},
		key: key, public: public, identity: identity,
	}
}

func (c controller) open(t *testing.T, receipt Receipt, signer ed25519.PublicKey) (*Archive, error) {
	t.Helper()
	return Open(filepath.Join(c.config.Directory, receipt.Name), t.TempDir(), []age.Identity{c.identity}, signer)
}

func TestArchiveComesBackElsewhere(t *testing.T) {
	from := newController(t)
	receipt, manifest, err := Create(from.config, from.key, "test", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if len(manifest.Missing) != 1 || manifest.Moving {
		t.Fatalf("missing %v, moving %v", manifest.Missing, manifest.Moving)
	}
	raw, err := os.ReadFile(filepath.Join(from.config.Directory, receipt.Name))
	if err != nil || strings.Contains(string(raw), "the signing key") {
		t.Fatalf("the archive is readable by everybody: %v", err)
	}
	archive, err := from.open(t, receipt, from.public)
	if err != nil {
		t.Fatal(err)
	}
	defer archive.Close()
	root := t.TempDir()
	restored, err := archive.Restore(Placement{Root: root}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	ledger, err := os.ReadFile(filepath.Join(root, filepath.Dir(from.config.EventLog), "ledger.jsonl"))
	if err != nil || string(ledger) != "{\"a\":1}\n" {
		t.Fatalf("the ledger came back as %q, %v", ledger, err)
	}
	log, err := eventlog.Open(restored.EventLog)
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()
	if epoch, err := log.Epoch(); err != nil || epoch != restored.Epoch || control.EpochNumber(epoch) != 1 {
		t.Fatalf("the restored history is in epoch %q, %v", epoch, err)
	}
	anchor, err := eventlog.OpenAnchor(filepath.Join(root, from.config.Anchor))
	if err != nil {
		t.Fatal(err)
	}
	if err := anchor.Check(log); err != nil {
		t.Fatal(err)
	}
	// A directory comes back as it was, an empty one too.
	info, err := os.Stat(filepath.Join(root, filepath.Dir(from.config.EventLog), "empty"))
	if err != nil || info.Mode().Perm() != 0o750 {
		t.Fatalf("the empty directory: %v, %v", info, err)
	}
	// Nothing is written over by accident, on a machine where something is there already.
	if _, err := archive.Restore(Placement{Root: root}, time.Now()); err == nil {
		t.Fatal("a second restore wrote over the first")
	}
}

// The first archive that is tried may be a bad one. A second one restored in its place
// has to come after it, for the nodes that have served the first.
func TestSecondRestoreComesAfterTheFirst(t *testing.T) {
	from := newController(t)
	receipt, _, err := Create(from.config, from.key, "test", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	archive, err := from.open(t, receipt, from.public)
	if err != nil {
		t.Fatal(err)
	}
	defer archive.Close()
	root := t.TempDir()
	first, err := archive.Restore(Placement{Root: root}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	second, err := archive.Restore(Placement{Root: root, Replace: true}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if control.Outranks(first.Epoch, second.Epoch) {
		t.Fatalf("a node that has served %q refuses %q", first.Epoch, second.Epoch)
	}
	// While a server runs there, nothing at all is changed.
	log, err := eventlog.Open(second.EventLog)
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()
	if restored, err := archive.Restore(Placement{Root: root, Replace: true}, time.Now()); err == nil || len(restored.Files) != 0 {
		t.Fatalf("a restore under a running server: %+v, %v", restored, err)
	}
}

func TestArchiveOfAnotherControllerIsRefused(t *testing.T) {
	from := newController(t)
	receipt, _, err := Create(from.config, from.key, "test", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	other, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := from.open(t, receipt, other); err == nil || !strings.Contains(err.Error(), "not signed") {
		t.Fatalf("an archive of somebody else was opened: %v", err)
	}
	// Everything age protects is damaged by one bit.
	path := filepath.Join(from.config.Directory, receipt.Name)
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	raw[len(raw)-1] ^= 1
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := from.open(t, receipt, from.public); err == nil {
		t.Fatal("a damaged archive was opened")
	}
}

func TestSigningKeyHasToBeIncluded(t *testing.T) {
	from := newController(t)
	from.config.Include = []string{filepath.Dir(from.config.EventLog)}
	if _, _, err := Create(from.config, from.key, "test", time.Now()); err == nil {
		t.Fatal("an archive without the controller's key was written")
	}
}

// connect joins a sender and a receiver the way ssh would.
func connect(t *testing.T, receiver Receiver) *Connection {
	t.Helper()
	// These hold something, as the ones to ssh do: a receiver that refuses answers without
	// having read the file.
	toReceiver, in, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	out, fromReceiver, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = receiver.Serve(toReceiver, fromReceiver)
		_ = fromReceiver.Close()
		_ = toReceiver.Close()
	}()
	connection := NewConnection(in, out, func() error { <-done; return out.Close() })
	t.Cleanup(func() { _ = in.Close(); <-done; _ = out.Close() })
	return connection
}

func receiverIn(dir string, keep int) Receiver {
	return Receiver{Directory: dir, Keep: keep, KeepDays: 1, MaxBytes: 1 << 20, MaxTotal: 1 << 22, Now: time.Now}
}

func TestReceiverAddsAndNeverReplaces(t *testing.T) {
	from := newController(t)
	receipt, _, err := Create(from.config, from.key, "test", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	path, there := filepath.Join(from.config.Directory, receipt.Name), t.TempDir()
	connection := connect(t, receiverIn(there, 5))
	stored, err := connection.Put(path)
	if err != nil || stored.SHA256 != receipt.SHA256 || !stored.TakenAt.Equal(receipt.TakenAt) {
		t.Fatalf("stored %+v, %v; sent %+v", stored, err, receipt)
	}
	// The same once more is an answer that was lost, and fine.
	if _, err := connection.Put(path); err != nil {
		t.Fatal(err)
	}
	fetched, err := connection.Fetch("", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if want, got := mustRead(t, path), mustRead(t, fetched); want != got {
		t.Fatal("another archive came back")
	}
	if err := os.WriteFile(path, []byte("something else"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := connect(t, receiverIn(there, 5)).Put(path); err == nil {
		t.Fatal("an archive was replaced under its name")
	}
	if mustRead(t, filepath.Join(there, receipt.Name)) != mustRead(t, fetched) {
		t.Fatal("what was stored has changed")
	}
}

func TestReceiverRefusesOtherNames(t *testing.T) {
	for _, name := range []string{"notes.txt", ".a4s-x-20260101T000000Z.tar.gz.age", "a4s-x-29990101T000000Z.tar.gz.age"} {
		dir := t.TempDir()
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := connect(t, receiverIn(t.TempDir(), 5)).Put(path); err == nil {
			t.Errorf("%s was taken", name)
		}
	}
}

// Sending many today must not push out the one that is kept of an earlier day.
func TestReceiverKeepsOneOfEachDay(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 7, 10, 12, 0, 0, 0, time.UTC)
	for i, came := range []time.Time{now.AddDate(0, 0, -40), now.AddDate(0, 0, -3), now.Add(-3 * time.Hour), now.Add(-2 * time.Hour), now.Add(-time.Hour)} {
		name := "a4s-x-" + now.Add(time.Duration(i)*time.Minute).Format(generationFormat) + ".tar.gz.age"
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, came, came); err != nil {
			t.Fatal(err)
		}
	}
	receiver := receiverIn(dir, 1)
	receiver.KeepDays, receiver.Now = 30, func() time.Time { return now }
	if err := receiver.prune(); err != nil {
		t.Fatal(err)
	}
	names, err := Archives(dir)
	if err != nil || len(names) != 3 {
		t.Fatalf("kept %v, %v; want the newest, the first of today, and the one from three days ago", names, err)
	}
}

// Programs are bounded too, and one that is still asked for stays.
func TestReceiverForgetsOldPrograms(t *testing.T) {
	dir, now := t.TempDir(), time.Date(2026, 7, 10, 12, 0, 0, 0, time.UTC)
	name := func(i int) string { return "release-" + strings.Repeat(string(rune('a'+i)), 64) + ".gz" }
	for i := range 6 {
		path := filepath.Join(dir, name(i))
		if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, now, now.AddDate(0, 0, -100+i)); err != nil {
			t.Fatal(err)
		}
	}
	receiver := receiverIn(dir, 1)
	receiver.KeepDays, receiver.Now = 30, func() time.Time { return now }
	if found, err := receiver.look(request{Op: opHave, Name: name(0)}); err != nil || !found.Found {
		t.Fatalf("%+v, %v", found, err)
	}
	if err := receiver.prune(); err != nil {
		t.Fatal(err)
	}
	for i, stays := range []bool{true, false, false, false, true, true} {
		if _, err := os.Lstat(filepath.Join(dir, name(i))); (err == nil) != stays {
			t.Errorf("program %d stays: %v", i, err == nil)
		}
	}
}

// An archive that stays keeps the program it was made with, also when a later one runs.
func TestAnArchiveKeepsItsProgram(t *testing.T) {
	c, now := newController(t), time.Now()
	restores := func(receipt Receipt) error {
		t.Helper()
		archive, err := c.open(t, receipt, c.public)
		if err != nil {
			t.Fatal(err)
		}
		defer archive.Close()
		if err := archive.CheckPrograms(c.config.Directory); err != nil {
			return err
		}
		_, err = archive.Restore(Placement{Root: t.TempDir(), Binaries: c.config.Directory}, now)
		return err
	}
	var receipts []Receipt
	var programs []string
	for i, program := range []string{"first", "second", "third"} {
		if err := os.WriteFile(c.config.Binaries[0], []byte(program), 0o700); err != nil {
			t.Fatal(err)
		}
		receipt, manifest, err := Create(c.config, c.key, program, now.Add(time.Duration(i)*time.Hour))
		if err != nil {
			t.Fatal(err)
		}
		receipts, programs = append(receipts, receipt), append(programs, manifest.Binaries[0].Object())
	}
	// Two archives stay.
	for i, stays := range []bool{false, true, true} {
		if _, err := os.Stat(filepath.Join(c.config.Directory, programs[i])); (err == nil) != stays {
			t.Errorf("program %d is there: %v", i, err == nil)
		}
		if stays {
			if err := restores(receipts[i]); err != nil {
				t.Errorf("archive %d: %v", i, err)
			}
		}
	}

	// A file of the right name with nothing in it is no program.
	if err := os.WriteFile(filepath.Join(c.config.Directory, programs[2]), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := restores(receipts[2]); err == nil {
		t.Fatal("an empty program was taken")
	}
	latest, _, err := Create(c.config, c.key, "third", now.Add(4*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if err := restores(latest); err != nil {
		t.Errorf("it was not stored again: %v", err)
	}

	// Without knowing what an archive needs, nothing is removed.
	if err := os.Remove(filepath.Join(c.config.Directory, neededFile)); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(c.config.Binaries[0], []byte("fourth"), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, _, err := Create(c.config, c.key, "fourth", now.Add(5*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := restores(latest); err != nil {
		t.Error(err)
	}
}

func TestARecipientCanBeOfEitherKind(t *testing.T) {
	c := newController(t)
	identity, err := age.GenerateHybridIdentity()
	if err != nil {
		t.Fatal(err)
	}
	c.config.Recipients = []string{identity.Recipient().String()}
	receipt, _, err := Create(c.config, c.key, "one", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	archive, err := Open(filepath.Join(c.config.Directory, receipt.Name), t.TempDir(), []age.Identity{identity}, c.public)
	if err != nil {
		t.Fatal(err)
	}
	archive.Close()
	if _, err := parseRecipient("age1pq1nonsense"); err == nil {
		t.Error("nonsense was taken for a key")
	}
}

// The receiver cannot read which program an archive needs, and keeps it all the same.
func TestReceiverKeepsProgramsOfItsArchives(t *testing.T) {
	dir, now := t.TempDir(), time.Date(2026, 7, 10, 12, 0, 0, 0, time.UTC)
	put := func(name string, days int) {
		t.Helper()
		path, at := filepath.Join(dir, name), now.AddDate(0, 0, -days)
		if err := errors.Join(os.WriteFile(path, []byte("x"), 0o600), os.Chtimes(path, at, at)); err != nil {
			t.Fatal(err)
		}
	}
	program := func(i int) string { return "release-" + strings.Repeat(string(rune('a'+i)), 64) + ".gz" }
	archive := func(i int) string { return fmt.Sprintf("a4s-one-2026%02d01T000000Z.tar.gz.age", i+1) }
	for i := range 6 {
		put(program(i), 180-30*i)
		put(archive(i), 180-30*i)
	}
	receiver := receiverIn(dir, 5)
	receiver.Now = func() time.Time { return now }
	if err := receiver.prune(); err != nil {
		t.Fatal(err)
	}
	for i := range 6 {
		for _, name := range []string{program(i), archive(i)} {
			if _, err := os.Lstat(filepath.Join(dir, name)); (err == nil) != (i > 0) {
				t.Errorf("%s of month %d is there: %v", name, i, err == nil)
			}
		}
	}
}

func TestDestinationCannotBecomeAnOption(t *testing.T) {
	fine := Destination{Name: "x", Host: "backup.example", User: "a4s", Identity: "/k", KnownHosts: "/h"}
	if checked, err := fine.Checked(); err != nil || checked.Port != 22 {
		t.Fatalf("%+v, %v", checked, err)
	}
	for name, change := range map[string]func(*Destination){
		"host": func(d *Destination) { d.Host = "-oProxyCommand=x" },
		"user": func(d *Destination) { d.User = "-l" },
		"key":  func(d *Destination) { d.Identity = "relative" },
	} {
		changed := fine
		change(&changed)
		if _, err := changed.Checked(); err == nil {
			t.Errorf("%s was taken", name)
		}
	}
}

func mustRead(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}
