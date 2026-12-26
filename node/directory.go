package node

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/arcbjorn/a4s/control"
)

// Directories that are put together from configs and secrets.
//
// They look like the ones of Kubernetes, down to the links: every name leads through ..data
// into one directory that holds the files. Scripts of images count on that. Some look for
// links only, so as not to read what is behind them twice.

type fileContent struct {
	name    string
	content []byte
	mode    fs.FileMode
}

// writeDirectory makes a directory once. A copy never gets other files than the first time,
// and one container may still run with it when another one is started, so a directory that is
// there is left alone. It gets its name when it is complete.
func writeDirectory(directory string, files []fileContent) error {
	if _, err := os.Lstat(directory); err == nil {
		return nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	next := directory + ".next"
	if err := os.RemoveAll(next); err != nil {
		return err
	}
	const inside = "..files"
	held := filepath.Join(next, inside)
	if err := os.MkdirAll(held, 0o755); err != nil {
		return err
	}
	if err := os.Symlink(inside, filepath.Join(next, "..data")); err != nil {
		return err
	}
	linked := make(map[string]bool)
	for _, file := range files {
		if clean := path.Clean(file.name); clean != file.name || strings.HasPrefix(clean, "/") || strings.HasPrefix(clean, "..") {
			return fmt.Errorf("file name %q leads somewhere else", file.name)
		}
		place := filepath.Join(held, filepath.FromSlash(file.name))
		if err := os.MkdirAll(filepath.Dir(place), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(place, file.content, 0o600); err != nil {
			return err
		}
		if err := os.Chmod(place, file.mode); err != nil {
			return err
		}
		first, _, _ := strings.Cut(file.name, "/")
		if linked[first] {
			continue
		}
		linked[first] = true
		if err := os.Symlink(path.Join("..data", first), filepath.Join(next, first)); err != nil {
			return err
		}
	}
	// Nobody else than root had a way in until now, whatever the umask.
	for _, each := range []string{held, next} {
		if err := os.Chmod(each, 0o755); err != nil {
			return err
		}
	}
	return os.Rename(next, directory)
}

// contentsOf collects the files of a directory. Secrets are read with the given function, and
// one that is nil has none.
func contentsOf(entry DesiredAllocation, mount control.ContainerMount, secret func(name, key string) ([]byte, error)) ([]fileContent, error) {
	var files []fileContent
	for _, file := range mount.Files {
		made := fileContent{name: file.Name, mode: 0o444}
		if file.Executable {
			made.mode = 0o555
		}
		if file.Secret != "" {
			if secret == nil {
				return nil, fmt.Errorf("secret %q is not mounted for it", file.Secret)
			}
			value, err := secret(file.Secret, file.Key)
			if err != nil {
				return nil, err
			}
			made.content = value
		} else {
			found := false
			for _, config := range entry.Group.Configs {
				if config.Name == file.Config {
					made.content, found = []byte(config.Content), true
					if config.Executable {
						made.mode = 0o555
					}
				}
			}
			if !found {
				return nil, fmt.Errorf("config %q is not declared", file.Config)
			}
		}
		files = append(files, made)
	}
	return files, nil
}

func holdsSecret(mount control.ContainerMount) bool {
	for _, file := range mount.Files {
		if file.Secret != "" {
			return true
		}
	}
	return false
}

func holdsProgram(files []fileContent) bool {
	for _, file := range files {
		if file.mode&0o111 != 0 {
			return true
		}
	}
	return false
}
