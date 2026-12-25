package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/arcbjorn/a4s/control"
	"github.com/arcbjorn/a4s/internal/secretfile"
)

const encryptedFile = "web: ENC[AES256_GCM,data:eA==]\nsops:\n    mac: ENC[AES256_GCM,data:eA==]\n"

func goalWithFile(content string) control.Goal {
	goal := testGoal()
	goal.Workload.Secrets = []control.SecretRef{{
		Name: "web", Version: control.SecretFileVersion([]byte(content)), Env: []string{"DB_PASSWORD"}}}
	return goal
}

// A goal that names a file nobody has could never be met, so it is refused while there is
// somebody to tell.
func TestGoalNeedsItsSecretFiles(t *testing.T) {
	path := filepath.Join(t.TempDir(), "events.jsonl")
	server := openServer(t, path)
	defer func() { server.Close() }()
	if err := server.Submit(goalWithFile(encryptedFile)); err == nil || !strings.Contains(err.Error(), "takes no secret files") {
		t.Fatalf("got %v", err)
	}
	server.files = &secretfile.Store{Dir: filepath.Join(t.TempDir(), "files")}
	if err := server.Submit(goalWithFile(encryptedFile)); err == nil || !strings.Contains(err.Error(), "this secret file is not here") {
		t.Fatalf("got %v", err)
	}
	if _, err := server.AddSecretFile([]byte("password: hunter2\n")); err == nil || strings.Contains(err.Error(), "hunter2") {
		t.Fatalf("got %v", err)
	}
	if _, err := server.AddSecretFile([]byte(encryptedFile)); err != nil {
		t.Fatal(err)
	}
	if err := server.Submit(goalWithFile(encryptedFile)); err != nil {
		t.Fatal(err)
	}

	// The goal goes on being driven if the files are lost: the nodes have theirs.
	server = reopen(t, server, path)
	if goals := server.Goals(); len(goals) != 1 || len(server.SuspendedGoals()) != 0 {
		t.Fatalf("%d goals, %v", len(goals), server.SuspendedGoals())
	}
}

func TestSecretFilesOverTheAPI(t *testing.T) {
	api, key := operatorAPI(t)
	api.server.files = &secretfile.Store{Dir: filepath.Join(t.TempDir(), "files")}
	version := control.SecretFileVersion([]byte(encryptedFile))
	one := "/v1/secrets/" + version

	if answer := call(t, api, key, http.MethodGet, one, nil); answer.Code != http.StatusNotFound {
		t.Errorf("a missing file: %d", answer.Code)
	}
	plain := SecretFileBody{File: []byte("password: hunter2")}
	if answer := call(t, api, key, http.MethodPost, "/v1/secrets", plain); answer.Code != http.StatusUnprocessableEntity ||
		strings.Contains(answer.Body.String(), "hunter2") {
		t.Errorf("plain text: %d %s", answer.Code, answer.Body)
	}
	file := SecretFileBody{File: []byte(encryptedFile)}
	if answer := call(t, api, key, http.MethodPost, "/v1/secrets", file); answer.Code != http.StatusCreated ||
		!strings.Contains(answer.Body.String(), version) {
		t.Errorf("a file: %d %s", answer.Code, answer.Body)
	}
	answer := call(t, api, key, http.MethodGet, one, nil)
	var got SecretFileBody
	if err := json.Unmarshal(answer.Body.Bytes(), &got); err != nil || string(got.File) != encryptedFile {
		t.Errorf("%d %s %v", answer.Code, answer.Body, err)
	}
	for method, path := range map[string]string{http.MethodPost: "/v1/secrets", http.MethodGet: one} {
		recorder := httptest.NewRecorder()
		api.Handler().ServeHTTP(recorder, httptest.NewRequest(method, path, nil))
		if recorder.Code != http.StatusUnauthorized {
			t.Errorf("%s without a signature: %d", method, recorder.Code)
		}
	}
}
