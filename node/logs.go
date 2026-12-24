package node

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// Defaults for allocation logs: at most 40 MiB for one allocation.
const (
	DefaultLogBytes = 10 << 20
	DefaultLogKeep  = 3
)

// LogRotator keeps allocation logs from filling the disk.
//
// The container runtime's shim holds each log open for as long as the task
// runs, so a log cannot be renamed away from it. It is copied and then cut to
// nothing instead. The shim opens the file for appending, so its next write
// lands at the new end. Lines written between the copy and the cut are lost;
// that is a moment, once per rotation, and the alternative is another process
// per container that has to outlive this one.
type LogRotator struct {
	Dir      string
	MaxBytes int64
	Keep     int
}

// Rotate handles every log over the limit. One that fails does not stop the
// others.
func (l LogRotator) Rotate() error {
	if l.Dir == "" || l.MaxBytes <= 0 {
		return nil
	}
	entries, err := os.ReadDir(l.Dir)
	if err != nil {
		return fmt.Errorf("list allocation logs: %w", err)
	}
	var failures []error
	for _, entry := range entries {
		if !entry.Type().IsRegular() || !strings.HasSuffix(entry.Name(), ".log") {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			// Gone since the listing.
			continue
		}
		if info.Size() <= l.MaxBytes {
			continue
		}
		if err := l.rotate(filepath.Join(l.Dir, entry.Name())); err != nil {
			failures = append(failures, err)
		}
	}
	return errors.Join(failures...)
}

func (l LogRotator) rotate(path string) error {
	numbered := func(n int) string { return fmt.Sprintf("%s.%d", path, n) }
	for n := l.Keep; n > 1; n-- {
		if err := os.Rename(numbered(n-1), numbered(n)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("rotate log: %w", err)
		}
	}
	if l.Keep > 0 {
		if err := copyLog(path, numbered(1)); err != nil {
			return err
		}
	}
	if err := os.Truncate(path, 0); err != nil {
		return fmt.Errorf("rotate log: %w", err)
	}
	return nil
}

func copyLog(from, to string) error {
	source, err := os.Open(from)
	if err != nil {
		return fmt.Errorf("rotate log: %w", err)
	}
	defer source.Close()
	target, err := os.OpenFile(to, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o640)
	if err != nil {
		return fmt.Errorf("rotate log: %w", err)
	}
	_, err = io.Copy(target, source)
	if closeErr := target.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		// The log is only cut once its copy is complete.
		return fmt.Errorf("copy log: %w", err)
	}
	return nil
}
