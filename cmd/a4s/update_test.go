package main

import (
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/arcbjorn/a4s/obs"
	"github.com/arcbjorn/a4s/source"
	"github.com/arcbjorn/a4s/update"
)

func TestTheWantedReleaseIsHandedOn(t *testing.T) {
	file := filepath.Join(t.TempDir(), "wanted-release.json")
	wanted := &wantedRelease{path: "release.json", file: file, logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	take := func(content string, changed bool) source.Result {
		result := source.Result{Changed: changed}
		if content != "" {
			result.Release = []byte(content)
		}
		wanted.take(&result)
		return result
	}

	if result := take(` {"version": "v0.3.0"} `, true); len(result.Rejected) > 0 {
		t.Fatal(result.Rejected)
	}
	raw, err := os.ReadFile(file)
	if err != nil || string(raw) != `{"version":"v0.3.0"}` {
		t.Fatalf("%s, %v", raw, err)
	}

	// The unit is started by a write, so the same wish in another commit is none.
	past := time.Now().Add(-time.Hour)
	if err := os.Chtimes(file, past, past); err != nil {
		t.Fatal(err)
	}
	take(`{"version":"v0.3.0"}`, true)
	take("", false)
	if info, err := os.Stat(file); err != nil || time.Since(info.ModTime()) < time.Minute {
		t.Errorf("it was written again: %v", err)
	}

	// What makes no sense is told, and the wish from before stays.
	for _, bad := range []string{`{}`, `{"version":"main"}`, `{"channel":"nightly"}`, `{"version":"v0.3.0","channel":"stable"}`, `[]`} {
		if result := take(bad, true); result.Rejected["release.json"] == "" {
			t.Errorf("%s was taken", bad)
		}
	}
	if again, err := os.ReadFile(file); err != nil || string(again) != string(raw) {
		t.Errorf("%s, %v", again, err)
	}

	take("", true)
	if _, err := os.Stat(file); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the wish is still there: %v", err)
	}
	(*wantedRelease)(nil).take(&source.Result{Changed: true})
}

func TestUpdateMetrics(t *testing.T) {
	for name, test := range map[string]struct {
		status update.Status
		want   []string
	}{
		"up to date": {update.Status{Running: "v0.3.0", Newest: "v0.3.0", Security: true},
			[]string{"a4s_update_available 0", "a4s_update_security 0", "a4s_update_pending 0", "a4s_update_failed 0"}},
		"a later one": {update.Status{Running: "v0.3.0", Newest: "v0.3.1", Security: true},
			[]string{"a4s_update_available 1", "a4s_update_security 1"}},
		"went back": {update.Status{Running: "v0.3.0", Newest: "v0.3.1", Pending: "x", Failed: &update.Failure{Version: "v0.3.1"}},
			[]string{"a4s_update_pending 1", "a4s_update_failed 1", "a4s_update_security 0"}},
		"never ran": {update.Status{}, []string{"a4s_update_available 0", "a4s_update_checked_timestamp_seconds 0"}},
	} {
		metrics := obs.NewMetrics()
		recordUpdate(metrics, test.status)
		text := metrics.Text()
		for _, line := range test.want {
			if !strings.Contains(text, "\n"+line+"\n") {
				t.Errorf("%s: no %q in\n%s", name, line, text)
			}
		}
	}
}
