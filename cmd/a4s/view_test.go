package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/arcbjorn/a4s/operatorapi"
	"github.com/arcbjorn/a4s/source"
)

func writeKey(t *testing.T, dir, name string) ed25519.PublicKey {
	t.Helper()
	public, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, name), []byte(base64.StdEncoding.EncodeToString(public)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return public
}

func TestReaderKeys(t *testing.T) {
	dir := t.TempDir()
	if readers, err := loadReaderKeys(dir, nil); err != nil || len(readers) != 0 {
		t.Errorf("an empty directory: %v %v", readers, err)
	}
	screen := writeKey(t, dir, "screen.pub")
	writeKey(t, dir, "README") // not a key of anybody
	operators := map[string]ed25519.PublicKey{"ops": make(ed25519.PublicKey, ed25519.PublicKeySize)}
	readers, err := loadReaderKeys(dir, operators)
	if err != nil || len(readers) != 1 || !screen.Equal(readers["screen"]) {
		t.Errorf("%v %v", readers, err)
	}
	for name, operators := range map[string]map[string]ed25519.PublicKey{
		"has the name": {"screen": make(ed25519.PublicKey, ed25519.PublicKeySize)}, "change everything": {"ops": screen},
	} {
		if _, err := loadReaderKeys(dir, operators); err == nil || !strings.Contains(err.Error(), name) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := loadReaderKeys(filepath.Join(dir, "missing"), nil); err == nil {
		t.Error("a directory that is not there")
	}
	if err := os.WriteFile(filepath.Join(dir, "broken.pub"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := loadReaderKeys(dir, nil); err == nil {
		t.Error("a file that is no key")
	}
}

// The client of other programs reads what this program writes.
func TestAClientReadsAKeyOfKeygen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "dashboard")
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	if err := writeKeypair(path, public, private); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	key, err := operatorapi.ParseKey(raw)
	if err != nil {
		t.Fatal(err)
	}
	if own, err := loadPrivateKey(path); err != nil || !own.Equal(key) {
		t.Errorf("another key: %v", err)
	}
	padded := base64.StdEncoding.EncodeToString(key)
	if again, err := operatorapi.ParseKey([]byte(padded)); err != nil || !again.Equal(key) {
		t.Errorf("with padding: %v", err)
	}
	key[len(key)-1] ^= 1
	for _, bad := range []string{"", "x", padded[:20], base64.StdEncoding.EncodeToString(key)} {
		if _, err := operatorapi.ParseKey([]byte(bad)); err == nil {
			t.Errorf("%q is taken for a key", bad)
		}
	}
}

func TestTheViewOfTheRepository(t *testing.T) {
	seen := newSourceView("https://robot:TOKEN@example.com/team/servers.git", "main")
	one, two, three := time.Unix(100, 0), time.Unix(200, 0), time.Unix(300, 0)
	seen.record(source.Result{Commit: "a", Changed: true, Rejected: map[string]string{"goals/x.json": `env "PASSWORD" looks like a credential`},
		Commits: []source.Commit{{ID: "a", Subject: "feat: x", Goals: []string{"x"}}}}, nil, one)
	seen.record(source.Result{Commit: "a"}, nil, two)
	got := seen.source()
	if got.Repository != "example.com/team/servers" || got.Commit != "a" || len(got.Commits) != 1 || len(got.Rejected) != 1 || !got.ReadAt.Equal(two) || got.Problem != "" {
		t.Errorf("%+v", got)
	}
	if got.Rejected["goals/x.json"] != `env "…" looks like a credential` {
		t.Error(got.Rejected)
	}
	// It cannot be read: what was known stays, and says how old it is.
	seen.record(source.Result{}, errors.New("fatal: unable to access 'https://robot:TO@KEN@example.com/x'"), three)
	if got = seen.source(); got.Problem != "fatal: unable to access 'https://example.com/x'" || got.Commit != "a" || !got.ReadAt.Equal(two) || len(got.Commits) != 1 {
		t.Errorf("%+v", got)
	}
	// It was read, and every goal in it was refused.
	seen.record(source.Result{Commit: "b", Changed: true, Rejected: map[string]string{"goals/x.json": "why"}}, errors.New("no goal could be applied"), three)
	if got = seen.source(); got.Problem == "" || got.Commit != "b" || !got.ReadAt.Equal(three) || len(got.Commits) != 0 {
		t.Errorf("%+v", got)
	}
	seen.record(source.Result{Commit: "c", Changed: true}, nil, three)
	if got = seen.source(); got.Problem != "" || got.Commit != "c" || len(got.Rejected) != 0 {
		t.Errorf("%+v", got)
	}
	var _ operatorapi.Source = *got
}
