package main

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCompanion(t *testing.T) {
	directory := t.TempDir()
	t.Setenv("PATH", directory)
	var out, diagnostics bytes.Buffer
	c := &cli{stdin: strings.NewReader("given"), stdout: &out, stderr: &diagnostics}
	if err := c.run([]string{"convert", "--version"}); err == nil || !strings.Contains(err.Error(), "a4s-convert is not installed") {
		t.Errorf("it is not there, and the error is %v", err)
	}
	script := "#!/bin/sh\nread line\necho \"$line $*\"\necho why >&2\n[ \"$1\" = fine ]\n"
	if err := os.WriteFile(filepath.Join(directory, "a4s-convert"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := c.run([]string{"convert", "fine", "two words"}); err != nil || out.String() != "given fine two words\n" {
		t.Errorf("%v, and it says %q", err, out.String())
	}
	c.stdin = strings.NewReader("given")
	diagnostics.Reset()
	err := c.run([]string{"convert", "wrong"})
	if !errors.Is(err, errReported) || c.exitCode(err) != 1 || diagnostics.String() != "why\n" {
		t.Errorf("its error is told as %v, with %q", err, diagnostics.String())
	}
}
