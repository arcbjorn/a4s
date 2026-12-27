package recovery

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/arcbjorn/a4s/internal/fsutil"
)

// Taking archives to another machine.
//
// The other side is this program again, started by sshd for one key and nothing else
// (a forced command). It can be asked to take a file, to name what it has, and to hand a
// file out. It cannot be asked to delete or to replace one. So whoever gets hold of the
// controller can add archives and never take one away, and how long they are kept is
// decided over there.

// request is one line, followed by the file for a put.
type request struct {
	Op     string `json:"op"`
	Name   string `json:"name,omitempty"`
	Size   int64  `json:"size,omitempty"`
	SHA256 string `json:"sha256,omitempty"`
}

// reply is one line, followed by the file for a get.
type reply struct {
	Error string `json:"error,omitempty"`
	// Found says whether there is such a file. SHA256 was computed from what is on the
	// disk now, not remembered from when it came.
	Found    bool      `json:"found,omitempty"`
	Name     string    `json:"name,omitempty"`
	Size     int64     `json:"size,omitempty"`
	SHA256   string    `json:"sha256,omitempty"`
	StoredAt time.Time `json:"stored_at,omitzero"`
}

const (
	opPut    = "put"
	opHave   = "have"
	opLatest = "latest"
	opGet    = "get"
)

// Receiver keeps what one controller sends.
type Receiver struct {
	Directory string
	// Keep is how many of the newest archives stay, and KeepDays for how many days the
	// first one of each day does. Days are counted by when an archive came, so that
	// nobody can push older ones out by sending many with a later name.
	Keep, KeepDays int
	// MaxBytes bounds one file, and MaxTotal everything here.
	MaxBytes, MaxTotal int64
	Now                func() time.Time
}

// Serve answers one connection until it is closed.
func (r Receiver) Serve(in io.Reader, out io.Writer) error {
	if r.Keep < 1 {
		return errors.New("keep has to be at least 1")
	}
	if err := os.MkdirAll(r.Directory, 0o700); err != nil {
		return fmt.Errorf("create receiving directory: %w", err)
	}
	reader, answer := bufio.NewReader(in), json.NewEncoder(out)
	for {
		line, err := readLine(reader)
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		var asked request
		if err := json.Unmarshal(line, &asked); err != nil {
			return errors.Join(errors.New("the request is not one"), answer.Encode(reply{Error: "malformed request"}))
		}
		switch asked.Op {
		case opPut:
			stored, err := r.put(asked, reader)
			if err != nil {
				// What is left of the file would be read as the next request.
				return errors.Join(err, answer.Encode(reply{Error: err.Error()}))
			}
			if err := answer.Encode(stored); err != nil {
				return err
			}
		case opHave, opLatest:
			found, err := r.look(asked)
			if err != nil {
				found = reply{Error: err.Error()}
			}
			if err := answer.Encode(found); err != nil {
				return err
			}
		case opGet:
			if err := r.get(asked, out, answer); err != nil {
				return err
			}
		default:
			return errors.Join(fmt.Errorf("unknown request %q", asked.Op), answer.Encode(reply{Error: "unknown request"}))
		}
	}
}

// readLine reads one request, which is far shorter than this.
func readLine(reader *bufio.Reader) ([]byte, error) {
	line, err := reader.ReadSlice('\n')
	if err == io.EOF && len(line) == 0 {
		return nil, io.EOF
	}
	if err != nil {
		return nil, fmt.Errorf("read request: %w", err)
	}
	return bytes.Clone(line), nil
}

func (r Receiver) put(asked request, in io.Reader) (reply, error) {
	if !ObjectPattern.MatchString(asked.Name) {
		return reply{}, errors.New("this is not the name of an archive or a binary")
	}
	if asked.Size < 1 || asked.Size > r.MaxBytes {
		return reply{}, fmt.Errorf("a file may have %d bytes, and this one has %d", r.MaxBytes, asked.Size)
	}
	if generation := generationOf(asked.Name); generation != "" {
		at, err := time.Parse(generationFormat, generation)
		if err != nil || at.After(r.Now().Add(10*time.Minute)) {
			return reply{}, errors.New("the archive is named after a time that has not come")
		}
	}
	// Before the space is counted, or a machine that is full would stay so.
	if err := r.prune(); err != nil {
		return reply{}, err
	}
	used, programs, err := r.used()
	if err != nil {
		return reply{}, err
	}
	if used+asked.Size > r.MaxTotal {
		return reply{}, fmt.Errorf("%d bytes are in use of %d", used, r.MaxTotal)
	}
	if isProgram(asked.Name) && programs+asked.Size > r.MaxTotal/2 {
		// Without room for the program of today, those of old archives have to go.
		if err := r.prunePrograms(r.Now().AddDate(0, 0, -r.KeepDays)); err != nil {
			return reply{}, err
		}
		if _, programs, err = r.used(); err != nil {
			return reply{}, err
		}
	}
	if isProgram(asked.Name) && programs+asked.Size > r.MaxTotal/2 {
		return reply{}, fmt.Errorf("programs take %d bytes, and may take half of %d", programs, r.MaxTotal)
	}
	path := filepath.Join(r.Directory, asked.Name)
	if _, err := os.Lstat(path); err == nil {
		// Sent before, and the answer was lost. It is never written over.
		if _, err := io.CopyN(io.Discard, in, asked.Size); err != nil {
			return reply{}, fmt.Errorf("receive %s: %w", asked.Name, err)
		}
		stored, err := inspect(path)
		if err == nil && stored.SHA256 != asked.SHA256 {
			err = fmt.Errorf("there is another file named %s", asked.Name)
		}
		return stored, err
	}
	err = fsutil.WriteAtomic(path, 0o400, func(file io.Writer) error {
		digest := sha256.New()
		if _, err := io.CopyN(io.MultiWriter(file, digest), in, asked.Size); err != nil {
			return err
		}
		if hexDigest(digest) != asked.SHA256 {
			return errors.New("it arrived damaged")
		}
		return nil
	})
	if err != nil {
		return reply{}, fmt.Errorf("receive %s: %w", asked.Name, err)
	}
	stored, err := inspect(path)
	if err != nil {
		return reply{}, err
	}
	if stored.SHA256 != asked.SHA256 {
		return reply{}, fmt.Errorf("%s reads back damaged", asked.Name)
	}
	return stored, r.prune()
}

func (r Receiver) look(asked request) (reply, error) {
	name := asked.Name
	if asked.Op == opLatest {
		names, err := Archives(r.Directory)
		if err != nil || len(names) == 0 {
			return reply{}, err
		}
		name = names[len(names)-1]
	}
	if !ObjectPattern.MatchString(name) {
		return reply{}, errors.New("this is not the name of an archive or a binary")
	}
	path := filepath.Join(r.Directory, name)
	found, err := inspect(path)
	if errors.Is(err, fs.ErrNotExist) {
		return reply{}, nil
	}
	if err == nil && asked.Op == opHave && isProgram(name) {
		// A sender asks for each program it still uses, which keeps that from being pruned.
		if err := os.Chtimes(path, r.Now(), r.Now()); err != nil {
			return reply{}, fmt.Errorf("note that %s is in use: %w", name, err)
		}
	}
	return found, err
}

// isProgram tells the programs from the archives.
func isProgram(name string) bool { return strings.HasPrefix(name, "release-") }

func (r Receiver) get(asked request, out io.Writer, answer *json.Encoder) error {
	found, err := r.look(request{Op: opHave, Name: asked.Name})
	if err != nil {
		return answer.Encode(reply{Error: err.Error()})
	}
	if err := answer.Encode(found); err != nil || !found.Found {
		return err
	}
	file, err := os.Open(filepath.Join(r.Directory, asked.Name))
	if err != nil {
		return err
	}
	defer file.Close()
	_, err = io.CopyN(out, file, found.Size)
	return err
}

// inspect reads a stored file back from the disk.
func inspect(path string) (reply, error) {
	file, err := os.Open(path)
	if err != nil {
		return reply{}, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return reply{}, err
	}
	digest := sha256.New()
	size, err := io.Copy(digest, file)
	if err != nil {
		return reply{}, fmt.Errorf("read %s back: %w", filepath.Base(path), err)
	}
	return reply{Found: true, Name: filepath.Base(path), Size: size, SHA256: hexDigest(digest), StoredAt: info.ModTime().UTC()}, nil
}

func hexDigest(digest hash.Hash) string { return hex.EncodeToString(digest.Sum(nil)) }

// used returns how much is stored here, and how much of that are programs.
func (r Receiver) used() (total, programs int64, err error) {
	entries, err := os.ReadDir(r.Directory)
	if err != nil {
		return 0, 0, fmt.Errorf("list received files: %w", err)
	}
	for _, entry := range entries {
		if info, err := entry.Info(); err == nil && info.Mode().IsRegular() {
			total += info.Size()
			if isProgram(entry.Name()) {
				programs += info.Size()
			}
		}
	}
	return total, programs, nil
}

// keptPrograms is how many of the latest programs stay however old they are.
const keptPrograms = 3

// prunePrograms removes the ones that no sender has asked for since a time. Which archive
// needs which one cannot be read here, but a sender asks for a program whenever it sends an
// archive that needs it. So one that was last asked for before the oldest archive came is
// needed by none.
func (r Receiver) prunePrograms(oldest time.Time) error {
	entries, err := os.ReadDir(r.Directory)
	if err != nil {
		return fmt.Errorf("list received files: %w", err)
	}
	var programs []fs.FileInfo
	for _, entry := range entries {
		if info, err := entry.Info(); err == nil && info.Mode().IsRegular() && isProgram(entry.Name()) {
			programs = append(programs, info)
		}
	}
	slices.SortFunc(programs, func(a, b fs.FileInfo) int { return b.ModTime().Compare(a.ModTime()) })
	for _, info := range programs[min(len(programs), keptPrograms):] {
		if info.ModTime().After(oldest) {
			continue
		}
		if err := os.Remove(filepath.Join(r.Directory, info.Name())); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("remove old program: %w", err)
		}
	}
	return nil
}

// prune applies this machine's own rule.
func (r Receiver) prune() error {
	names, err := Archives(r.Directory)
	if err != nil {
		return err
	}
	type kept struct {
		name string
		came time.Time
	}
	archives := make([]kept, 0, len(names))
	for _, name := range names {
		info, err := os.Lstat(filepath.Join(r.Directory, name))
		if err != nil {
			return fmt.Errorf("inspect received archive: %w", err)
		}
		archives = append(archives, kept{name, info.ModTime().UTC()})
	}
	slices.SortStableFunc(archives, func(a, b kept) int { return a.came.Compare(b.came) })
	first := make(map[string]bool)
	oldest, needs := r.Now().UTC().AddDate(0, 0, -r.KeepDays), r.Now()
	for i, archive := range archives {
		day := archive.came.Format(time.DateOnly)
		daily := !first[day] && archive.came.After(oldest)
		first[day] = true
		if daily || i >= len(archives)-r.Keep {
			if archive.came.Before(needs) {
				needs = archive.came
			}
			continue
		}
		if err := os.Remove(filepath.Join(r.Directory, archive.name)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("remove old archive: %w", err)
		}
	}
	// A program is sent right before its archive. A day is more than any upload takes.
	return r.prunePrograms(needs.Add(-24 * time.Hour))
}

// Connection is one to a receiver.
type Connection struct {
	in     io.WriteCloser
	out    *bufio.Reader
	finish func() error
}

// Dial starts ssh to a destination.
//
// The arguments are fixed, and the names in them were checked, so nothing in a
// configuration can become an option. The host key has to be known already: an archive is
// encrypted, but one that somebody else took is not a backup.
func Dial(ctx context.Context, to Destination) (*Connection, error) {
	command := exec.CommandContext(ctx, "ssh", "-T",
		"-o", "BatchMode=yes", "-o", "StrictHostKeyChecking=yes", "-o", "IdentitiesOnly=yes",
		"-o", "ConnectTimeout=15", "-o", "ServerAliveInterval=15", "-o", "ServerAliveCountMax=3",
		"-o", "UserKnownHostsFile="+to.KnownHosts, "-i", to.Identity, "-p", strconv.Itoa(to.Port),
		"--", to.User+"@"+to.Host, "a4s-recovery")
	var complaint bytes.Buffer
	command.Stderr = &complaint
	in, err := command.StdinPipe()
	if err != nil {
		return nil, err
	}
	out, err := command.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := command.Start(); err != nil {
		return nil, fmt.Errorf("start ssh: %w", err)
	}
	return NewConnection(in, out, func() error {
		if err := command.Wait(); err != nil {
			return fmt.Errorf("ssh to %s: %w: %s", to.Host, err, strings.TrimSpace(complaint.String()))
		}
		return nil
	}), nil
}

// NewConnection speaks to a receiver over any pair of streams.
func NewConnection(in io.WriteCloser, out io.Reader, finish func() error) *Connection {
	return &Connection{in: in, out: bufio.NewReader(out), finish: finish}
}

// Close ends the connection and reports how the other side ended.
func (c *Connection) Close() error {
	err := c.in.Close()
	return errors.Join(err, c.finish())
}

func (c *Connection) ask(asked request, file io.Reader) (reply, error) {
	line, err := json.Marshal(asked)
	if err != nil {
		return reply{}, err
	}
	if _, err = c.in.Write(append(line, '\n')); err == nil && file != nil {
		_, err = io.CopyN(c.in, file, asked.Size)
	}
	// A receiver that refuses says why and hangs up, so its answer is worth more than
	// the broken pipe.
	answered, readErr := readLine(c.out)
	if readErr != nil {
		return reply{}, errors.Join(err, fmt.Errorf("no answer from the receiver: %w", readErr))
	}
	var got reply
	if err := json.Unmarshal(answered, &got); err != nil {
		return reply{}, fmt.Errorf("decode the receiver's answer: %w", err)
	}
	if got.Error != "" {
		return reply{}, fmt.Errorf("the receiver refused: %s", got.Error)
	}
	return got, err
}

// Put sends one file and checks what the receiver has read back from its disk.
func (c *Connection) Put(path string) (Receipt, error) {
	local, err := inspect(path)
	if err != nil {
		return Receipt{}, fmt.Errorf("read %s: %w", path, err)
	}
	file, err := os.Open(path)
	if err != nil {
		return Receipt{}, err
	}
	defer file.Close()
	stored, err := c.ask(request{Op: opPut, Name: local.Name, Size: local.Size, SHA256: local.SHA256}, file)
	if err != nil {
		return Receipt{}, err
	}
	if stored.SHA256 != local.SHA256 || stored.Size != local.Size {
		return Receipt{}, fmt.Errorf("the receiver has something else under the name %s", local.Name)
	}
	receipt := Receipt{Name: local.Name, SHA256: local.SHA256, Bytes: local.Size}
	receipt.TakenAt, _ = time.Parse(generationFormat, generationOf(local.Name))
	return receipt, nil
}

// Have reports whether the receiver has a file.
func (c *Connection) Have(name string) (bool, error) {
	found, err := c.ask(request{Op: opHave, Name: name}, nil)
	return found.Found, err
}

// Fetch gets a file by name, and the newest archive if the name is empty. It returns
// where that was written.
func (c *Connection) Fetch(name, directory string) (string, error) {
	if name == "" {
		latest, err := c.ask(request{Op: opLatest}, nil)
		if err != nil {
			return "", err
		}
		if !latest.Found {
			return "", errors.New("the receiver has no archive")
		}
		name = latest.Name
	}
	if !ObjectPattern.MatchString(name) {
		return "", fmt.Errorf("%q is not the name of an archive or a binary", name)
	}
	found, err := c.ask(request{Op: opGet, Name: name}, nil)
	if err != nil {
		return "", err
	}
	if !found.Found || found.Size < 1 {
		return "", fmt.Errorf("the receiver does not have %s", name)
	}
	path := filepath.Join(directory, name)
	err = fsutil.WriteAtomic(path, 0o600, func(file io.Writer) error {
		digest := sha256.New()
		if _, err := io.CopyN(io.MultiWriter(file, digest), c.out, found.Size); err != nil {
			return err
		}
		if hexDigest(digest) != found.SHA256 {
			return errors.New("it arrived damaged")
		}
		return nil
	})
	if err != nil {
		return "", fmt.Errorf("fetch %s: %w", name, err)
	}
	return path, nil
}

// Send takes every archive that a destination does not have yet to each of them, the
// newest first, and the binaries they need. One that cannot be reached does not keep the
// others from getting theirs.
func Send(ctx context.Context, config Config) error {
	names, err := Archives(config.Directory)
	if err != nil {
		return err
	}
	if len(names) == 0 {
		return errors.New("there is no archive to send")
	}
	slices.Reverse(names)
	objects, err := filepath.Glob(filepath.Join(config.Directory, "release-*.gz"))
	if err != nil {
		return err
	}
	var failures []error
	for _, to := range config.Send {
		if err := sendTo(ctx, config, to, names, objects); err != nil {
			failures = append(failures, fmt.Errorf("send to %q: %w", to.Name, err))
		}
	}
	return errors.Join(failures...)
}

func sendTo(ctx context.Context, config Config, to Destination, archives, objects []string) (err error) {
	connection, err := Dial(ctx, to)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, connection.Close()) }()
	// The binaries first: an archive whose program is missing cannot be started from.
	for _, object := range objects {
		if have, err := connection.Have(filepath.Base(object)); err != nil {
			return err
		} else if !have {
			if _, err := connection.Put(object); err != nil {
				return err
			}
		}
	}
	for i, name := range archives {
		have, err := connection.Have(name)
		if err != nil {
			return err
		}
		if have && i > 0 {
			continue
		}
		// The newest one is sent again even if it is there. It is not written over, but
		// read back and compared.
		receipt, err := connection.Put(filepath.Join(config.Directory, name))
		if err != nil {
			return err
		}
		if i == 0 {
			if err := updateStatus(config, func(status *Status) { status.Sent[to.Name] = receipt }); err != nil {
				return err
			}
		}
	}
	return nil
}
