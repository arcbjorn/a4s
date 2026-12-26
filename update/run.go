package update

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"github.com/arcbjorn/a4s/internal/fsutil"
	"github.com/arcbjorn/a4s/release"
)

// Status is how a host stands with the release it should run. Everybody on it may read it.
type Status struct {
	Running string `json:"running,omitempty"`
	// Wanted is the version that the wish comes down to, and Pending why it does not run yet.
	Wanted  string `json:"wanted,omitempty"`
	Pending string `json:"pending,omitempty"`
	// Newest is the newest release there is, looked up once a day, and Security says that it
	// closes a known hole.
	Newest   string    `json:"newest,omitempty"`
	Security bool      `json:"security,omitempty"`
	LookedAt time.Time `json:"looked_at,omitzero"`
	// Failed is a version that went back, and is not tried again by itself.
	Failed *Failure `json:"failed,omitempty"`
	// CheckedAt is the last time that all of this could be told, and Updated the last update.
	CheckedAt time.Time `json:"checked_at,omitzero"`
	UpdatedAt time.Time `json:"updated_at,omitzero"`
}

// Failure is an update that did not come through.
type Failure struct {
	Version string    `json:"version"`
	Attempt int       `json:"attempt,omitempty"`
	Error   string    `json:"error"`
	At      time.Time `json:"at"`
}

// StatusFile is where the status of an updater is, below its state directory.
const StatusFile = "status.json"

// ReadStatus reads what an updater noted. One that never ran has noted nothing.
func ReadStatus(name string) (Status, error) {
	var status Status
	raw, err := os.ReadFile(name)
	if errors.Is(err, fs.ErrNotExist) {
		return status, nil
	}
	if err == nil {
		err = json.Unmarshal(raw, &status)
	}
	if err != nil {
		return Status{}, fmt.Errorf("read update status: %w", err)
	}
	return status, nil
}

func (u Updater) note(status Status) error {
	raw, err := json.MarshalIndent(status, "", "  ")
	if err != nil {
		return err
	}
	return fsutil.WriteFileAtomic(filepath.Join(u.State, StatusFile), append(raw, '\n'), 0o644)
}

// lookEvery is how often the newest release is looked up for a host that stays on one
// version, only to say that there is a later one.
const lookEvery = 24 * time.Hour

// Run brings the host to the wanted release, once. It is made to be started again and
// again: most of the time there is nothing to do, and then it asks nobody anything.
//
// The file with the wish is written by the server, which has fewer rights than this.
func (u Updater) Run(ctx context.Context, wantedFile string) error {
	unlock, err := u.lock()
	if err != nil {
		return err
	}
	defer unlock()
	if err := u.finish(ctx); err != nil {
		return err
	}
	status, err := ReadStatus(filepath.Join(u.State, StatusFile))
	if err != nil {
		u.Logger.Warn("starting with a new status", "error", err)
	}
	err = u.run(ctx, wantedFile, &status)
	if err == nil {
		status.CheckedAt = u.System.Now().UTC()
	} else {
		status.Pending = err.Error()
	}
	return errors.Join(err, u.note(status))
}

func (u Updater) run(ctx context.Context, wantedFile string, status *Status) error {
	running, err := u.Running(ctx)
	if err != nil {
		return err
	}
	status.Running, status.Wanted, status.Pending = running.String(), "", ""
	raw, err := readUntrusted(wantedFile)
	if errors.Is(err, fs.ErrNotExist) {
		status.Failed = nil
		return u.look(ctx, status)
	}
	if err != nil {
		return err
	}
	wanted, err := ParseWanted(raw)
	if err != nil {
		return err
	}

	if wanted.Channel != "" {
		status.LookedAt = time.Time{}
	}
	if err := u.look(ctx, status); err != nil {
		// Without the newest release a host with a fixed version still knows what to do.
		if wanted.Channel != "" {
			return err
		}
		u.Logger.Warn("cannot look for a newer release", "error", err)
	}
	status.Wanted = cmp.Or(wanted.Version, status.Newest)
	to, err := release.ParseVersion(status.Wanted)
	if err != nil {
		return err
	}
	if to.Compare(running) == 0 {
		status.Failed = nil
		return nil
	}
	if to.Compare(running) < 0 {
		status.Pending = fmt.Sprintf("%s is older than %s, which runs; a4s update rollback goes back", to, running)
		return nil
	}
	if failed := status.Failed; failed != nil && failed.Version == status.Wanted && failed.Attempt >= wanted.Attempt {
		status.Pending = "it went back before, and is tried again when the attempt is raised: " + failed.Error
		return nil
	}
	if !wanted.Window.Open(u.System.Now()) {
		status.Pending = "it waits for the window"
		return nil
	}

	manifest, err := u.Source.Version(ctx, status.Wanted)
	if err != nil {
		return err
	}
	if _, err := u.apply(ctx, manifest); err != nil {
		if errors.Is(err, ErrWentBack) {
			status.Failed = &Failure{Version: status.Wanted, Attempt: wanted.Attempt, Error: err.Error(), At: u.System.Now().UTC()}
		}
		return err
	}
	status.Running, status.Failed, status.UpdatedAt = status.Wanted, nil, u.System.Now().UTC()
	return nil
}

func (u Updater) look(ctx context.Context, status *Status) error {
	if since := u.System.Now().Sub(status.LookedAt); since >= 0 && since < lookEvery {
		return nil
	}
	newest, err := u.Source.Newest(ctx)
	if err != nil {
		return err
	}
	// A server that holds an old release up as the newest one must not make this host
	// forget that it saw a later one.
	if known, err := release.ParseVersion(status.Newest); err == nil {
		if offered, err := release.ParseVersion(newest.Version); err != nil || offered.Compare(known) < 0 {
			return fmt.Errorf("the newest release is said to be %s, and there was %s before", newest.Version, status.Newest)
		}
	}
	status.Newest, status.Security, status.LookedAt = newest.Version, newest.Security, u.System.Now().UTC()
	return nil
}

// readUntrusted reads a small regular file that somebody with fewer rights wrote. It does
// not follow a link, which could point at a file that only this process may read, and does
// not wait at a pipe.
func readUntrusted(name string) ([]byte, error) {
	file, err := os.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a file", name)
	}
	return io.ReadAll(io.LimitReader(file, 16<<10+1))
}
