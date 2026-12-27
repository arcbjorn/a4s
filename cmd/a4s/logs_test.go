package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestLogsOfAnApp(t *testing.T) {
	directory := t.TempDir()
	put := func(name, text string) { writeFile(t, filepath.Join(directory, name), text) }
	put("agent-0.log", "one\ntwo\nthree\n")
	put("agent-two-0.log", "somebody else\n")
	put("agent-0.log.1", "older\n")
	if out := mustRun(t, "logs", "agent", "--dir", directory, "--lines", "2"); out != "two\nthree\n" {
		t.Errorf("one copy: %q", out)
	}
	put("shop-0.web.log", "a\n")
	put("shop-1.web.log", "b") // it is in the middle of a line
	if out := mustRun(t, "logs", "shop", "--dir", directory); out != "shop-0.web | a\nshop-1.web | b\n" {
		t.Errorf("two copies: %q", out)
	}
	put("loud-0.log", "\x1b]0;title\x07\x1b[2Jtabs\tstay, \u00fcml\u00e4uts too\u009b\r\n")
	if out := mustRun(t, "logs", "loud", "--dir", directory); out != `\x1b]0;title\x07\x1b[2Jtabs`+"\tstay, \u00fcml\u00e4uts too"+`\x9b`+"\n" {
		t.Errorf("a terminal would obey this: %q", out)
	}
	put("long-0.log", strings.Repeat("x", mostOfALog)+"\nlast\n")
	if out := mustRun(t, "logs", "long", "--dir", directory); out != "last\n" {
		t.Errorf("of a long log it says %d bytes", len(out))
	}
	for _, args := range [][]string{{}, {"nobody", "--dir", directory}, {"agent", "--dir", directory + "/none"}} {
		if _, _, err := runCLI(t, append([]string{"logs"}, args...)...); err == nil {
			t.Errorf("%v was taken", args)
		}
	}
}

// patientBuffer can be written and read at the same time.
type patientBuffer struct {
	mu sync.Mutex
	bytes.Buffer
}

func (b *patientBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.Buffer.Write(p)
}

func (b *patientBuffer) said() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.String()
}

func TestLogsGoOn(t *testing.T) {
	directory := t.TempDir()
	first := writeFile(t, filepath.Join(directory, "agent-0.log"), "before\n")
	out := &patientBuffer{}
	ctx, stop := context.WithCancel(context.Background())
	ended := make(chan error, 1)
	go func() {
		ended <- (&cli{stdout: out}).followLogs(ctx, directory, "agent", map[string]int64{first: int64(len("before\n"))}, time.Millisecond)
	}()
	expect := func(want string) {
		t.Helper()
		for deadline := time.Now().Add(5 * time.Second); out.said() != want; time.Sleep(time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("it says %q, want %q", out.said(), want)
			}
		}
	}
	file, err := os.OpenFile(first, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.WriteString("more\n"); err != nil {
		t.Fatal(err)
	}
	file.Close()
	expect("more\n")
	writeFile(t, first, "anew\n") // shorter than what was read
	expect("more\nanew\n")
	stop()
	if err := <-ended; err != nil {
		t.Error(err)
	}
}
