package node

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/arcbjorn/a4s/control"
)

// Scratch on the disk, and mounts of a part of a volume.
//
// Whoever writes to a volume can put a link in it that points at the host. Mounting
// volume/part by its name would follow that link. So a part is opened from the volume
// down, without following any link, and what was opened is bound to a place that only this
// node can write to. The container is made with that place. It is let go of as soon as the
// container has started and has the mount for itself.

// PartSpec is a part of a volume that is bound to the source of its mount before a start.
type PartSpec struct {
	// Within is the volume, and Path what is mounted of it.
	Within, Path string
	// Bound is where the node binds it.
	Bound string
}

// ContainerCommander is a backend that can run a command in a container that runs.
type ContainerCommander interface {
	// Command runs one with the user, the limits and the environment of the container, and
	// returns how it ended. What it prints is thrown away.
	Command(ctx context.Context, id string, command []string) (exitCode uint32, err error)
}

// answers runs the command that the first container of a copy was made with, to find out
// whether it serves. It takes nothing from whoever asks but the name of the copy.
func (r *ContainerRuntime) answers(ctx context.Context, allocation string) (uint32, error) {
	entry, known := r.record(allocation)
	if !known || entry.Group == nil || !entry.Group.Grouped() {
		return 0, fmt.Errorf("this node has no record of a command for %q", allocation)
	}
	first := entry.Group.Containers[0]
	if first.Ready == nil || first.Ready.Kind != control.ProbeExec || len(first.Ready.Command) == 0 {
		return 0, fmt.Errorf("allocation %q was not made with a command that says whether it serves", allocation)
	}
	backend, ok := r.backend.(ContainerCommander)
	if !ok {
		return 0, errors.New("this node cannot run commands in containers")
	}
	return backend.Command(ctx, control.ContainerID(allocation, first.Name), first.Ready.Command)
}

// scratchDirectory makes a scratch directory of a copy, or finds the one it has.
func (r *ContainerRuntime) scratchDirectory(allocation, name string) (string, error) {
	if r.ScratchRoot == "" {
		return "", errors.New("it has scratch on the disk, and this node has no place for that (--scratch-dir)")
	}
	for _, element := range []string{allocation, name} {
		if element == "" || element == "." || element == ".." || filepath.Base(element) != element {
			return "", fmt.Errorf("%q is not a single path element", element)
		}
	}
	// Only root gets to it by this way. In the container everybody may write to it, like to
	// /tmp, because its containers can have different users.
	owner := filepath.Join(r.ScratchRoot, allocation)
	if err := os.MkdirAll(owner, 0o700); err != nil {
		return "", fmt.Errorf("create scratch directory: %w", err)
	}
	directory := filepath.Join(owner, name)
	if err := os.Mkdir(directory, 0o777); err != nil && !errors.Is(err, fs.ErrExist) {
		return "", fmt.Errorf("create scratch directory: %w", err)
	}
	if err := os.Chmod(directory, 0o777); err != nil {
		return "", fmt.Errorf("open scratch directory: %w", err)
	}
	return directory, nil
}

// removeScratch deletes what a copy had on the disk for itself.
func (r *ContainerRuntime) removeScratch(allocation string) error {
	if r.ScratchRoot == "" {
		return nil
	}
	if allocation == "" || allocation == "." || allocation == ".." || filepath.Base(allocation) != allocation {
		return fmt.Errorf("allocation id %q is not a single path element", allocation)
	}
	if err := os.RemoveAll(filepath.Join(r.ScratchRoot, allocation)); err != nil {
		return fmt.Errorf("remove scratch of %q: %w", allocation, err)
	}
	return nil
}

// part says where a part of a directory is going to be bound. The name is made of
// positions, so nothing that a goal says becomes part of a path on the host.
func (r *ContainerRuntime) part(spec *ContainerSpec, within, path string) (string, error) {
	if r.FileRoot == "" {
		return "", errors.New("it mounts a part of a volume, and this node has nowhere to bind it")
	}
	// No allocation has a name that begins with a dot. What removes the files of one, with
	// everything below, never comes here, where a volume could be mounted.
	bound := filepath.Join(r.FileRoot, ".parts", fmt.Sprintf("%s-%d", spec.ID, len(spec.Parts)))
	spec.Parts = append(spec.Parts, PartSpec{Within: within, Path: path, Bound: bound})
	return bound, nil
}

// startBound starts a container whose parts are bound for as long as that takes.
func (r *ContainerRuntime) startBound(ctx context.Context, spec ContainerSpec) (task BackendTask, err error) {
	if len(spec.Parts) > 0 {
		if err := os.MkdirAll(filepath.Join(r.FileRoot, ".parts"), 0o700); err != nil {
			return BackendTask{}, fmt.Errorf("create directory for parts of volumes: %w", err)
		}
		defer func() {
			for _, part := range spec.Parts {
				err = errors.Join(err, releasePart(part.Bound))
			}
		}()
	}
	for _, part := range spec.Parts {
		// One can be left from a start that was interrupted.
		if err := releasePart(part.Bound); err != nil {
			return BackendTask{}, err
		}
		if err := bindPart(part.Within, part.Path, part.Bound); err != nil {
			return BackendTask{}, fmt.Errorf("mount %q of a volume: %w", part.Path, err)
		}
	}
	return r.backend.Start(ctx, spec.ID, spec.LogPath)
}
