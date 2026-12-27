// Command a4s-convert turns Kubernetes objects into goals and goals into Kubernetes objects.
//
// It asks no server and changes nothing that runs. What comes out is a file that somebody
// reads and submits, and the server judges it like any other.
//
// It is a program of its own and no part of a4s, which starts it for "a4s convert". The types
// of Kubernetes come with about a hundred packages, and a4s runs as root on every node and
// inside of containers. None of that belongs there.
package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
)

// Injected at link time, like those of a4s.
var (
	version = "0.6.0-dev"
	commit  = ""
	date    = ""
)

// cli is what a command reads and writes through, so that a test can look at all of it.
type cli struct {
	stdin  io.Reader
	stdout io.Writer
	stderr io.Writer
}

func main() {
	c := &cli{stdin: os.Stdin, stdout: os.Stdout, stderr: os.Stderr}
	if err := c.convert(os.Args[1:]); err != nil && !errors.Is(err, flag.ErrHelp) {
		fmt.Fprintln(os.Stderr, "a4s convert:", err)
		os.Exit(1)
	}
}
