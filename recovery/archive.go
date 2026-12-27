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
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"filippo.io/age"

	"github.com/arcbjorn/a4s/eventlog"
	"github.com/arcbjorn/a4s/internal/fsutil"
)

// ManifestVersion is the format this build writes and reads.
const ManifestVersion = 1

// Manifest says what is in an archive. It is signed, and everything else in the archive
// is checked against it.
type Manifest struct {
	Version int `json:"version"`
	// Generation names the moment, and is part of the file's name.
	Generation string    `json:"generation"`
	TakenAt    time.Time `json:"taken_at"`
	Host       string    `json:"host"`
	// Build is the version of a4s that wrote the archive.
	Build string `json:"build"`
	// Epoch is the controller's at that moment. The one that is restored starts the
	// next.
	Epoch string `json:"epoch,omitempty"`
	KeyID string `json:"key_id"`
	// EventLog and Anchor are where the log and its anchor were.
	EventLog string                  `json:"event_log"`
	LogOwner Owner                   `json:"log_owner"`
	Log      eventlog.BackupManifest `json:"log"`
	Anchor   string                  `json:"anchor,omitempty"`
	Files    []File                  `json:"files"`
	// Directories are those the files are in, up to the root, and any empty ones.
	Directories []Directory `json:"directories"`
	// ControllerState is where the node remembered which controller it served.
	ControllerState string   `json:"controller_state,omitempty"`
	Binaries        []Binary `json:"binaries,omitempty"`
	// Missing are the configured paths that did not exist, and Skipped what is
	// neither a file nor a directory.
	Missing []string `json:"missing,omitempty"`
	Skipped []string `json:"skipped,omitempty"`
	// Moving says that history went on while the files were read, every time it was
	// tried. The log is the later one, so nothing is unknown to it, but a copy that
	// was deleted in that moment may still be in what the node remembers.
	Moving bool `json:"moving,omitempty"`
}

// Owner is who a file belonged to. The names go first when it is put back, because the
// numbers may mean somebody else on another machine.
type Owner struct {
	UID   int    `json:"uid"`
	GID   int    `json:"gid"`
	User  string `json:"user,omitempty"`
	Group string `json:"group,omitempty"`
}

// File is one file of the archive.
type File struct {
	Path   string      `json:"path"`
	Mode   fs.FileMode `json:"mode"`
	Owner  Owner       `json:"owner"`
	Size   int64       `json:"size"`
	SHA256 string      `json:"sha256"`
}

// Directory is one that has to be there before the files, with who may do what in it. A
// program that finds its directory owned by somebody else fails when it next writes there,
// which can be weeks later.
type Directory struct {
	Path  string      `json:"path"`
	Mode  fs.FileMode `json:"mode"`
	Owner Owner       `json:"owner"`
}

// Binary is a program that is stored beside the archives.
type Binary struct {
	Path   string `json:"path"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

// Object is the name a binary is stored under.
func (b Binary) Object() string { return "release-" + b.SHA256 + ".gz" }

const (
	manifestEntry  = "manifest.json"
	signatureEntry = "manifest.sig"
	logEntry       = "events.log"
	filePrefix     = "files"
	// signaturePurpose keeps the controller's signature under a manifest from
	// standing for anything else it signs.
	signaturePurpose = "a4s recovery manifest v1\n"
	generationFormat = "20060102T150405Z"
	// maxFileBytes and maxArchiveBytes bound what is read into memory. The event log is
	// one of the files.
	maxFileBytes    = 256 << 20
	maxArchiveBytes = 1 << 30
	// settleAttempts is how often the files are read again because history went on.
	settleAttempts = 3
)

// ArchivePattern matches the names of archives, and ObjectPattern those of archives and
// binaries.
var (
	ArchivePattern = regexp.MustCompile(`^a4s-([a-z0-9][a-z0-9.-]{0,62})-([0-9]{8}T[0-9]{6}Z)\.tar\.gz\.age$`)
	ObjectPattern  = regexp.MustCompile(`^(a4s-[a-z0-9][a-z0-9.-]{0,62}-[0-9]{8}T[0-9]{6}Z\.tar\.gz\.age|release-[0-9a-f]{64}\.gz)$`)
)

// Create writes one archive to the configured directory and returns its receipt.
func Create(config Config, key ed25519.PrivateKey, build string, now time.Time) (Receipt, Manifest, error) {
	recipients, err := config.recipients()
	if err != nil {
		return Receipt{}, Manifest{}, err
	}
	// Others may pass through to the status file, and not see what else is here.
	if err := os.MkdirAll(config.Directory, 0o711); err != nil {
		return Receipt{}, Manifest{}, fmt.Errorf("create recovery directory: %w", err)
	}
	host, err := os.Hostname()
	if err != nil {
		return Receipt{}, Manifest{}, fmt.Errorf("name this host: %w", err)
	}
	host, _, _ = strings.Cut(strings.ToLower(host), ".")
	now = now.UTC().Truncate(time.Second)
	name := "a4s-" + host + "-" + now.Format(generationFormat) + ".tar.gz.age"
	if !ArchivePattern.MatchString(name) {
		return Receipt{}, Manifest{}, fmt.Errorf("host name %q cannot be part of a file name", host)
	}

	manifest := Manifest{
		Version: ManifestVersion, Generation: now.Format(generationFormat), TakenAt: now,
		Host: host, Build: build, KeyID: config.KeyID, EventLog: config.EventLog, Anchor: config.Anchor,
		ControllerState: config.ControllerState,
	}
	contents, log, err := collect(config, &manifest)
	if err != nil {
		return Receipt{}, Manifest{}, err
	}
	for _, path := range config.Binaries {
		binary, err := storeBinary(config.Directory, path)
		if err != nil {
			return Receipt{}, Manifest{}, err
		}
		manifest.Binaries = append(manifest.Binaries, binary)
	}

	path := filepath.Join(config.Directory, name)
	digest := sha256.New()
	counted := &countingWriter{}
	err = fsutil.WriteAtomic(path, 0o600, func(file io.Writer) error {
		return write(io.MultiWriter(file, digest, counted), recipients, key, manifest, contents, log)
	})
	if err != nil {
		return Receipt{}, Manifest{}, err
	}
	receipt := Receipt{Name: name, TakenAt: now, SHA256: hex.EncodeToString(digest.Sum(nil)), Bytes: counted.count}
	if err := errors.Join(noteNeeded(config.Directory, name, manifest.Binaries), noteCreated(config, receipt)); err != nil {
		return receipt, manifest, err
	}
	return receipt, manifest, prune(config)
}

type countingWriter struct{ count int64 }

func (w *countingWriter) Write(content []byte) (int, error) {
	w.count += int64(len(content))
	return len(content), nil
}

// collect reads everything into memory, so that what is hashed is what is written.
//
// The anchor goes first and the log last. An anchor that is older than the log is
// normal, and one that is newer means that history was lost. And whatever the node
// remembers has to be known to the log, or a restored node would start copies that its
// controller has never heard of.
func collect(config Config, manifest *Manifest) ([][]byte, []byte, error) {
	for attempt := 1; ; attempt++ {
		before, err := head(config.EventLog)
		if err != nil {
			return nil, nil, err
		}
		manifest.Files, manifest.Directories, manifest.Missing, manifest.Skipped = nil, nil, nil, nil
		var contents [][]byte
		total := int64(0)
		take := func(path string, info fs.FileInfo) error {
			content, err := readFile(path, info)
			if err != nil {
				return err
			}
			if total += int64(len(content)); total > maxArchiveBytes {
				return fmt.Errorf("the included files hold more than %d bytes; leave out what can be made again", maxArchiveBytes)
			}
			sum := sha256.Sum256(content)
			manifest.Files = append(manifest.Files, File{
				Path: path, Mode: info.Mode().Perm(), Owner: ownerOf(info),
				Size: int64(len(content)), SHA256: hex.EncodeToString(sum[:]),
			})
			contents = append(contents, content)
			return nil
		}
		seen := make(map[string]bool)
		include := config.Include
		if config.Anchor != "" {
			include = append([]string{config.Anchor}, include...)
		}
		for _, root := range include {
			if err := walk(root, config, manifest, seen, take); err != nil {
				return nil, nil, err
			}
		}
		if err := noteDirectories(manifest, config.EventLog); err != nil {
			return nil, nil, err
		}
		slices.SortFunc(manifest.Directories, func(a, b Directory) int { return strings.Compare(a.Path, b.Path) })
		if !seen[config.SigningKey] {
			return nil, nil, fmt.Errorf("signing key %s is not among the included files; a controller cannot be restored without it", config.SigningKey)
		}
		log, err := copyLog(config, manifest)
		if err != nil {
			return nil, nil, err
		}
		if manifest.Log.HeadSequence == before {
			manifest.Moving = false
			return contents, log, nil
		}
		if attempt == settleAttempts {
			manifest.Moving = true
			return contents, log, nil
		}
	}
}

// noteDirectories records every directory above a path.
func noteDirectories(manifest *Manifest, path string) error {
	for path = filepath.Dir(path); path != "/"; path = filepath.Dir(path) {
		info, err := os.Stat(path)
		if err != nil {
			return fmt.Errorf("inspect %s: %w", path, err)
		}
		noteDirectory(manifest, path, info)
	}
	return nil
}

func noteDirectory(manifest *Manifest, path string, info fs.FileInfo) {
	if !slices.ContainsFunc(manifest.Directories, func(known Directory) bool { return known.Path == path }) {
		manifest.Directories = append(manifest.Directories, Directory{Path: path, Mode: info.Mode().Perm(), Owner: ownerOf(info)})
	}
}

func walk(root string, config Config, manifest *Manifest, seen map[string]bool, take func(string, fs.FileInfo) error) error {
	if _, err := os.Lstat(root); errors.Is(err, fs.ErrNotExist) {
		manifest.Missing = append(manifest.Missing, root)
		return nil
	}
	if err := noteDirectories(manifest, root); err != nil {
		return err
	}
	return filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			// Something that was there a moment ago, such as a temporary file.
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return fmt.Errorf("read %s: %w", path, err)
		}
		if entry.IsDir() {
			// What earlier archives are made of does not go into the next one.
			if path == config.Directory {
				return fs.SkipDir
			}
			info, err := entry.Info()
			if err == nil {
				noteDirectory(manifest, path, info)
			} else if !errors.Is(err, fs.ErrNotExist) {
				return fmt.Errorf("inspect %s: %w", path, err)
			}
			return nil
		}
		if seen[path] || isLog(path, config.EventLog) {
			return nil
		}
		if !entry.Type().IsRegular() {
			manifest.Skipped = append(manifest.Skipped, path)
			return nil
		}
		info, err := entry.Info()
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("inspect %s: %w", path, err)
		}
		if err := take(path, info); err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return err
		}
		seen[path] = true
		return nil
	})
}

// isLog reports whether a path is the live log or something that belongs to it. A copy
// of those files is not a copy of the log.
func isLog(path, log string) bool {
	return path == log || strings.HasPrefix(path, log+"-") || strings.HasPrefix(path, log+".")
}

func readFile(path string, info fs.FileInfo) ([]byte, error) {
	if info.Size() > maxFileBytes {
		return nil, fmt.Errorf("%s has %d bytes, and a file may have %d", path, info.Size(), maxFileBytes)
	}
	content, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	// These are appended to while they are read. A line that is not finished says
	// nothing yet, and a file that ends in one might not open.
	if strings.HasSuffix(path, ".jsonl") {
		content = content[:bytes.LastIndexByte(content, '\n')+1]
	}
	return content, nil
}

func ownerOf(info fs.FileInfo) Owner {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return Owner{UID: -1, GID: -1}
	}
	owner := Owner{UID: int(stat.Uid), GID: int(stat.Gid)}
	if found, err := user.LookupId(strconv.Itoa(owner.UID)); err == nil {
		owner.User = found.Username
	}
	if found, err := user.LookupGroupId(strconv.Itoa(owner.GID)); err == nil {
		owner.Group = found.Name
	}
	return owner
}

func head(path string) (uint64, error) {
	log, err := eventlog.OpenReader(path)
	if err != nil {
		return 0, err
	}
	defer log.Close()
	return log.Head().Sequence, nil
}

// copyLog takes a consistent copy of the log and reads it back.
func copyLog(config Config, manifest *Manifest) ([]byte, error) {
	log, err := eventlog.OpenReader(config.EventLog)
	if err != nil {
		return nil, err
	}
	defer log.Close()
	staging, err := os.MkdirTemp(config.Directory, ".staging-")
	if err != nil {
		return nil, fmt.Errorf("create staging directory: %w", err)
	}
	defer os.RemoveAll(staging)
	path := filepath.Join(staging, logEntry)
	if manifest.Log, err = log.Backup(path); err != nil {
		return nil, err
	}
	if manifest.Epoch, err = log.Epoch(); err != nil {
		return nil, err
	}
	info, err := os.Stat(config.EventLog)
	if err != nil {
		return nil, fmt.Errorf("inspect event log: %w", err)
	}
	manifest.LogOwner = ownerOf(info)
	// Said here and not by whoever has to restore it: an archive that is larger than what
	// can be opened again is none.
	if copied, err := os.Stat(path); err != nil {
		return nil, fmt.Errorf("inspect the copy of the event log: %w", err)
	} else if copied.Size() > maxFileBytes {
		return nil, fmt.Errorf("the event log has %d bytes, and an archive takes %d", copied.Size(), maxFileBytes)
	}
	content, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read the copy of the event log: %w", err)
	}
	return content, nil
}

func write(out io.Writer, recipients []age.Recipient, key ed25519.PrivateKey, manifest Manifest, contents [][]byte, log []byte) error {
	signed, err := json.Marshal(manifest)
	if err != nil {
		return fmt.Errorf("encode manifest: %w", err)
	}
	signature := base64.StdEncoding.EncodeToString(ed25519.Sign(key, append([]byte(signaturePurpose), signed...)))

	sealed, err := age.Encrypt(out, recipients...)
	if err != nil {
		return fmt.Errorf("encrypt archive: %w", err)
	}
	packed := gzip.NewWriter(sealed)
	archive := tar.NewWriter(packed)
	add := func(name string, content []byte) error {
		header := &tar.Header{Name: name, Mode: 0o600, Size: int64(len(content)), ModTime: manifest.TakenAt, Typeflag: tar.TypeReg}
		if err := archive.WriteHeader(header); err != nil {
			return err
		}
		_, err := archive.Write(content)
		return err
	}
	entries := []struct {
		name    string
		content []byte
	}{{manifestEntry, signed}, {signatureEntry, []byte(signature)}, {logEntry, log}}
	for i, content := range contents {
		entries = append(entries, struct {
			name    string
			content []byte
		}{filePrefix + "/" + strconv.Itoa(i), content})
	}
	for _, entry := range entries {
		if err := add(entry.name, entry.content); err != nil {
			return fmt.Errorf("pack %s: %w", entry.name, err)
		}
	}
	return errors.Join(archive.Close(), packed.Close(), sealed.Close())
}

// storeBinary keeps a program under its digest. One that is there already is read, because a
// file of the right name may be empty or damaged, and nobody would find out before the day it
// is needed.
func storeBinary(directory, path string) (Binary, error) {
	content, err := os.ReadFile(path)
	if err != nil {
		return Binary{}, fmt.Errorf("read binary: %w", err)
	}
	sum := sha256.Sum256(content)
	binary := Binary{Path: path, Size: int64(len(content)), SHA256: hex.EncodeToString(sum[:])}
	target := filepath.Join(directory, binary.Object())
	if _, err := readBinary(target, binary); err == nil {
		return binary, nil
	}
	err = fsutil.WriteAtomic(target, 0o600, func(file io.Writer) error {
		packed := gzip.NewWriter(file)
		if _, err := packed.Write(content); err != nil {
			return err
		}
		return packed.Close()
	})
	return binary, err
}

// readBinary unpacks a stored program and checks that it is the one an archive names.
func readBinary(object string, binary Binary) ([]byte, error) {
	file, err := os.Open(object)
	if err != nil {
		return nil, fmt.Errorf("open stored binary: %w", err)
	}
	defer file.Close()
	packed, err := gzip.NewReader(bufio.NewReader(file))
	if err != nil {
		return nil, fmt.Errorf("unpack stored binary: %w", err)
	}
	content, err := io.ReadAll(io.LimitReader(packed, binary.Size+1))
	if err != nil {
		return nil, fmt.Errorf("unpack stored binary: %w", err)
	}
	if sum := sha256.Sum256(content); hex.EncodeToString(sum[:]) != binary.SHA256 {
		return nil, fmt.Errorf("%s is not the program the archive names for %s", object, binary.Path)
	}
	return content, nil
}

// neededFile says which programs each archive in the directory needs. An archive says so
// itself, but only to somebody with the recovery key, and that is not on this machine.
const neededFile = "programs.json"

func readNeeded(directory string) map[string][]string {
	needed := make(map[string][]string)
	raw, err := os.ReadFile(filepath.Join(directory, neededFile))
	if err != nil || json.Unmarshal(raw, &needed) != nil || needed == nil {
		return map[string][]string{} // then nothing is known, and no program is removed
	}
	return needed
}

// noteNeeded writes down what a new archive needs, and forgets those that are gone.
func noteNeeded(directory, archive string, binaries []Binary) error {
	needed := readNeeded(directory)
	names, err := Archives(directory)
	if err != nil {
		return err
	}
	maps.DeleteFunc(needed, func(name string, _ []string) bool { return !slices.Contains(names, name) })
	objects := make([]string, len(binaries))
	for i, binary := range binaries {
		objects[i] = binary.Object()
	}
	needed[archive] = objects
	raw, err := json.MarshalIndent(needed, "", "  ")
	if err != nil {
		return err
	}
	if err := fsutil.WriteFileAtomic(filepath.Join(directory, neededFile), append(raw, '\n'), 0o600); err != nil {
		return fmt.Errorf("note what %s needs: %w", archive, err)
	}
	return nil
}

func noteCreated(config Config, receipt Receipt) error {
	return updateStatus(config, func(status *Status) { status.Created = receipt })
}

func updateStatus(config Config, change func(*Status)) error {
	status, err := ReadStatus(config.Status)
	if err != nil {
		return err
	}
	sent := make(map[string]Receipt, len(config.Send))
	for _, to := range config.Send {
		sent[to.Name] = status.Sent[to.Name]
	}
	status.Sent = sent
	change(&status)
	raw, err := json.MarshalIndent(status, "", "  ")
	if err != nil {
		return fmt.Errorf("encode recovery status: %w", err)
	}
	// The server reads it under another account. There is nothing secret in it.
	if err := fsutil.WriteFileAtomic(config.Status, append(raw, '\n'), 0o644); err != nil {
		return fmt.Errorf("write recovery status: %w", err)
	}
	return nil
}

// Archives lists the archives in a directory, oldest first.
func Archives(directory string) ([]string, error) {
	entries, err := os.ReadDir(directory)
	if err != nil {
		return nil, fmt.Errorf("list archives: %w", err)
	}
	var names []string
	for _, entry := range entries {
		if entry.Type().IsRegular() && ArchivePattern.MatchString(entry.Name()) {
			names = append(names, entry.Name())
		}
	}
	slices.SortFunc(names, func(a, b string) int { return strings.Compare(generationOf(a), generationOf(b)) })
	return names, nil
}

func generationOf(name string) string {
	if match := ArchivePattern.FindStringSubmatch(name); match != nil {
		return match[2]
	}
	return ""
}

// prune removes the archives and binaries that this machine has no more use for. The
// ones that were sent are somebody else's to keep.
func prune(config Config) error {
	names, err := Archives(config.Directory)
	if err != nil {
		return err
	}
	for len(names) > config.Keep {
		if err := os.Remove(filepath.Join(config.Directory, names[0])); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("remove old archive: %w", err)
		}
		names = names[1:]
	}
	// Every archive that stays keeps its programs, and not only the newest: an older one is
	// opened when that is damaged, and is of little use without the version that made it.
	needed, wanted := readNeeded(config.Directory), make(map[string]bool)
	for _, name := range names {
		objects, known := needed[name]
		if !known {
			return nil // an older version made it, and did not say
		}
		for _, object := range objects {
			wanted[object] = true
		}
	}
	objects, err := filepath.Glob(filepath.Join(config.Directory, "release-*.gz"))
	if err != nil {
		return err
	}
	for _, object := range objects {
		if name := filepath.Base(object); ObjectPattern.MatchString(name) && !wanted[name] {
			if err := os.Remove(object); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return fmt.Errorf("remove old binary: %w", err)
			}
		}
	}
	return nil
}
