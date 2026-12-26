package node

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/arcbjorn/a4s/control"
)

// Usage is what one container takes from this host. A copy in the short form is one.
type Usage struct {
	// Measured says that the copy runs and that the kernel was asked about it.
	Measured bool
	// MemoryBytes is what its processes take and the files they keep using, and LimitBytes
	// what they may. Zero is no limit. Files in the cache that nobody has asked for again
	// are left out: the kernel drops them when it needs the room, so a copy that reads a
	// large file once would look as if it was about to be ended.
	MemoryBytes, LimitBytes int64
	// OOMKills counts the processes the kernel ended because of that limit, since the
	// copy was started.
	OOMKills int64
	// Restarts counts how often this node has started the copy again by itself.
	Restarts int
}

// UsageReader finds out what the copies on this node use. It asks the kernel and changes
// nothing.
type UsageReader struct {
	runtime *ContainerRuntime
	desired *DesiredState
	// proc and cgroups are where the kernel's files are. Only a test has others.
	proc, cgroups string
}

func NewUsageReader(runtime *ContainerRuntime, desired *DesiredState) *UsageReader {
	return &UsageReader{runtime: runtime, desired: desired, proc: "/proc", cgroups: "/sys/fs/cgroup"}
}

// Read returns the usage of every container that is meant to be here, by what it is called
// in the runtime: the id of its copy, and "copy.container" where that has several. One that
// cannot be asked about does not keep the others from being reported.
func (u *UsageReader) Read(ctx context.Context) (map[string]Usage, error) {
	used := make(map[string]Usage)
	var failures []error
	for _, entry := range u.desired.List() {
		// Each container of a copy has a limit of its own, and one that is at it would not
		// show in a sum. The restarts are those of the whole copy, and told once.
		restarts := entry.Restarts
		for _, id := range containersOf(entry) {
			each := Usage{Restarts: restarts}
			restarts = 0
			state, err := u.runtime.Inspect(ctx, id)
			if err == nil && state.Running {
				err = u.measure(state.PID, &each)
				// It may have ended since it was looked at.
				if errors.Is(err, os.ErrNotExist) {
					err = nil
				}
			}
			if err != nil {
				failures = append(failures, fmt.Errorf("container %q: %w", id, err))
			}
			used[id] = each
		}
	}
	return used, errors.Join(failures...)
}

// containersOf lists what a copy is called in the runtime. One in the short form is its own
// only container.
func containersOf(entry DesiredAllocation) []string {
	if entry.Group == nil {
		return []string{entry.ID}
	}
	ids := make([]string, 0, len(entry.Group.Containers))
	for _, container := range entry.Group.Containers {
		ids = append(ids, control.ContainerID(entry.ID, container.Name))
	}
	return ids
}

func (u *UsageReader) measure(pid uint32, into *Usage) error {
	raw, err := os.ReadFile(filepath.Join(u.proc, strconv.FormatUint(uint64(pid), 10), "cgroup"))
	if err != nil {
		return err
	}
	group, err := unifiedGroup(raw)
	if err != nil {
		return err
	}
	directory := filepath.Join(u.cgroups, group)
	if into.MemoryBytes, err = readNumber(filepath.Join(directory, "memory.current")); err != nil {
		return err
	}
	idle, err := readField(filepath.Join(directory, "memory.stat"), "inactive_file")
	if err != nil {
		return err
	}
	// The two are read one after the other, so the cache can have grown in between.
	into.MemoryBytes = max(0, into.MemoryBytes-idle)
	if into.LimitBytes, err = readNumber(filepath.Join(directory, "memory.max")); err != nil {
		return err
	}
	if into.OOMKills, err = readField(filepath.Join(directory, "memory.events"), "oom_kill"); err != nil {
		return err
	}
	into.Measured = true
	return nil
}

// unifiedGroup returns the control group of a process in the one hierarchy that version 2
// has. Its line begins with a zero.
func unifiedGroup(raw []byte) (string, error) {
	for _, line := range strings.Split(string(raw), "\n") {
		if group, found := strings.CutPrefix(line, "0::"); found && path.Clean(group) == group && strings.HasPrefix(group, "/") {
			return group, nil
		}
	}
	return "", errors.New("this host does not use control groups version 2")
}

// readNumber reads a file with one number. "max" is no limit, and zero here.
func readNumber(name string) (int64, error) {
	raw, err := os.ReadFile(name)
	if err != nil {
		return 0, err
	}
	value := strings.TrimSpace(string(raw))
	if value == "max" {
		return 0, nil
	}
	number, err := strconv.ParseInt(value, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("read %s: %w", name, err)
	}
	return number, nil
}

// readField reads one number of a file that has a name and a number on each line. A name
// that is not there is zero: which ones there are depends on the kernel.
func readField(file, field string) (int64, error) {
	raw, err := os.ReadFile(file)
	if err != nil {
		return 0, err
	}
	scanner := bufio.NewScanner(bytes.NewReader(raw))
	for scanner.Scan() {
		if name, value, found := strings.Cut(scanner.Text(), " "); found && name == field {
			number, err := strconv.ParseInt(value, 10, 64)
			if err != nil {
				return 0, fmt.Errorf("read %s of %s: %w", field, file, err)
			}
			return number, nil
		}
	}
	return 0, scanner.Err()
}
