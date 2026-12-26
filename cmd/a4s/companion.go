package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
)

// errReported says that a companion has failed and has already said why.
var errReported = errors.New("it did not succeed")

// companion runs a command that is a program of its own, as git and kubectl do. It is one
// because of what it is built from, which has no place in a program that runs on a node.
//
// The one next to this program counts, so that both are from the same release.
func (c *cli) companion(name string, args []string) error {
	path := ""
	if own, err := os.Executable(); err == nil {
		beside := filepath.Join(filepath.Dir(own), name)
		if info, err := os.Stat(beside); err == nil && !info.IsDir() {
			path = beside
		}
	}
	if path == "" {
		found, err := exec.LookPath(name)
		if err != nil {
			return fmt.Errorf("%s is not installed; it is part of every release and belongs next to a4s, "+
				"or build it with: go build ./cmd/%s", name, name)
		}
		path = found
	}
	command := exec.Command(path, args...)
	command.Stdin, command.Stdout, command.Stderr = c.stdin, c.stdout, c.stderr
	err := command.Run()
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return errReported
	}
	return err
}
