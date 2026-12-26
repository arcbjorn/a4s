package node

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

// A part of a volume is looked for inside of it, whatever its users have put there.
func TestAPartOfAVolumeStaysInside(t *testing.T) {
	directory := t.TempDir()
	volume, outside := filepath.Join(directory, "volume"), filepath.Join(directory, "outside")
	must := func(errs ...error) {
		t.Helper()
		if err := errors.Join(errs...); err != nil {
			t.Fatal(err)
		}
	}
	must(os.MkdirAll(filepath.Join(volume, "data/deep"), 0o750), os.MkdirAll(outside, 0o700),
		os.WriteFile(filepath.Join(volume, "file"), []byte("x"), 0o600),
		os.Symlink(outside, filepath.Join(volume, "link")), os.Symlink("data", filepath.Join(volume, "inner")),
		os.Symlink("../outside", filepath.Join(volume, "data/up")))
	for _, part := range []string{"data", "data/deep", "file", "new", "new/below", "data/new"} {
		fd, err := openPart(volume, part)
		if err != nil {
			t.Errorf("%s: %v", part, err)
			continue
		}
		unix.Close(fd)
		if _, err := os.Lstat(filepath.Join(volume, part)); err != nil {
			t.Errorf("%s: %v", part, err)
		}
	}
	// What is made belongs to whoever has the volume, and has its mode.
	info, err := os.Stat(filepath.Join(volume, "new/below"))
	must(err)
	like, err := os.Stat(volume)
	must(err)
	if info.Mode() != like.Mode() {
		t.Errorf("mode %v, and the volume has %v", info.Mode(), like.Mode())
	}
	for _, part := range []string{"link", "link/new", "inner", "inner/deep", "data/up", "data/up/new", "../outside", "/etc", "file/new"} {
		if fd, err := openPart(volume, part); err == nil {
			unix.Close(fd)
			t.Errorf("%s was opened", part)
		}
	}
	entries, err := os.ReadDir(outside)
	must(err)
	if len(entries) > 0 {
		t.Errorf("something was made outside: %v", entries)
	}
}

// What is released is never emptied: it can be a volume.
func TestReleasingAPartRemovesNothingBelow(t *testing.T) {
	place := filepath.Join(t.TempDir(), "part")
	if err := errors.Join(os.Mkdir(place, 0o700), os.WriteFile(filepath.Join(place, "data"), nil, 0o600)); err != nil {
		t.Fatal(err)
	}
	if err := releasePart(place); err == nil {
		t.Error("it was removed with what is in it")
	}
	if _, err := os.Stat(filepath.Join(place, "data")); err != nil {
		t.Errorf("the data: %v", err)
	}
	if err := releasePart(filepath.Join(t.TempDir(), "never")); err != nil {
		t.Errorf("one that is not there: %v", err)
	}
}

// Bound as root, on a machine that can be lost: this is what a container gets.
func TestBindingAPart(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("mounting needs root")
	}
	directory := t.TempDir()
	volume, place := filepath.Join(directory, "volume"), filepath.Join(directory, "part")
	if err := errors.Join(os.MkdirAll(filepath.Join(volume, "a/b"), 0o755), os.WriteFile(filepath.Join(volume, "a/b/x"), []byte("x"), 0o600)); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := bindPart(volume, "a/b", place); err != nil {
			t.Fatal(err)
		}
		if raw, err := os.ReadFile(filepath.Join(place, "x")); err != nil || string(raw) != "x" {
			t.Errorf("%q, %v", raw, err)
		}
		if err := releasePart(place); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := os.Stat(filepath.Join(volume, "a/b/x")); err != nil {
		t.Errorf("the data: %v", err)
	}
}
