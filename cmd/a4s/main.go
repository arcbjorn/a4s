package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"
)

// cli is the process boundary every command reads and writes through.
//
// Commands take it rather than reaching for os.Stdout directly, so a test can
// drive the real command code with buffers and assert on exactly what an
// operator would see. Results go to stdout, where they can be piped; usage and
// diagnostics go to stderr, so they never contaminate a result.
type cli struct {
	stdin  io.Reader
	stdout io.Writer
	stderr io.Writer
}

func main() {
	c := &cli{stdin: os.Stdin, stdout: os.Stdout, stderr: os.Stderr}
	os.Exit(c.exitCode(c.run(os.Args[1:])))
}

// exitCode maps a command's outcome to a process status, reporting any error.
//
// A help request is a successful run: the flag package has already printed the
// command's usage, and exiting non-zero would make "a4s validate -h" look like
// a failure to every script and service manager that checks it.
func (c *cli) exitCode(err error) int {
	if err == nil || errors.Is(err, flag.ErrHelp) {
		return 0
	}
	if !errors.Is(err, errReported) {
		fmt.Fprintln(c.stderr, "a4s:", err)
	}
	return 1
}

// signalContext cancels on interrupt or SIGTERM so a daemon shuts down cleanly
// rather than leaving node connections half-open or a dispatch half-applied.
// Both daemons use it, because both run under a service manager that stops them
// with SIGTERM.
func signalContext() (context.Context, context.CancelFunc) {
	return signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
}
