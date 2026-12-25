package secretfile

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/arcbjorn/a4s/control"
)

const yaml = "web: ENC[AES256_GCM,data:eA==]\nsops:\n    lastmodified: x\n    mac: ENC[AES256_GCM,data:eA==]\n"

func TestOnlyEncryptedFilesAreTaken(t *testing.T) {
	for name, test := range map[string]struct {
		content string
		taken   bool
	}{
		"yaml":             {yaml, true},
		"json":             {"{\n\t\"a\": \"ENC[..]\",\n\t\"sops\": {\n\t\t\"mac\": \"ENC[AES256_GCM,data:eA==]\"\n\t}\n}", true},
		"json in one line": {`{"a":"ENC[..]","sops":{"mac":"ENC[AES256_GCM,data:eA==]"}}`, true},
		"dotenv":           {"A=ENC[..]\nsops_mac=ENC[AES256_GCM,data:eA==]\n", true},
		"plain text":       {"password: hunter2\n", false},
		"decrypted again":  {"password: hunter2\nsops:\n    mac: abc\n", false},
		"a word about it":  {"note: 'mac: ENC[AES256_GCM,data:eA==]'\n", false},
		"nothing":          {"", false},
		"too much":         {yaml + strings.Repeat("#", MaxSize), false},
	} {
		err := Check([]byte(test.content))
		if (err == nil) != test.taken {
			t.Errorf("%s: %v", name, err)
		}
		if err != nil && strings.Contains(err.Error(), "hunter2") {
			t.Errorf("%s: the error quotes the file", name)
		}
	}
}

func TestStoreKeepsFilesByDigest(t *testing.T) {
	store := Store{Dir: filepath.Join(t.TempDir(), "files")}
	version, err := store.Put([]byte(yaml))
	if err != nil || version != control.SecretFileVersion([]byte(yaml)) {
		t.Fatal(version, err)
	}
	if again, err := store.Put([]byte(yaml)); err != nil || again != version {
		t.Fatal(again, err)
	}
	if held, err := store.Get(version); err != nil || string(held) != yaml {
		t.Fatal(string(held), err)
	}
	entries, _ := os.ReadDir(store.Dir)
	if len(entries) != 1 {
		t.Fatalf("%d files", len(entries))
	}
	path := filepath.Join(store.Dir, entries[0].Name())
	if info, _ := os.Stat(path); info.Mode().Perm() != 0o600 {
		t.Errorf("others can read it: %s", info.Mode())
	}

	if _, err := store.Get(control.SecretFileVersion(nil)); !errors.Is(err, ErrMissing) {
		t.Errorf("a missing file: %v", err)
	}
	for _, name := range []string{"", "v1", "sha256:../../etc/passwd", "../x"} {
		if _, err := store.Get(name); err == nil || errors.Is(err, ErrMissing) {
			t.Errorf("%q is looked for: %v", name, err)
		}
	}
	if err := os.WriteFile(path, []byte(yaml+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Get(version); err == nil || errors.Is(err, ErrMissing) {
		t.Errorf("a changed file: %v", err)
	}
	// Bringing the file again repairs it.
	if _, err := store.Put([]byte(yaml)); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Get(version); err != nil {
		t.Error(err)
	}
}
