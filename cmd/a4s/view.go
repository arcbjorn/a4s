package main

import (
	"crypto/ed25519"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/arcbjorn/a4s/operatorapi"
	"github.com/arcbjorn/a4s/server"
	"github.com/arcbjorn/a4s/source"
)

// loadReaderKeys reads the keys that may see the view, from <key-id>.pub files. There may be
// none yet. A key that is an operator's as well is refused: whoever put it here takes it for
// one that can change nothing.
func loadReaderKeys(dir string, operators map[string]ed25519.PublicKey) (map[string]ed25519.PublicKey, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("the directory %s does not exist", dir)
		}
		return nil, err
	}
	readers := make(map[string]ed25519.PublicKey)
	for _, entry := range entries {
		id, isKey := strings.CutSuffix(entry.Name(), ".pub")
		if entry.IsDir() || !isKey {
			continue
		}
		key, err := loadPublicKey(filepath.Join(dir, entry.Name()))
		if err != nil {
			return nil, fmt.Errorf("reader %q: %w", id, err)
		}
		if _, taken := operators[id]; taken {
			return nil, fmt.Errorf("reader %q has the name of an operator key", id)
		}
		for _, operator := range slices.Sorted(maps.Keys(operators)) {
			if key.Equal(operators[operator]) {
				return nil, fmt.Errorf("reader %q is the key of the operator %q, which can change everything", id, operator)
			}
		}
		readers[id] = key
	}
	return readers, nil
}

// sourceView keeps what the repository last said, for the view.
type sourceView struct {
	mu   sync.Mutex
	last operatorapi.Source
}

func newSourceView(remote, branch string) *sourceView {
	return &sourceView{last: operatorapi.Source{Repository: source.Address(remote), Branch: branch}}
}

// record notes how one read of the repository went. A commit that was read before says
// nothing new about its files, so what is known of them stays.
func (v *sourceView) record(result source.Result, err error, now time.Time) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.last.Problem = ""
	if err != nil {
		v.last.Problem = server.HideLogins(err.Error())
	}
	if err != nil && !result.Changed {
		return
	}
	v.last.ReadAt = now.UTC()
	if !result.Changed {
		return
	}
	v.last.Commit, v.last.Rejected = result.Commit, nil
	for file, reason := range result.Rejected {
		if v.last.Rejected == nil {
			v.last.Rejected = make(map[string]string, len(result.Rejected))
		}
		// The reason can quote any part of the document. The log of the server has all of it.
		v.last.Rejected[file] = server.HideQuoted(reason)
	}
	v.last.Commits = make([]operatorapi.Commit, 0, len(result.Commits))
	for _, commit := range result.Commits {
		v.last.Commits = append(v.last.Commits, operatorapi.Commit{
			ID: commit.ID, Subject: commit.Subject, Author: commit.Author, At: commit.At, Goals: commit.Goals,
		})
	}
}

// source returns what is known now. The slices are never changed, only replaced.
func (v *sourceView) source() *operatorapi.Source {
	v.mu.Lock()
	defer v.mu.Unlock()
	last := v.last
	return &last
}
