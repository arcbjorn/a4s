package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/arcbjorn/a4s/control"
	"github.com/arcbjorn/a4s/internal/secretfile"
)

const encryptedFile = "web: ENC[AES256_GCM,data:eA==]\nsops:\n    mac: ENC[AES256_GCM,data:eA==]\n"

func written(t *testing.T, name, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// The way of a secret file: to the server, into a goal, and to the standby.
func TestSecretFileReachesServerAndStandby(t *testing.T) {
	fixture := newRemoteFixture(t)
	version := strings.TrimSpace(mustRun(t, fixture.args("secret", "--file", written(t, "web.enc.yaml", encryptedFile))...))
	if version != control.SecretFileVersion([]byte(encryptedFile)) {
		t.Fatalf("printed %q", version)
	}
	goal, err := loadGoal(example("web-service.json"))
	if err != nil {
		t.Fatal(err)
	}
	goal.Workload.Secrets = []control.SecretRef{{Name: "web", Version: version, Env: []string{"DB_PASSWORD"}}}
	document, _ := json.Marshal(goal)
	mustRun(t, fixture.args("submit", "--file", written(t, "goal.json", string(document)))...)

	replica := t.TempDir()
	follow := fixture.args("standby", "--once", "--public-key", fixture.controller, "--event-log", filepath.Join(replica, "events.db"),
		"--anchor", filepath.Join(replica, "anchor"), "--file", example("web-service.json"), "--log-level", "error")
	mustRun(t, follow...)
	copied := secretfile.Store{Dir: filepath.Join(replica, "secret-files")}
	if held, err := copied.Get(version); err != nil || string(held) != encryptedFile {
		t.Fatalf("the standby has %q, %v", held, err)
	}
	mustRun(t, follow...)
}

// The file must not leave this machine: nobody listens where it would be sent, and the
// error is about the file.
func TestPlainTextIsNotSent(t *testing.T) {
	path := written(t, "web.enc.yaml", "password: hunter2\n")
	stdout, stderr, err := runCLI(t, "secret", "--file", path, "--server", "http://127.0.0.1:1",
		"--key-id", "op-1", "--operator-key", generatedKey(t, "operator"))
	if err == nil || !strings.Contains(err.Error(), "not encrypted with sops") {
		t.Fatalf("got %v", err)
	}
	if strings.Contains(stdout+stderr+err.Error(), "hunter2") {
		t.Fatal("the secret is on the screen")
	}
	if _, _, err := runCLI(t, "secret"); err == nil || !strings.Contains(err.Error(), "file is required") {
		t.Fatalf("got %v", err)
	}
}

// fakeSops stands in for sops: it keeps what it was asked and given, and answers like it.
func fakeSops(t *testing.T) (program, asked, given string) {
	t.Helper()
	directory := t.TempDir()
	program, asked, given = filepath.Join(directory, "sops"), filepath.Join(directory, "asked"), filepath.Join(directory, "given")
	script := "#!/bin/sh\necho \"$@\" > " + asked + "\ncat > " + given + "\n[ \"$1\" = set ] || printf '%s' '" + encryptedFile + "'\n"
	if err := os.WriteFile(program, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	return program, asked, given
}

func withInput(t *testing.T, input string, args ...string) (string, error) {
	t.Helper()
	var stdout, stderr strings.Builder
	err := (&cli{stdin: strings.NewReader(input), stdout: &stdout, stderr: &stderr}).run(args)
	if strings.Contains(stdout.String()+stderr.String(), strings.TrimSpace(input)) && strings.TrimSpace(input) != "" {
		t.Error("the value is on the screen")
	}
	return stdout.String(), err
}

// A value goes to sops through a pipe, and the file is for the node of this host unless
// somebody says otherwise.
func TestSetAValueInASecretFile(t *testing.T) {
	program, asked, given := fakeSops(t)
	t.Chdir(t.TempDir())
	key := written(t, "age-key.txt", "# created: now\n# public key: age1pq1example\nAGE-SECRET-KEY-PQ-1X\n")
	read := func(path string) string {
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(string(raw))
	}
	flags := []string{"--sops", program, "--age-key", key, "--set", "OPENAI_API_KEY"}
	if _, err := withInput(t, "sk-\"1\"\n", append([]string{"secret", "keys.enc.yaml"}, flags...)...); err != nil {
		t.Fatal(err)
	}
	if got := read(asked); got != "encrypt --filename-override keys.enc.yaml --input-type json --age age1pq1example" {
		t.Errorf("a new file: sops %s", got)
	}
	if got := read(given); got != `{"OPENAI_API_KEY":"sk-\"1\""}` {
		t.Errorf("sops was given %s", got)
	}
	if got := read("keys.enc.yaml"); got != strings.TrimSpace(encryptedFile) {
		t.Errorf("the file has %s", got)
	}
	if _, err := withInput(t, "sk-2", append([]string{"secret", "keys.enc.yaml"}, flags...)...); err != nil {
		t.Fatal(err)
	}
	if got := read(asked); got != `set --value-stdin keys.enc.yaml ["OPENAI_API_KEY"]` || read(given) != `"sk-2"` {
		t.Errorf("a file that exists: sops %s, given %s", got, read(given))
	}

	// Rules of the repository decide for whom its files are.
	if err := os.WriteFile(".sops.yaml", []byte("creation_rules: []\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := withInput(t, "x1", append([]string{"secret", "other.enc.yaml"}, flags...)...); err != nil || strings.Contains(read(asked), "--age") {
		t.Errorf("with rules: sops %s, %v", read(asked), err)
	}
	if _, err := withInput(t, "x2", append([]string{"secret", "third.enc.yaml", "--recipients", "age1a,age1b"}, flags...)...); err != nil || !strings.HasSuffix(read(asked), "--age age1a,age1b") {
		t.Errorf("with recipients: sops %s, %v", read(asked), err)
	}

	for name, each := range map[string]struct {
		input string
		args  []string
		says  string
	}{
		"a name that git would show": {"x", []string{"keys.yaml"}, "has .enc. in it"},
		"no value":                   {"\n", []string{"keys.enc.yaml"}, "empty"},
		"no text":                    {"\xff\xfe", []string{"keys.enc.yaml"}, "not text"},
		"recipients of an old file":  {"x", []string{"keys.enc.yaml", "--recipients", "age1a"}, "for a new file"},
		"a file in plain text":       {"x", []string{written(t, "plain.enc.yaml", "a: b\n")}, "not encrypted with sops"},
	} {
		if _, err := withInput(t, each.input, append(append([]string{"secret"}, each.args...), flags...)...); err == nil || !strings.Contains(err.Error(), each.says) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// A goal and what lies beside it go to the server together.
func TestSubmitTakesTheSecretFilesAlong(t *testing.T) {
	fixture := newRemoteFixture(t)
	goal, err := loadGoal(example("web-service.json"))
	if err != nil {
		t.Fatal(err)
	}
	goal.Workload.Secrets = []control.SecretRef{{Name: "web", From: "web.enc.yaml", Env: []string{"DB_PASSWORD"}}}
	document, _ := json.Marshal(goal)
	path := written(t, "goal.json", string(document))
	if _, _, err := runCLI(t, fixture.args("submit", "--file", path)...); err == nil || !strings.Contains(err.Error(), "web.enc.yaml") {
		t.Fatalf("without the file: %v", err)
	}
	beside := filepath.Join(filepath.Dir(path), "web.enc.yaml")
	if err := os.WriteFile(beside, []byte("DB_PASSWORD: hunter2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := runCLI(t, fixture.args("submit", "--file", path)...); err == nil || !strings.Contains(err.Error(), "not encrypted") {
		t.Fatalf("in plain text: %v", err)
	}
	if err := os.WriteFile(beside, []byte(encryptedFile), 0o600); err != nil {
		t.Fatal(err)
	}
	mustRun(t, fixture.args("submit", "--file", path)...)
}
