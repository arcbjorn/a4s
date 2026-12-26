package node

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"strings"

	"golang.org/x/sys/unix"
)

// beneath opens something inside of a directory and nowhere else: not above it, not
// through a link, and not through one of the links of /proc.
func beneath(directory int, name string, flags uint64) (int, error) {
	for {
		fd, err := unix.Openat2(directory, name, &unix.OpenHow{
			Flags:   unix.O_CLOEXEC | flags,
			Resolve: unix.RESOLVE_BENEATH | unix.RESOLVE_NO_SYMLINKS | unix.RESOLVE_NO_MAGICLINKS,
		})
		if err != unix.EINTR && err != unix.EAGAIN {
			return fd, err
		}
	}
}

// openPart opens a part of a volume, and makes it as a directory if it is not there. The
// caller closes what it gets.
func openPart(volume, part string) (int, error) {
	root, err := unix.Open(volume, unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return -1, fmt.Errorf("open the volume: %w", err)
	}
	defer unix.Close(root)
	fd, err := beneath(root, part, unix.O_PATH)
	switch err {
	case nil:
		return fd, nil
	case unix.ENOENT:
	case unix.ELOOP, unix.EXDEV:
		return -1, errors.New("there is a link on the way to it, which could lead out of the volume")
	default:
		return -1, err
	}
	// It gets the owner and the mode of the volume, like everything that its user makes there.
	var like unix.Stat_t
	if err := unix.Fstat(root, &like); err != nil {
		return -1, err
	}
	made := ""
	for _, element := range strings.Split(part, "/") {
		parent, err := beneath(root, path.Join(".", made), unix.O_PATH|unix.O_DIRECTORY)
		if err != nil {
			return -1, err
		}
		err = unix.Mkdirat(parent, element, 0o700)
		unix.Close(parent)
		made = path.Join(made, element)
		if err == unix.EEXIST {
			continue
		}
		if err != nil {
			return -1, err
		}
		directory, err := beneath(root, made, unix.O_RDONLY|unix.O_DIRECTORY)
		if err != nil {
			return -1, err
		}
		err = errors.Join(unix.Fchown(directory, int(like.Uid), int(like.Gid)), unix.Fchmod(directory, like.Mode&0o7777))
		unix.Close(directory)
		if err != nil {
			return -1, err
		}
	}
	return beneath(root, part, unix.O_PATH)
}

func bindPart(volume, part, target string) error {
	fd, err := openPart(volume, part)
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	var stat unix.Stat_t
	if err := unix.Fstat(fd, &stat); err != nil {
		return err
	}
	switch stat.Mode & unix.S_IFMT {
	case unix.S_IFDIR:
		err = os.Mkdir(target, 0o700)
	case unix.S_IFREG:
		err = os.WriteFile(target, nil, 0o600)
	default:
		return errors.New("it is neither a directory nor a file")
	}
	if err != nil {
		return err
	}
	// What was opened, and not what has its name by now.
	return unix.Mount(fmt.Sprintf("/proc/self/fd/%d", fd), target, "", unix.MS_BIND, "")
}

// releasePart ends a bind and removes the place it had. It never removes anything below:
// if the volume were still there, that would be its data.
func releasePart(target string) error {
	for {
		err := unix.Unmount(target, unix.MNT_DETACH|unix.UMOUNT_NOFOLLOW)
		if err == nil {
			continue // there can be more than one on top of each other
		}
		if err == unix.EINVAL || err == unix.ENOENT {
			break
		}
		if _, statErr := os.Lstat(target); errors.Is(statErr, fs.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("release a part of a volume at %s: %w", target, err)
	}
	if err := os.Remove(target); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("release a part of a volume: %w", err)
	}
	return nil
}
