package node

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"filippo.io/age"

	"github.com/arcbjorn/a4s/control"
	"github.com/arcbjorn/a4s/internal/secretfile"
)

// encrypted is what a secret file looks like to everything but sops.
const encrypted = "web: ENC[AES256_GCM,data:eA==]\nsops:\n    mac: ENC[AES256_GCM,data:eA==]\n"

// fakeSops is a program that answers like sops, with a place for what it was given.
func fakeSops(t *testing.T, answer string, status int) (*SopsFiles, string, string) {
	t.Helper()
	dir := t.TempDir()
	script := fmt.Sprintf(`#!/bin/sh
/bin/cat > %[1]s/stdin
/usr/bin/env > %[1]s/env
echo "$@" > %[1]s/args
/bin/cat %[1]s/answer
echo "sops says %[2]s" >&2
exit %[3]d
`, dir, secretValue, status)
	for name, content := range map[string]string{"sops": script, "answer": answer} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	files := &SopsFiles{
		Files: secretfile.Store{Dir: filepath.Join(dir, "files")}, Command: filepath.Join(dir, "sops"),
		KeyFile: filepath.Join(dir, "age-key.txt"),
	}
	version, err := files.Files.Put([]byte(encrypted))
	if err != nil {
		t.Fatal(err)
	}
	return files, version, dir
}

func fetch(t *testing.T, files *SopsFiles, ref control.SecretRef) (string, error) {
	t.Helper()
	material, err := files.Fetch(t.Context(), ref)
	return string(material.Bytes()), err
}

func TestEntriesOfASecretFile(t *testing.T) {
	const plain = `{"DB_PASSWORD":"hunter2","API_TOKEN":"a \"b\" <c>\n","PORT":5432,"BYTES":"` + "\uFFFD" + `","NUL":"\u0000"}`
	const manifest = `{"apiVersion":"v1","kind":"Secret","metadata":{"name":"x"},"stringData":` + plain + `}`
	tests := map[string]struct {
		pick control.SecretRef
		want string
		err  string
	}{
		"a key":             {pick: control.SecretRef{Key: "DB_PASSWORD"}, want: "hunter2"},
		"variables":         {pick: control.SecretRef{Env: []string{"API_TOKEN", "DB_PASSWORD"}}, want: `{"API_TOKEN":"a \"b\" \u003cc\u003e\n","DB_PASSWORD":"hunter2"}`},
		"a missing key":     {pick: control.SecretRef{Key: "OTHER"}, err: `no key "OTHER"`},
		"a missing one":     {pick: control.SecretRef{Env: []string{"DB_PASSWORD", "OTHER"}}, err: `no key "OTHER"`},
		"a number":          {pick: control.SecretRef{Key: "PORT"}, err: "put it in quotes"},
		"what is not text":  {pick: control.SecretRef{Key: "BYTES"}, err: "encode it"},
		"a NUL":             {pick: control.SecretRef{Env: []string{"NUL"}}, err: "encode it"},
		"all of it, broken": {err: "not text"},
	}
	for form, answer := range map[string]string{"plain": plain, "manifest": manifest} {
		for name, test := range tests {
			t.Run(form+"/"+name, func(t *testing.T) {
				files, version, _ := fakeSops(t, answer, 0)
				test.pick.Version = version
				got, err := fetch(t, files, test.pick)
				if test.err == "" && (err != nil || got != test.want) {
					t.Fatalf("got %q, %v", got, err)
				}
				if test.err != "" && (err == nil || !strings.Contains(err.Error(), test.err) || got != "") {
					t.Fatalf("got %q, %v; want %q", got, err, test.err)
				}
			})
		}
	}
}

// sops gets the file and this node's key. Anything else in its environment could make it
// use another key, or run another program.
func TestSopsGetsNothingButTheKey(t *testing.T) {
	t.Setenv("SOPS_AGE_KEY", "somebody else's")
	t.Setenv("HOME", "/root")
	files, version, dir := fakeSops(t, `{"A":"b"}`, 0)
	if _, err := fetch(t, files, control.SecretRef{Version: version, Key: "A"}); err != nil {
		t.Fatal(err)
	}
	given, _ := os.ReadFile(filepath.Join(dir, "env"))
	for line := range strings.Lines(string(given)) {
		// The shell of the stand-in adds these itself.
		name, _, _ := strings.Cut(line, "=")
		if name != "PWD" && name != "_" && name != "SHLVL" && strings.TrimSpace(line) != "SOPS_AGE_KEY_FILE="+files.KeyFile {
			t.Errorf("sops was given %s", line)
		}
	}
	if stdin, _ := os.ReadFile(filepath.Join(dir, "stdin")); string(stdin) != encrypted {
		t.Errorf("sops was given %q", stdin)
	}
}

// What sops says can hold anything, so an error is about the file and not from it.
func TestSopsRefusals(t *testing.T) {
	const leak = `{"A":"` + secretValue + `"}`
	tests := map[string]struct {
		answer string
		status int
		want   string
	}{
		"for another node":  {leak, 128, "not encrypted for this node; its public key is in"},
		"changed":           {leak, 51, "changed after it was encrypted"},
		"anything else":     {leak, 1, "cannot open the secret file: exit status 1"},
		"not a list":        {`["` + secretValue + `"]`, 0, "not a list of keys and values"},
		"cut off":           {`{"A":"` + secretValue, 0, "not a list of keys and values"},
		"several documents": {leak + leak, 0, "more than one document"},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			files, version, _ := fakeSops(t, test.answer, test.status)
			got, err := fetch(t, files, control.SecretRef{Version: version, Key: "A"})
			if err == nil || !strings.Contains(err.Error(), test.want) || got != "" {
				t.Fatalf("got %q, %v", got, err)
			}
			if strings.Contains(err.Error(), secretValue) {
				t.Fatalf("the error tells the secret: %v", err)
			}
		})
	}
	t.Run("no sops", func(t *testing.T) {
		files, version, _ := fakeSops(t, leak, 0)
		files.Command = "/nowhere/sops"
		if _, err := fetch(t, files, control.SecretRef{Version: version, Key: "A"}); err == nil || !strings.Contains(err.Error(), "run sops") {
			t.Fatal(err)
		}
	})
	t.Run("another file on disk", func(t *testing.T) {
		files, version, _ := fakeSops(t, leak, 0)
		other := strings.Replace(encrypted, "web", "bad", 1)
		stored, _ := filepath.Glob(filepath.Join(files.Files.Dir, "*"))
		if err := os.WriteFile(stored[0], []byte(other), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := fetch(t, files, control.SecretRef{Version: version, Key: "A"}); err == nil || !strings.Contains(err.Error(), "was changed since it was stored") {
			t.Fatal(err)
		}
	})
	t.Run("no file", func(t *testing.T) {
		files, _, _ := fakeSops(t, leak, 0)
		_, err := fetch(t, files, control.SecretRef{Version: control.SecretFileVersion(nil), Key: "A"})
		if !errors.Is(err, secretfile.ErrMissing) {
			t.Fatal(err)
		}
	})
}

func TestAgeKeyIsMadeOnce(t *testing.T) {
	path := filepath.Join(t.TempDir(), "new", "age-key.txt")
	if made, err := EnsureAgeKey(path); err != nil || !made {
		t.Fatal(made, err)
	}
	first, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if info, _ := os.Stat(path); info.Mode().Perm() != 0o600 {
		t.Errorf("others can read it: %s", info.Mode())
	}
	identities, err := age.ParseIdentities(strings.NewReader(string(first)))
	if err != nil {
		t.Fatal(err)
	}
	key, ok := identities[0].(*age.HybridIdentity)
	if !ok || !strings.Contains(string(first), "# public key: "+key.Recipient().String()+"\n") {
		t.Errorf("not a post-quantum key with its public half: %T", identities[0])
	}
	if made, err := EnsureAgeKey(path); err != nil || made {
		t.Fatal(made, err)
	}
	if second, _ := os.ReadFile(path); string(second) != string(first) {
		t.Error("the key was replaced")
	}
	if _, err := EnsureAgeKey("age-key.txt"); err == nil {
		t.Error("a relative path is taken")
	}
}

// realSops returns the sops that A4S_SOPS_TEST names. It must be 3.12 or later, which
// know post-quantum keys.
func realSops(t *testing.T) string {
	t.Helper()
	program := os.Getenv("A4S_SOPS_TEST")
	if program == "" {
		t.Skip("set A4S_SOPS_TEST to a sops binary, 3.12 or later")
	}
	return program
}

// encryptFor encrypts a document like a person would do it.
func encryptFor(t *testing.T, program, format, document string, keyFiles ...string) []byte {
	t.Helper()
	var recipients []string
	for _, path := range keyFiles {
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		_, after, _ := strings.Cut(string(raw), "# public key: ")
		recipient, _, _ := strings.Cut(after, "\n")
		recipients = append(recipients, recipient)
	}
	command := exec.Command(program, "encrypt", "--age", strings.Join(recipients, ","),
		"--input-type", format, "--output-type", format, "/dev/stdin")
	command.Stdin = strings.NewReader(document)
	output, err := command.Output()
	if err != nil {
		t.Fatalf("encrypt: %v", err)
	}
	return output
}

// The whole way with the real program: a file for two nodes in each format, opened by
// both and by no third one.
func TestRealSopsFiles(t *testing.T) {
	program, dir := realSops(t), t.TempDir()
	node := func(name string) *SopsFiles {
		files := &SopsFiles{Files: secretfile.Store{Dir: filepath.Join(dir, "files")}, Command: program,
			KeyFile: filepath.Join(dir, name)}
		if _, err := EnsureAgeKey(files.KeyFile); err != nil {
			t.Fatal(err)
		}
		return files
	}
	lab, far, other := node("lab"), node("far"), node("other")
	values := map[string]string{"DB_PASSWORD": "hunter2", "API_TOKEN": "pass word=\"x\" $HOME é"}
	object, _ := json.Marshal(values)
	for format, document := range map[string]string{
		"json":   string(object),
		"yaml":   "kind: Secret\nstringData: " + string(object) + "\n",
		"dotenv": "DB_PASSWORD=hunter2\nAPI_TOKEN=" + values["API_TOKEN"] + "\n",
	} {
		t.Run(format, func(t *testing.T) {
			content := encryptFor(t, program, format, document, lab.KeyFile, far.KeyFile)
			version, err := lab.Files.Put(content)
			if err != nil {
				t.Fatal(err)
			}
			for name, files := range map[string]*SopsFiles{"lab": lab, "far": far} {
				got, err := fetch(t, files, control.SecretRef{Version: version, Env: []string{"API_TOKEN", "DB_PASSWORD"}})
				var opened map[string]string
				if err != nil || json.Unmarshal([]byte(got), &opened) != nil ||
					opened["API_TOKEN"] != values["API_TOKEN"] || opened["DB_PASSWORD"] != values["DB_PASSWORD"] {
					t.Errorf("%s got %q, %v", name, got, err)
				}
			}
			if _, err := fetch(t, other, control.SecretRef{Version: version, Key: "API_TOKEN"}); err == nil ||
				!strings.Contains(err.Error(), "not encrypted for this node") {
				t.Errorf("a third node: %v", err)
			}
			// A name of a key is not secret, so somebody may change it to have a value used
			// for something else. The digest in the goal and the checksum of sops stop that.
			swapped := strings.NewReplacer("DB_PASSWORD", "TMP", "API_TOKEN", "DB_PASSWORD", "TMP", "API_TOKEN").Replace(string(content))
			version, err = lab.Files.Put([]byte(swapped))
			if err != nil {
				t.Fatal(err)
			}
			if got, err := fetch(t, lab, control.SecretRef{Version: version, Key: "DB_PASSWORD"}); err == nil || got != "" {
				t.Errorf("a changed file: %q, %v", got, err)
			}
		})
	}
}

// The login for a registry can be a secret file as well.
func TestRegistryLoginFromASecretFile(t *testing.T) {
	files, version, dir := fakeSops(t, `{"username":"bot","password":"hunter2"}`, 0)
	path := filepath.Join(dir, "logins.json")
	if err := os.WriteFile(path, fmt.Appendf(nil, `{"ghcr.io":{"secret":"pull","version":%q}}`, version), 0o600); err != nil {
		t.Fatal(err)
	}
	logins := &RegistryLogins{Path: path, Broker: &FileBroker{Sops: files}}
	user, password, err := logins.Login(context.Background(), "ghcr.io")
	if err != nil || user != "bot" || password != "hunter2" {
		t.Fatal(user, err)
	}
	logins.Broker = &FileBroker{}
	if _, _, err := logins.Login(context.Background(), "ghcr.io"); err == nil || !strings.Contains(err.Error(), "opens no secret files") {
		t.Fatal(err)
	}
}
