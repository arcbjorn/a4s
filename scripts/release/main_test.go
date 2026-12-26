package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/arcbjorn/a4s/release"
)

func TestManifestOfABuild(t *testing.T) {
	dist := t.TempDir()
	write := func(name string) {
		if err := os.WriteFile(filepath.Join(dist, name), []byte(name), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	make := func() ([]byte, error) {
		return manifest("v0.3.0", strings.Repeat("ab", 20), "2026-01-02T03:04:05Z", "", false, dist, "../../release/parts.json")
	}
	write("SHA256SUMS")
	write("a4s-0.3.0-linux-amd64")
	if _, err := make(); err == nil {
		t.Error("a release without arm64 was made")
	}
	write("a4s-0.3.0-linux-arm64")
	write("a4s-0.3.0-darwin-arm64")
	write("a4s-convert-0.3.0-linux-amd64")
	raw, err := make()
	if err != nil {
		t.Fatal(err)
	}
	if again, err := make(); err != nil || !bytes.Equal(raw, again) {
		t.Errorf("the same files make another manifest: %v", err)
	}
	made, err := release.ParseManifest(raw)
	if err != nil {
		t.Fatal(err)
	}
	// Everything that install-beside.sh needs is there, for both machines.
	for _, arch := range []string{"amd64", "arm64"} {
		targets := map[string]bool{}
		for _, part := range made.For("linux", arch) {
			for _, target := range part.Files {
				targets[target] = true
			}
		}
		for _, target := range []string{"bin/a4s", "bin/caddy", "bin/containerd", "bin/containerd-shim-runc-v2", "bin/ctr",
			"bin/runc", "bin/sops", "cni/bridge", "cni/host-local", "cni/loopback"} {
			if !targets[target] {
				t.Errorf("%s: no %s", arch, target)
			}
		}
	}
	write("a4s-0.2.9-linux-amd64")
	if _, err := make(); err == nil {
		t.Error("a file of another version was taken")
	}
}

func TestNotesOfAVersion(t *testing.T) {
	changelog := filepath.Join(t.TempDir(), "CHANGELOG.md")
	if err := os.WriteFile(changelog, []byte("# Changelog\n\n## v0.3.1 (now)\n\n- later\n\n## v0.3.0 (then)\n\n- one\n### More\n- two\n\n## v0.2.0\n\n- old\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, version := range []string{"v0.3.0", "v0.3.0-rc.2"} {
		var out bytes.Buffer
		if err := notes(changelog, version, &out); err != nil || out.String() != "- one\n### More\n- two\n" {
			t.Errorf("%s: %q, %v", version, out.String(), err)
		}
	}
	if err := notes(changelog, "v0.3", &bytes.Buffer{}); err == nil {
		t.Error("there are notes for a version that is not there")
	}
}
