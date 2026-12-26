package eventlog

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/arcbjorn/a4s/control"
	"github.com/arcbjorn/a4s/internal/fsutil"
)

// Epoch returns which controller this history belongs to now.
func (f *File) Epoch() (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.db == nil {
		return "", errors.New("event log is closed")
	}
	records, err := f.readRecords()
	if err != nil {
		return "", err
	}
	for i := len(records) - 1; i >= 0; i-- {
		if records[i].Event.Type == control.EventEpochStarted {
			return records[i].Event.Epoch, nil
		}
	}
	return "", nil
}

// EpochAt returns the epoch of the event log at a path, and none where there is no log.
func EpochAt(path string) (string, error) {
	if _, err := os.Lstat(path); errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	log, err := OpenReader(path)
	if err != nil {
		return "", err
	}
	defer log.Close()
	return log.Epoch()
}

// CheckUnused reports an error if a server is running on the event log at a path.
func CheckUnused(path string) error {
	if _, err := os.Lstat(path); errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	lock, err := lockWriter(path)
	if err != nil {
		return err
	}
	return lock.Close()
}

// TakeOver starts a new epoch in this history.
//
// It belongs to every way in which a second copy of a history can come to life: a
// restored backup and a promoted standby. Without it nothing would keep the controller
// that wrote the first copy from going on beside the new one.
//
// The new epoch comes after the one in this history, and after those that the caller has
// seen elsewhere. A backup that is restored in place of another restored one knows
// nothing of the epoch that one began, and nodes that have served it would refuse a
// second one with the same number.
func (f *File) TakeOver(actor, reason string, at time.Time, seen ...string) (string, error) {
	current, err := f.Epoch()
	if err != nil {
		return "", err
	}
	for _, epoch := range seen {
		if control.EpochNumber(epoch) > control.EpochNumber(current) {
			current = epoch
		}
	}
	next, err := control.NextEpoch(current)
	if err != nil {
		return "", err
	}
	if _, err := f.AppendNext(control.EpochStarted(next, actor, reason, at)); err != nil {
		return "", fmt.Errorf("record the new epoch: %w", err)
	}
	if err := unmarkReplica(f.path); err != nil {
		return "", err
	}
	return next, nil
}

// ErrReplica says that a history follows another controller's.
var ErrReplica = errors.New("this event log is the replica of a standby")

func replicaMark(path string) string { return path + ".replica" }

// MarkReplica notes beside a log that it is a standby's. A server does not start on it
// until somebody has taken control over.
func MarkReplica(path string) error {
	if _, err := os.Lstat(replicaMark(path)); err == nil {
		return nil
	}
	note := "This event log follows another controller. a4s takeover makes it the one that is in control.\n"
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return fmt.Errorf("create event log directory: %w", err)
	}
	if err := fsutil.WriteFileAtomic(replicaMark(path), []byte(note), 0o600); err != nil {
		return fmt.Errorf("mark the replica: %w", err)
	}
	return nil
}

// CheckNotReplica refuses a log that nobody has taken over yet.
func CheckNotReplica(path string) error {
	if _, err := os.Lstat(replicaMark(path)); err == nil {
		return fmt.Errorf("%w; run a4s takeover on it first, once the other controller is stopped", ErrReplica)
	}
	return nil
}

func unmarkReplica(path string) error {
	if err := os.Remove(replicaMark(path)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("unmark the replica: %w", err)
	}
	return nil
}
