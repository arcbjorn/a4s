package recovery

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"filippo.io/age"

	"github.com/arcbjorn/a4s/control"
	"github.com/arcbjorn/a4s/eventlog"
	"github.com/arcbjorn/a4s/internal/fsutil"
)

// Archive is one that was decrypted and checked, unpacked in a private directory.
type Archive struct {
	Manifest Manifest
	// Goals, Allocations and Volumes count what the restored history says there is.
	Goals, Allocations, Volumes int

	contents [][]byte
	staging  string
}

// Close removes what was unpacked.
func (a *Archive) Close() error { return os.RemoveAll(a.staging) }

// Open decrypts an archive and checks everything in it.
//
// The signature is checked before a single name in the manifest is used. The event log
// is opened, its chain is computed again, and the world is rebuilt from it, so an archive
// that passes is one that this build can go on from. staging has to be a directory only
// the caller can read: the controller's keys are unpacked there.
func Open(path, staging string, identities []age.Identity, signer ed25519.PublicKey) (*Archive, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open archive: %w", err)
	}
	defer file.Close()
	opened, err := age.Decrypt(bufio.NewReader(file), identities...)
	if err != nil {
		return nil, fmt.Errorf("decrypt archive: %w", err)
	}
	packed, err := gzip.NewReader(opened)
	if err != nil {
		return nil, fmt.Errorf("unpack archive: %w", err)
	}
	entries := tar.NewReader(io.LimitReader(packed, maxArchiveBytes+maxFileBytes))

	signed, err := next(entries, manifestEntry, maxFileBytes)
	if err != nil {
		return nil, err
	}
	encoded, err := next(entries, signatureEntry, 1<<10)
	if err != nil {
		return nil, err
	}
	signature, err := base64.StdEncoding.DecodeString(string(encoded))
	if err != nil || !ed25519.Verify(signer, append([]byte(signaturePurpose), signed...), signature) {
		return nil, errors.New("the archive is not signed by the controller key that was given")
	}
	archive := &Archive{}
	if err := json.Unmarshal(signed, &archive.Manifest); err != nil {
		return nil, fmt.Errorf("decode manifest: %w", err)
	}
	if archive.Manifest.Version != ManifestVersion {
		return nil, fmt.Errorf("the archive has format %d, and this build reads %d", archive.Manifest.Version, ManifestVersion)
	}
	log, err := next(entries, logEntry, maxFileBytes)
	if err != nil {
		return nil, err
	}
	for i, file := range archive.Manifest.Files {
		if !filepath.IsAbs(file.Path) || filepath.Clean(file.Path) != file.Path {
			return nil, fmt.Errorf("the manifest names %q, which is no clean path", file.Path)
		}
		content, err := next(entries, filePrefix+"/"+strconv.Itoa(i), maxFileBytes)
		if err != nil {
			return nil, err
		}
		if sum := sha256.Sum256(content); hex.EncodeToString(sum[:]) != file.SHA256 {
			return nil, fmt.Errorf("%s is damaged in the archive", file.Path)
		}
		archive.contents = append(archive.contents, content)
	}
	if _, err := entries.Next(); err != io.EOF {
		return nil, errors.New("the archive holds more than its manifest says")
	}

	if archive.staging, err = os.MkdirTemp(staging, ".a4s-recovery-"); err != nil {
		return nil, fmt.Errorf("create staging directory: %w", err)
	}
	if err := archive.checkLog(log); err != nil {
		return nil, errors.Join(err, archive.Close())
	}
	return archive, nil
}

func next(entries *tar.Reader, name string, limit int64) ([]byte, error) {
	header, err := entries.Next()
	if err != nil {
		return nil, fmt.Errorf("the archive ends before %s: %w", name, err)
	}
	if header.Name != name || header.Typeflag != tar.TypeReg || header.Size > limit {
		return nil, fmt.Errorf("the archive has %q where %s belongs", header.Name, name)
	}
	content, err := io.ReadAll(entries)
	if err != nil {
		return nil, fmt.Errorf("read %s from the archive: %w", name, err)
	}
	return content, nil
}

func (a *Archive) logPath() string { return filepath.Join(a.staging, logEntry) }

// checkLog proves that the archived history is one to go on from.
func (a *Archive) checkLog(content []byte) error {
	manifest, err := json.Marshal(a.Manifest.Log)
	if err != nil {
		return err
	}
	if err := fsutil.WriteFileAtomic(a.logPath(), content, 0o600); err != nil {
		return err
	}
	if err := fsutil.WriteFileAtomic(eventlog.ManifestPath(a.logPath()), manifest, 0o600); err != nil {
		return err
	}
	if _, err := eventlog.VerifyBackup(a.logPath()); err != nil {
		return err
	}
	// Opening may migrate the file, so what is opened is a copy.
	probe := filepath.Join(a.staging, "probe.log")
	if err := fsutil.WriteFileAtomic(probe, content, 0o600); err != nil {
		return err
	}
	log, err := eventlog.Open(probe)
	if err != nil {
		return fmt.Errorf("the archived event log does not open: %w", err)
	}
	defer log.Close()
	if a.Manifest.Anchor != "" {
		if err := a.checkAnchor(log); err != nil {
			return err
		}
	}
	events, err := log.ReplayEvents()
	if err != nil {
		return err
	}
	standing := make(map[string]bool)
	for _, event := range events {
		switch event.Type {
		case control.EventGoalSubmitted:
			standing[event.GoalID] = true
		case control.EventGoalWithdrawn:
			delete(standing, event.GoalID)
		}
	}
	projector, err := control.NewDurableProjector(control.World{}, log)
	if err != nil {
		return fmt.Errorf("the archived history cannot be replayed: %w", err)
	}
	world := projector.World()
	a.Goals, a.Allocations, a.Volumes = len(standing), len(world.Allocations), len(world.Volumes)
	return nil
}

func (a *Archive) checkAnchor(log *eventlog.File) error {
	for i, file := range a.Manifest.Files {
		if file.Path != a.Manifest.Anchor {
			continue
		}
		path := filepath.Join(a.staging, "anchor.jsonl")
		if err := fsutil.WriteFileAtomic(path, a.contents[i], 0o600); err != nil {
			return err
		}
		anchor, err := eventlog.OpenAnchor(path)
		if err != nil {
			return err
		}
		if err := anchor.Check(log); err != nil {
			return fmt.Errorf("the archived event log failed its anchor check: %w", err)
		}
		return nil
	}
	return nil
}

// Placement says where an archive is put back.
type Placement struct {
	// Root is put before every path. It is "/" on the machine that takes over.
	Root string
	// Only limits what is written to these paths and what is below them. Empty means
	// everything.
	Only []string
	// Replace moves files aside that exist with another content. Without it nothing is
	// written if there is one.
	Replace bool
	// Reason goes into the history.
	Reason string
	// Binaries is a directory with the stored programs, which are put back as well. Empty
	// leaves them out.
	Binaries string
}

func (p Placement) wants(path string) bool {
	if len(p.Only) == 0 {
		return true
	}
	for _, prefix := range p.Only {
		if path == prefix || strings.HasPrefix(path, strings.TrimSuffix(prefix, "/")+"/") {
			return true
		}
	}
	return false
}

// Restored is what Restore did.
type Restored struct {
	Files    []string `json:"files"`
	Replaced []string `json:"replaced,omitempty"`
	EventLog string   `json:"event_log,omitempty"`
	Epoch    string   `json:"epoch,omitempty"`
	// Warnings are what somebody has to look at although it worked.
	Warnings []string `json:"warnings,omitempty"`
}

// Restore puts an archive's files in place and starts a new epoch in its history.
//
// Nothing is written before everything was checked, the files that are in the way among
// them. The history is written last: a server cannot start before it is there, and by
// then it finds its keys and its inventory.
func (a *Archive) Restore(to Placement, now time.Time) (Restored, error) {
	if !filepath.IsAbs(to.Root) {
		return Restored{}, errors.New("root needs an absolute path")
	}
	var restored Restored
	log := filepath.Join(to.Root, a.Manifest.EventLog)
	wantsLog := to.wants(a.Manifest.EventLog)
	if wantsLog {
		// A server that still runs would go on with another key and another inventory.
		if err := eventlog.CheckUnused(log); err != nil {
			return Restored{}, fmt.Errorf("nothing was written: %w", err)
		}
	}
	if missing := a.missingAccounts(to); len(missing) > 0 {
		return Restored{}, fmt.Errorf("these accounts do not exist here, and what belongs to them would go to nobody or to somebody else: %s; "+
			"create them first, which scripts/install-beside.sh does", strings.Join(missing, ", "))
	}
	var conflicts []string
	for i, file := range a.Manifest.Files {
		if !to.wants(file.Path) {
			continue
		}
		existing, err := os.ReadFile(filepath.Join(to.Root, file.Path))
		switch {
		case errors.Is(err, fs.ErrNotExist):
		case err != nil:
			return Restored{}, fmt.Errorf("look at %s: %w", file.Path, err)
		case !bytes.Equal(existing, a.contents[i]):
			conflicts = append(conflicts, file.Path)
		}
	}
	if wantsLog {
		if _, err := os.Lstat(log); err == nil {
			conflicts = append(conflicts, a.Manifest.EventLog)
		}
	}
	if len(conflicts) > 0 && !to.Replace {
		return Restored{}, fmt.Errorf("these exist already, and nothing was written: %s; stop a4s here and use --replace to move them aside",
			strings.Join(conflicts, ", "))
	}

	seen, warnings := a.epochsHere(to)
	restored.Warnings = warnings
	if to.Binaries != "" {
		for _, binary := range a.Manifest.Binaries {
			if err := unpackBinary(filepath.Join(to.Binaries, binary.Object()), binary, filepath.Join(to.Root, binary.Path)); err != nil {
				return restored, err
			}
		}
	}
	for _, directory := range a.Manifest.Directories {
		if to.wants(directory.Path) {
			if err := a.makeDirectories(to.Root, directory.Path); err != nil {
				return restored, err
			}
		}
	}

	stamp := now.UTC().Format(generationFormat)
	for i, file := range a.Manifest.Files {
		if !to.wants(file.Path) {
			continue
		}
		path := filepath.Join(to.Root, file.Path)
		if existing, err := os.ReadFile(path); err == nil && !bytes.Equal(existing, a.contents[i]) {
			aside := path + ".superseded-" + stamp
			if err := os.Rename(path, aside); err != nil {
				return restored, fmt.Errorf("move %s aside: %w", path, err)
			}
			restored.Replaced = append(restored.Replaced, aside)
		}
		if err := a.makeDirectories(to.Root, filepath.Dir(file.Path)); err != nil {
			return restored, err
		}
		if err := fsutil.WriteFileAtomic(path, a.contents[i], file.Mode.Perm()); err != nil {
			return restored, err
		}
		if err := give(path, file.Owner); err != nil {
			return restored, err
		}
		restored.Files = append(restored.Files, path)
	}
	if !wantsLog {
		return restored, nil
	}
	if err := a.makeDirectories(to.Root, filepath.Dir(a.Manifest.EventLog)); err != nil {
		return restored, err
	}
	if _, err := eventlog.Restore(a.logPath(), log); err != nil {
		return restored, err
	}
	store, err := eventlog.Open(log)
	if err != nil {
		return restored, fmt.Errorf("restored log does not open: %w", err)
	}
	reason := "restored from the archive " + a.Manifest.Generation + " of " + a.Manifest.Host
	if to.Reason != "" {
		reason += " (" + to.Reason + ")"
	}
	restored.Epoch, err = store.TakeOver("recovery", reason, now, seen...)
	if err = errors.Join(err, store.Close()); err != nil {
		return restored, err
	}
	restored.EventLog = log
	for _, suffix := range []string{"", "-wal", "-shm", ".lock"} {
		if err := give(log+suffix, a.Manifest.LogOwner); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return restored, err
		}
	}
	return restored, nil
}

// makeDirectories creates a directory and those above it, each as it was. One that exists
// is left as it is.
func (a *Archive) makeDirectories(root, path string) error {
	if path == "/" {
		return os.MkdirAll(root, 0o755)
	}
	target := filepath.Join(root, path)
	if _, err := os.Stat(target); err == nil {
		return nil
	}
	if err := a.makeDirectories(root, filepath.Dir(path)); err != nil {
		return err
	}
	was := Directory{Mode: 0o700, Owner: Owner{UID: -1, GID: -1}}
	for _, directory := range a.Manifest.Directories {
		if directory.Path == path {
			was = directory
		}
	}
	if err := os.Mkdir(target, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return fmt.Errorf("create %s: %w", target, err)
	}
	if err := give(target, was.Owner); err != nil {
		return err
	}
	if err := os.Chmod(target, was.Mode.Perm()); err != nil {
		return fmt.Errorf("give %s its mode: %w", target, err)
	}
	return nil
}

// epochsHere returns the epochs that controllers on this machine have reached, so that
// the restored one comes after them. What cannot be read is said and not fatal: a log that
// is damaged is why somebody restores another.
func (a *Archive) epochsHere(to Placement) (seen, warnings []string) {
	unknown := func(what string, err error) {
		warnings = append(warnings, fmt.Sprintf("cannot tell which epoch %s is in: %v; if a node refuses the restored controller, "+
			"stop it and run a4s takeover on its event log", what, err))
	}
	if epoch, err := eventlog.EpochAt(filepath.Join(to.Root, a.Manifest.EventLog)); err != nil {
		unknown("the event log that was here", err)
	} else {
		seen = append(seen, epoch)
	}
	if a.Manifest.ControllerState == "" {
		return seen, warnings
	}
	raw, err := os.ReadFile(filepath.Join(to.Root, a.Manifest.ControllerState))
	if errors.Is(err, fs.ErrNotExist) {
		return seen, warnings
	}
	var served struct {
		Epoch string `json:"epoch"`
	}
	if err == nil {
		err = json.Unmarshal(raw, &served)
	}
	if err != nil {
		unknown("the node", err)
		return seen, warnings
	}
	return append(seen, served.Epoch), warnings
}

// missingAccounts lists who owned something that is to be put back on this machine and
// does not exist on it.
func (a *Archive) missingAccounts(to Placement) []string {
	if os.Geteuid() != 0 || filepath.Clean(to.Root) != "/" {
		return nil
	}
	missing := make(map[string]bool)
	check := func(path string, owner Owner) {
		if !to.wants(path) {
			return
		}
		if owner.User != "" {
			if _, err := user.Lookup(owner.User); err != nil {
				missing[owner.User] = true
			}
		}
		if owner.Group != "" {
			if _, err := user.LookupGroup(owner.Group); err != nil {
				missing["group "+owner.Group] = true
			}
		}
	}
	for _, file := range a.Manifest.Files {
		check(file.Path, file.Owner)
	}
	for _, directory := range a.Manifest.Directories {
		check(directory.Path, directory.Owner)
	}
	check(a.Manifest.EventLog, a.Manifest.LogOwner)
	return slices.Sorted(maps.Keys(missing))
}

// give sets the owner by name, and by number where the name does not exist here. Only
// root can, and anybody else keeps what they restored.
func give(path string, owner Owner) error {
	if os.Geteuid() != 0 {
		return nil
	}
	uid, gid := owner.UID, owner.GID
	if found, err := user.Lookup(owner.User); owner.User != "" && err == nil {
		uid, _ = strconv.Atoi(found.Uid)
	}
	if found, err := user.LookupGroup(owner.Group); owner.Group != "" && err == nil {
		gid, _ = strconv.Atoi(found.Gid)
	}
	if uid < 0 || gid < 0 {
		return nil
	}
	if err := os.Lchown(path, uid, gid); err != nil {
		return fmt.Errorf("give %s to its owner: %w", path, err)
	}
	return nil
}

// unpackBinary writes a stored program back and checks that it is the one a manifest
// names.
func unpackBinary(object string, binary Binary, target string) error {
	file, err := os.Open(object)
	if err != nil {
		return fmt.Errorf("open stored binary: %w", err)
	}
	defer file.Close()
	packed, err := gzip.NewReader(bufio.NewReader(file))
	if err != nil {
		return fmt.Errorf("unpack stored binary: %w", err)
	}
	content, err := io.ReadAll(io.LimitReader(packed, binary.Size+1))
	if err != nil {
		return fmt.Errorf("unpack stored binary: %w", err)
	}
	if sum := sha256.Sum256(content); hex.EncodeToString(sum[:]) != binary.SHA256 {
		return fmt.Errorf("%s is not the program the archive names for %s", object, binary.Path)
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return fmt.Errorf("create %s: %w", filepath.Dir(target), err)
	}
	return fsutil.WriteFileAtomic(target, content, 0o755)
}
