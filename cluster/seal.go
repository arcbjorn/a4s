package cluster

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/arcbjorn/a4s/internal/fsutil"
	"github.com/arcbjorn/a4s/internal/secretfile"
)

// Sealer encrypts the values of Secrets for the nodes of a4s, with sops.
//
// Encrypting the same twice gives two different files, and another version of a secret
// replaces the copies that use it. So it remembers which version belongs to which content.
// What it keeps for that is a digest: it is a file for this program alone, because a digest
// of a weak password can be guessed.
type Sealer struct {
	// Command is the sops program, and Recipients the age keys of the nodes.
	Command    string
	Recipients []string
	// Path is where it is kept what was sealed as what.
	Path string

	mu    sync.Mutex
	known map[string]sealed
}

type sealed struct {
	Digest  string `json:"digest"`
	Version string `json:"version"`
}

// Version returns the version of a secret with these values, and stores it with a4s first if
// they are new.
func (s *Sealer) Version(name string, values map[string]string, store func([]byte) (string, error)) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.load(); err != nil {
		return "", err
	}
	for key, value := range values {
		if !utf8.ValidString(value) || strings.ContainsRune(value, 0) {
			return "", fmt.Errorf("entry %s is not text, and a4s only has secrets that are", key)
		}
	}
	// Keys of a map are written in order, so the same values give the same text.
	document, err := json.Marshal(values)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(append([]byte(strings.Join(s.Recipients, ",")+"\n"), document...))
	digest := hex.EncodeToString(sum[:])
	if known := s.known[name]; known.Digest == digest {
		return known.Version, nil
	}
	file, err := s.encrypt(document)
	if err != nil {
		return "", err
	}
	version, err := store(file)
	if err != nil {
		return "", err
	}
	s.known[name] = sealed{Digest: digest, Version: version}
	raw, err := json.MarshalIndent(s.known, "", " ")
	if err != nil {
		return "", err
	}
	return version, fsutil.WriteFileAtomic(s.Path, raw, 0o600)
}

func (s *Sealer) load() error {
	if s.known != nil {
		return nil
	}
	known := make(map[string]sealed)
	raw, err := os.ReadFile(s.Path)
	if err == nil {
		err = json.Unmarshal(raw, &known)
	}
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("read what was sealed before: %w", err)
	}
	s.known = known
	return nil
}

func (s *Sealer) encrypt(document []byte) ([]byte, error) {
	if len(s.Recipients) == 0 {
		return nil, errors.New("nobody said which nodes may open it (--seal-to)")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	command := exec.CommandContext(ctx, s.Command, "encrypt", "--age", strings.Join(s.Recipients, ","),
		"--input-type", "json", "--output-type", "json", "/dev/stdin")
	// No configuration of whoever runs this may name another recipient.
	command.Env, command.Dir = []string{"HOME=/nonexistent"}, "/"
	command.Stdin = bytes.NewReader(document)
	file, err := command.Output()
	if err != nil {
		// Without its words, which can repeat a value.
		return nil, fmt.Errorf("sops cannot encrypt it: %w", err)
	}
	return file, secretfile.Check(file)
}
