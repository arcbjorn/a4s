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

	record string
}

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

func (u Updater) prepareBack(plan Plan) (*wayBack, error) {
	directory := filepath.Join(u.backDirectory(), u.System.Now().UTC().Format("20060102T150405Z"))
	if err := os.MkdirAll(directory, 0o700); err != nil {
		return nil, err
	}
	back := &wayBack{Directory: directory, From: plan.From, To: plan.To, Node: plan.setup.node,
		GatewayAdmin: plan.setup.gatewayAdmin, record: u.recordFile()}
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

// goBack puts everything back and says why. Only when that fails as well is there
// something for a person to do.
func (u Updater) goBack(ctx context.Context, back *wayBack, why error) error {
	u.Logger.Warn("going back", "from", back.To, "to", back.From)
	if err := u.putBack(ctx, back); err != nil {
		return fmt.Errorf("%s did not come through (%w), and going back to %s failed as well: %w. The files are in %s",
			back.To, why, back.From, err, back.Directory)
	}
	return fmt.Errorf("%w (%s): %s did not come through: %w", ErrWentBack, back.From, back.To, why)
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
	for _, unit := range back.Restarts {
		if unit == u.Units.Gateway {
			if err := u.restartGateway(ctx, back.GatewayAdmin); err != nil {
				return err
			}
			continue
		}
		if err := u.System.Systemctl(ctx, "restart", unit); err != nil {
			return err
		}
	}
	if err := u.start(ctx, back.Node); err != nil {
		return err
	}
	// It is used up. The next way back is the one of the update before.
	return errors.Join(removeIfThere(u.recordFile()), removeIfThere(filepath.Join(u.State, "installed.json")),
		os.RemoveAll(back.Directory))
}

// finish ends an update that was interrupted, by going back. What the new version did
// until then nobody has judged.
func (u Updater) finish(ctx context.Context) error {
	raw, err := os.ReadFile(u.recordFile())
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	back := &wayBack{record: u.recordFile()}
	if err := json.Unmarshal(raw, back); err != nil {
		return fmt.Errorf("an update was interrupted, and its record cannot be read: %w", err)
	}
	u.Logger.Warn("an update was interrupted", "from", back.From, "to", back.To)
	return u.putBack(context.WithoutCancel(ctx), back)
}

// Rollback goes back to the version before the last update, together with its history:
// what was submitted, approved and decided since then is lost.
func (u Updater) Rollback(ctx context.Context) (from, to string, err error) {
	unlock, err := u.lock()
	if err != nil {
		return "", "", err
	}
	defer unlock()
	if err := u.finish(ctx); err != nil {
		return "", "", err
	}
	ways, err := u.ways()
	if err != nil {
		return "", "", err
	}
	if len(ways) == 0 {
		return "", "", errors.New("there is no version to go back to")
	}
	newest := ways[len(ways)-1]
	raw, err := os.ReadFile(filepath.Join(newest, "record.json"))
	if err != nil {
		return "", "", err
	}
	back := &wayBack{record: u.recordFile()}
	if err := json.Unmarshal(raw, back); err != nil {
		return "", "", err
	}
	running, err := u.Running(ctx)
	if err != nil {
		return "", "", err
	}
	if running.String() != back.To {
		return "", "", fmt.Errorf("the last way back leads from %s, and %s runs", back.To, running)
	}
	return back.To, back.From, u.putBack(context.WithoutCancel(ctx), back)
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
