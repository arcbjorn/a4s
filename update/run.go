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
	// Attempt is the one of the wish that was read last.
	Attempt int `json:"attempt,omitempty"`
	// Failed is a version that went back, and is not tried again by itself.
	Failed *Failure `json:"failed,omitempty"`
	// Interrupted is an update that did not get to its end, and is tried again.
	Interrupted *Interruption `json:"interrupted,omitempty"`
	// Proving is the version that the host which goes first is well with, and since when.
	Proving *Proof `json:"proving,omitempty"`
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
	// Chosen says that a person went back from it, which is nothing to warn about.
	Chosen bool `json:"chosen,omitempty"`
}

// Interruption counts how often the update to a version was cut off, by a host that lost
// power for example.
type Interruption struct {
	Version string `json:"version"`
	Attempt int    `json:"attempt,omitempty"`
	Times   int    `json:"times"`
}

// Proof is what was seen of a version on another host.
type Proof struct {
	Version string    `json:"version"`
	Since   time.Time `json:"since"`
}

// came notes that a version runs, and lets go of everything about the way to it.
func (s *Status) came(version string, at time.Time) {
	s.Running, s.Pending, s.UpdatedAt = version, "", at.UTC()
	s.Failed, s.Interrupted, s.Proving = nil, nil, nil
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

// remember changes what is noted, at once.
func (u Updater) remember(change func(*Status)) error {
	status, err := ReadStatus(filepath.Join(u.State, StatusFile))
	if err != nil {
		u.Logger.Warn("starting with a new status", "error", err)
	}
	change(&status)
	return u.note(status)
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
	if back, err := u.finish(ctx); err != nil {
		return err
	} else if back != nil {
		// That is enough for one run. Whether it is tried again is for the next.
		return u.remember(func(status *Status) {
			status.Running, status.CheckedAt = back.From, u.System.Now().UTC()
			status.Pending = fmt.Sprintf("the update to %s was interrupted, and %s runs again", back.To, back.From)
		})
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

	status.Attempt = wanted.Attempt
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
		status.Failed, status.Interrupted, status.Proving = nil, nil, nil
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
	if status.Pending = u.proven(ctx, wanted.After, status); status.Pending != "" {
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
	if _, err := u.apply(ctx, manifest, wanted.Attempt); err != nil {
		if errors.Is(err, ErrWentBack) || errors.Is(err, ErrNotBack) {
			status.Failed = &Failure{Version: status.Wanted, Attempt: wanted.Attempt, Error: err.Error(), At: u.System.Now().UTC()}
		}
		return err
	}
	status.came(status.Wanted, u.System.Now())
	return nil
}

// proven says what is missing until the host that goes first has shown that a version
// works, and nothing if it has. It is asked on every run, also outside of the window.
//
// Only what was seen from here counts. A host that cannot be asked proves nothing and loses
// nothing; one that is not well, or runs another version, begins again.
func (u Updater) proven(ctx context.Context, after *Promotion, status *Status) string {
	if after == nil {
		status.Proving = nil
		return ""
	}
	raw, err := u.System.Get(ctx, after.Metrics)
	if err != nil {
		return "the host that goes first cannot be asked: " + err.Error()
	}
	other, err := readHealth(raw)
	if err != nil {
		return "the host that goes first does not say how it is: " + err.Error()
	}
	missing := ""
	version, err := release.ParseVersion(other.version)
	switch unmet := those(other.goals, false); {
	case err != nil || version.String() != status.Wanted:
		missing = fmt.Sprintf("the host that goes first runs %s", other.version)
	case other.plain["a4s_update_failed"] != 0:
		missing = "the host that goes first went back from a version"
	case len(other.goals) == 0:
		missing = "the host that goes first reports no goals"
	case len(unmet) > 0:
		missing = fmt.Sprintf("the host that goes first does not meet %d of its goals", len(unmet))
	}
	if missing != "" {
		status.Proving = nil
		return missing
	}
	now := u.System.Now().UTC()
	if status.Proving == nil || status.Proving.Version != status.Wanted || status.Proving.Since.After(now) {
		status.Proving = &Proof{Version: status.Wanted, Since: now}
	}
	while, err := time.ParseDuration(after.For)
	if err != nil {
		return err.Error()
	}
	if seen := now.Sub(status.Proving.Since); seen < while {
		return fmt.Sprintf("the host that goes first has been well with %s for %s of %s", status.Wanted, seen.Round(time.Minute), while)
	}
	return ""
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
