// Package secretfile keeps files that sops has encrypted, by the digest of their content.
//
// The server keeps them to pass them on, and a node to open them again after a reboot.
// Nothing here can open one.
package secretfile

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/arcbjorn/a4s/control"
	"github.com/arcbjorn/a4s/internal/fsutil"
)

// MaxSize bounds a file. It travels inside of one message to a node.
const MaxSize = 256 << 10

// ErrMissing says that a file is not here.
var ErrMissing = errors.New("this secret file is not here")

// checksum is what sops adds to every file that it encrypts, in YAML, JSON, and dotenv.
var checksum = regexp.MustCompile(`(?m)(^\s+mac: |"mac":\s*"|^sops_mac=)ENC\[AES256_GCM,`)

// Check refuses what sops did not encrypt. It is asked before a file leaves the machine
// it is on, so that a file still in plain text stays there.
func Check(content []byte) error {
	if len(content) > MaxSize {
		return fmt.Errorf("a secret file may hold %d bytes, and this one has %d", MaxSize, len(content))
	}
	if !checksum.Match(content) {
		return errors.New("this file is not encrypted with sops")
	}
	return nil
}

// Store is a directory of encrypted files.
type Store struct{ Dir string }

// Put keeps a file and returns the version that pins it. Repeating it changes nothing.
func (s Store) Put(content []byte) (string, error) {
	if err := Check(content); err != nil {
		return "", err
	}
	version := control.SecretFileVersion(content)
	if _, err := s.Get(version); err == nil {
		return version, nil
	}
	if err := os.MkdirAll(s.Dir, 0o700); err != nil {
		return "", fmt.Errorf("create directory for secret files: %w", err)
	}
	if err := fsutil.WriteFileAtomic(s.path(version), content, 0o600); err != nil {
		return "", fmt.Errorf("keep secret file: %w", err)
	}
	return version, nil
}

// Get returns the file that a version pins. One that was changed on disk is refused.
func (s Store) Get(version string) ([]byte, error) {
	if !control.IsSecretFile(version) {
		return nil, fmt.Errorf("%q is not the digest of a secret file", version)
	}
	content, err := os.ReadFile(s.path(version))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, ErrMissing
	}
	if err != nil {
		return nil, fmt.Errorf("read secret file: %w", err)
	}
	if control.SecretFileVersion(content) != version {
		return nil, errors.New("this secret file was changed since it was stored")
	}
	return content, nil
}

func (s Store) path(version string) string {
	return filepath.Join(s.Dir, strings.Replace(version, ":", "-", 1)+".enc")
}
