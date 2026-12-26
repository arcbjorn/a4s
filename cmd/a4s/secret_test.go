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
