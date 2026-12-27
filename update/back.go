package update

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"syscall"

	"github.com/arcbjorn/a4s/internal/fsutil"
)

// wayBack is what the version before needs to run again, in a directory of its own.
//
// It is on the disk before anything is replaced. A host that loses power in the middle of
// an update finds the record of it when it starts, and goes back.
type wayBack struct {
	Directory string `json:"directory"`
	From      string `json:"from"`
	To        string `json:"to"`
	// Files were there before, and Added are new with the release.
	Files []string `json:"files"`
	Added []string `json:"added,omitempty"`
	// Restarts are the services that use files of this update, beside server and node.
	Restarts []string `json:"restarts,omitempty"`
	Node     bool     `json:"node"`
	// History says where the parts of the history belong, by their name in the directory.
	// A file that was not there has an empty name and is removed on the way back.
	History      map[string]string `json:"history,omitempty"`
	NotThere     []string          `json:"not_there,omitempty"`
	GatewayAdmin string            `json:"gateway_admin,omitempty"`
	// Before is what was well, and has to be again. Attempt is that of the wish.
	Before  Baseline `json:"before,omitzero"`
	Attempt int      `json:"attempt,omitempty"`
	// Undoing says that the way back has begun, and why is known already.
	Undoing bool `json:"undoing,omitempty"`

	record string
}

// gatewayFile holds the configuration of the gateway, in the directory of a way back.
const gatewayFile = "gateway.json"

func (u Updater) recordFile() string    { return filepath.Join(u.State, "running.json") }
func (u Updater) backDirectory() string { return filepath.Join(u.State, "back") }

func (b *wayBack) save() error {
	raw, err := json.MarshalIndent(b, "", "  ")
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	return errors.Join(
		fsutil.WriteFileAtomic(filepath.Join(b.Directory, "record.json"), raw, 0o600),
		fsutil.WriteFileAtomic(b.record, raw, 0o600),
	)
}

func (u Updater) prepareBack(plan Plan, attempt int) (*wayBack, error) {
	directory := filepath.Join(u.backDirectory(), u.System.Now().UTC().Format("20060102T150405Z"))
	if err := os.MkdirAll(directory, 0o700); err != nil {
		return nil, err
	}
	back := &wayBack{Directory: directory, From: plan.From, To: plan.To, Node: plan.setup.node,
		GatewayAdmin: plan.setup.gatewayAdmin, Before: plan.before, Attempt: attempt, record: u.recordFile()}
	if err := back.saveGateway(plan.gateway); err != nil {
		return nil, err
	}
	for _, change := range plan.Changes {
		for _, target := range change.Files {
			present := filepath.Join(u.Root, target)
			if _, err := os.Stat(present); errors.Is(err, fs.ErrNotExist) {
				back.Added = append(back.Added, target)
				continue
			}
			if err := copyFile(present, filepath.Join(directory, "files", target)); err != nil {
				return nil, err
			}
			back.Files = append(back.Files, target)
		}
	}
	for _, unit := range plan.Restarts {
		if unit != u.Units.Server && unit != u.Units.Node {
			back.Restarts = append(back.Restarts, unit)
		}
	}
	return back, back.save()
}

// saveGateway keeps the configuration of the gateway, which has it in its memory only. There
// are the passwords of visitors in it, as a hash.
func (b *wayBack) saveGateway(config []byte) error {
	if len(hostsOf(config)) == 0 && b.savedGateway() != nil {
		return nil // one that has lost everything is nothing to go back to
	}
	return fsutil.WriteFileAtomic(filepath.Join(b.Directory, gatewayFile), config, 0o600)
}

func (b *wayBack) savedGateway() []byte {
	config, err := os.ReadFile(filepath.Join(b.Directory, gatewayFile))
	if err != nil || len(config) == 0 {
		return nil
	}
	return config
}

// saveHistory copies what the server and the node have written, while the server is
// stopped. An older version does not read a history that a newer one has changed.
func (b *wayBack) saveHistory(s setup) error {
	b.History = make(map[string]string)
	for name, from := range map[string]string{
		"events.log": s.eventLog, "events.log-wal": s.eventLog + "-wal", "events.log-shm": s.eventLog + "-shm",
		"anchor": s.anchor, "controller": s.controllerState,
	} {
		if from == "" {
			continue
		}
		if _, err := os.Stat(from); errors.Is(err, fs.ErrNotExist) {
			b.NotThere = append(b.NotThere, from)
			continue
		}
		if err := copyFile(from, filepath.Join(b.Directory, "history", name)); err != nil {
			return err
		}
		b.History[name] = from
	}
	return b.save()
}

// goBack undoes an update that did not come through, and says why.
func (u Updater) goBack(ctx context.Context, back *wayBack, why error) error {
	u.Logger.Warn("going back", "from", back.To, "to", back.From)
	u.hold(back, Failure{Error: why.Error()})
	if err := u.undo(ctx, back); err != nil {
		return fmt.Errorf("%s did not come through (%w), and %w", back.To, why, err)
	}
	return fmt.Errorf("%w (%s): %s did not come through: %w", ErrWentBack, back.From, back.To, why)
}

// hold keeps a version from being installed by itself again. It is on the disk before
// anything is undone: the version that runs after that reads it as well, and would
// otherwise begin all over.
func (u Updater) hold(back *wayBack, why Failure) {
	why.Version, why.Attempt, why.At = back.To, back.Attempt, u.System.Now().UTC()
	err := u.remember(func(status *Status) { status.Failed, status.Interrupted = &why, nil })
	if err != nil {
		// Going back matters more than remembering it.
		u.Logger.Error("cannot note that a version is held back", "version", back.To, "error", err)
	}
}

// undo puts everything back, and returns nil only when all that was well before is well
// again. That a service was started says little: a server that cannot read its history has
// been started, too.
func (u Updater) undo(ctx context.Context, back *wayBack) error {
	back.Undoing = true
	if err := back.save(); err != nil {
		return fmt.Errorf("%w: %w", ErrNotBack, err)
	}
	if err := u.putBack(ctx, back); err != nil {
		// The record stays, and the next run begins with this once more.
		return fmt.Errorf("%w: putting %s back failed: %w. The files are in %s", ErrNotBack, back.From, err, back.Directory)
	}
	// Everything is where it was. From here on the history grows again, and must not be
	// replaced a second time.
	if err := errors.Join(removeIfThere(u.recordFile()), removeIfThere(filepath.Join(u.State, "installed.json"))); err != nil {
		return fmt.Errorf("%w: %w", ErrNotBack, err)
	}
	s, err := u.readSetup(ctx)
	if err == nil {
		err = u.comeThrough(ctx, s, back.From, back.Before)
	}
	if err != nil {
		return fmt.Errorf("%w: %s runs from its own files and history again: %w. What was put back is in %s", ErrNotBack, back.From, err, back.Directory)
	}
	// It is used up. The next way back is the one of the update before.
	return os.RemoveAll(back.Directory)
}

func (u Updater) putBack(ctx context.Context, back *wayBack) error {
	units := []string{u.Units.Server}
	if back.Node {
		units = append(units, u.Units.Node)
	}
	if err := u.System.Systemctl(ctx, "stop", units...); err != nil {
		return err
	}
	for _, target := range back.Files {
		if err := install(filepath.Join(back.Directory, "files", target), filepath.Join(u.Root, target)); err != nil {
			return err
		}
	}
	for _, target := range back.Added {
		if err := os.Remove(filepath.Join(u.Root, target)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	// Without a copy of the history the update never got as far as to start the new version.
	if len(back.History) > 0 {
		for _, name := range back.NotThere {
			if err := os.Remove(name); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return err
			}
		}
		for name, to := range back.History {
			if err := copyFile(filepath.Join(back.Directory, "history", name), to); err != nil {
				return err
			}
		}
	}
	// One service that does not start is no reason to leave the others stopped.
	var failed error
	for _, unit := range back.Restarts {
		if unit != u.Units.Gateway {
			failed = errors.Join(failed, u.System.Systemctl(ctx, "restart", unit))
			continue
		}
		// The node brings the configuration as well, only later. Whether it is there in the end
		// is looked at after that.
		if err := u.restartGateway(ctx, back.GatewayAdmin, u.gatewayConfig(ctx, back)); err != nil {
			u.Logger.Warn("the gateway has not got its configuration back yet", "error", err)
		}
	}
	return errors.Join(failed, u.start(ctx, back.Node))
}

// gatewayConfig is what was saved, or what the gateway has now if an older version made
// this way back and saved none.
func (u Updater) gatewayConfig(ctx context.Context, back *wayBack) []byte {
	if saved := back.savedGateway(); saved != nil {
		return saved
	}
	if back.GatewayAdmin == "" || localAddress(back.GatewayAdmin) != nil {
		return nil
	}
	config, err := u.System.Get(ctx, "http://"+back.GatewayAdmin+"/config/")
	if err != nil {
		return nil
	}
	return config
}

// interruptions is how often an update to a version may be interrupted before it is held
// back. Once is a power cut. Twice may well be the update.
const interruptions = 2

// finish ends what was interrupted, by going back: what a new version did until then
// nobody has judged. It returns what it undid, and nil if there was nothing.
func (u Updater) finish(ctx context.Context) (*wayBack, error) {
	raw, err := os.ReadFile(u.recordFile())
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	back := &wayBack{record: u.recordFile()}
	if err := json.Unmarshal(raw, back); err != nil {
		return nil, fmt.Errorf("an update was interrupted, and its record cannot be read: %w", err)
	}
	u.Logger.Warn("an update was interrupted", "from", back.From, "to", back.To, "undoing", back.Undoing)
	if !back.Undoing {
		u.interrupted(back)
	}
	return back, u.undo(context.WithoutCancel(ctx), back)
}

func (u Updater) interrupted(back *wayBack) {
	times := 1
	err := u.remember(func(status *Status) {
		if last := status.Interrupted; last != nil && last.Version == back.To && last.Attempt == back.Attempt {
			times += last.Times
		}
		status.Interrupted = &Interruption{Version: back.To, Attempt: back.Attempt, Times: times}
	})
	if err != nil {
		u.Logger.Error("cannot note that an update was interrupted", "version", back.To, "error", err)
	}
	if times >= interruptions {
		u.hold(back, Failure{Error: fmt.Sprintf("the update was interrupted %d times", times)})
	}
}

// Rollback goes back to the version before the last update, together with its history:
// what was submitted, approved and decided since then is lost. The version it leaves is
// not installed by itself again.
func (u Updater) Rollback(ctx context.Context) (from, to string, err error) {
	unlock, err := u.lock()
	if err != nil {
		return "", "", err
	}
	defer unlock()
	// An update that was interrupted is undone, and that is the way back that was asked for.
	if back, err := u.finish(ctx); err != nil {
		return "", "", err
	} else if back != nil {
		u.hold(back, Failure{Error: "somebody went back from it", Chosen: true})
		return back.To, back.From, nil
	}
	running, err := u.Running(ctx)
	if err != nil {
		return "", "", err
	}
	back, err := u.wayFrom(running.String())
	if err != nil {
		return "", "", err
	}
	if err := u.sinceThen(ctx, back); err != nil {
		return "", "", err
	}
	u.hold(back, Failure{Error: "somebody went back from it", Chosen: true})
	return back.To, back.From, u.undo(context.WithoutCancel(ctx), back)
}

// wayFrom finds the last way back that leads from a version. There can be a later one: of an
// update that was undone and not as before after that, which is kept for a person to look at.
func (u Updater) wayFrom(version string) (*wayBack, error) {
	ways, err := u.ways()
	if err != nil {
		return nil, err
	}
	for _, directory := range slices.Backward(ways) {
		raw, err := os.ReadFile(filepath.Join(directory, "record.json"))
		if err != nil {
			return nil, err
		}
		back := &wayBack{record: u.recordFile()}
		if err := json.Unmarshal(raw, back); err != nil {
			return nil, err
		}
		if back.To == version {
			back.Undoing = false
			return back, nil
		}
	}
	return nil, fmt.Errorf("there is no way back from %s, which runs", version)
}

// sinceThen brings a way back up to date. Sites and goals have come and gone since the
// update: the gateway keeps what it has now, and what was taken away is not waited for.
// If the version that runs cannot be asked, then that may be why somebody goes back.
func (u Updater) sinceThen(ctx context.Context, back *wayBack) error {
	s, err := u.readSetup(ctx)
	if err != nil {
		return err
	}
	now, err := u.health(ctx, s)
	if err != nil {
		u.Logger.Warn("the version that runs does not say how it is", "error", err)
		return nil
	}
	well, config, err := u.baseline(ctx, s)
	if err != nil {
		u.Logger.Warn("the gateway does not say what it has", "error", err)
	} else if err := back.saveGateway(config); err != nil {
		return err
	}
	if len(back.Before.Goals)+len(back.Before.Nodes)+len(back.Before.Active) == 0 {
		back.Before = well // an older version made it, and noted nothing
		return nil
	}
	back.Before = back.Before.without(now, well.Hosts)
	return nil
}

func (u Updater) ways() ([]string, error) {
	ways, err := filepath.Glob(filepath.Join(u.backDirectory(), "*Z"))
	slices.Sort(ways)
	return ways, err
}

func (u Updater) pruneBack() error {
	ways, err := u.ways()
	if err != nil {
		return err
	}
	for len(ways) > keepBack {
		if err := os.RemoveAll(ways[0]); err != nil {
			return err
		}
		ways = ways[1:]
	}
	return nil
}

func removeIfThere(name string) error {
	if err := os.Remove(name); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// install replaces a program in one step. One that runs keeps the file it was started from.
func install(from, to string) error {
	if err := os.MkdirAll(filepath.Dir(to), 0o755); err != nil {
		return err
	}
	next := to + ".next"
	if err := copyFile(from, next); err != nil {
		return err
	}
	if err := os.Rename(next, to); err != nil {
		return err
	}
	return fsutil.SyncDir(filepath.Dir(to))
}

// copyFile copies a file with its owner and mode, and is done when it is on the disk.
func copyFile(from, to string) error {
	info, err := os.Stat(from)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(to), 0o700); err != nil {
		return err
	}
	source, err := os.Open(from)
	if err != nil {
		return err
	}
	defer source.Close()
	target, err := os.OpenFile(to, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	_, err = target.ReadFrom(source)
	if owner, ok := info.Sys().(*syscall.Stat_t); ok && os.Geteuid() == 0 {
		err = errors.Join(err, target.Chown(int(owner.Uid), int(owner.Gid)))
	}
	return errors.Join(err, target.Chmod(info.Mode().Perm()), target.Sync(), target.Close())
}

func chownAll(directory, name string) error {
	if name == "" || name == "root" || os.Geteuid() != 0 {
		return nil
	}
	account, err := user.Lookup(name)
	if err != nil {
		return err
	}
	uid, errUID := strconv.Atoi(account.Uid)
	gid, errGID := strconv.Atoi(account.Gid)
	if err := errors.Join(errUID, errGID); err != nil {
		return err
	}
	return filepath.WalkDir(directory, func(name string, _ fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		return os.Lchown(name, uid, gid)
	})
}
