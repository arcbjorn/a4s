package node

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLogRotation(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "web-0.log")
	// The shim's side: one handle for the life of the task, opened to append.
	log, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o640)
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()
	rotator := LogRotator{Dir: dir, MaxBytes: 10, Keep: 2}
	read := func(name string) string {
		raw, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			return "missing"
		}
		return string(raw)
	}
	for _, entry := range []string{"first-----x", "second----x", "third-----x"} {
		if _, err := log.WriteString(entry); err != nil {
			t.Fatal(err)
		}
		if err := rotator.Rotate(); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := log.WriteString("now"); err != nil {
		t.Fatal(err)
	}
	// Under the limit, so nothing moves.
	if err := rotator.Rotate(); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{
		"web-0.log": "now", "web-0.log.1": "third-----x", "web-0.log.2": "second----x", "web-0.log.3": "missing",
	} {
		if got := read(name); got != want {
			t.Errorf("%s holds %q, want %q", name, got, want)
		}
	}
}

// Losing the only copy of a log is worse than a full one.
func TestLogIsNotCutWithoutACopy(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"api-0.log", "web-0.log"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(strings.Repeat("x", 20)), 0o640); err != nil {
			t.Fatal(err)
		}
	}
	// A directory where the copy should go makes it fail.
	if err := os.Mkdir(filepath.Join(dir, "api-0.log.1"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := (LogRotator{Dir: dir, MaxBytes: 10, Keep: 1}).Rotate(); err == nil {
		t.Fatal("a failed copy went unreported")
	}
	for name, want := range map[string]int64{"api-0.log": 20, "web-0.log": 0} {
		info, err := os.Stat(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		if info.Size() != want {
			t.Errorf("%s has %d bytes, want %d", name, info.Size(), want)
		}
	}
	if err := (LogRotator{Dir: dir}).Rotate(); err != nil {
		t.Fatalf("a rotator without a limit did something: %v", err)
	}
}
