package node

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/arcbjorn/a4s/control"
)

// A file can name a key service at any address, and sops would ask it.
func TestSopsHasNoNetwork(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root")
	}
	files, version, dir := fakeSops(t, `{"A":"b"}`, 0)
	script, err := os.ReadFile(files.Command)
	if err != nil {
		t.Fatal(err)
	}
	look := "#!/bin/sh\n/usr/bin/readlink /proc/self/ns/net > " + dir + "/ns\n/bin/cat /proc/net/route > " + dir + "/routes\n"
	if err := os.WriteFile(files.Command, []byte(look+strings.TrimPrefix(string(script), "#!/bin/sh\n")), 0o700); err != nil {
		t.Fatal(err)
	}
	if got, err := fetch(t, files, control.SecretRef{Version: version, Key: "A"}); err != nil || got != "b" {
		t.Fatal(got, err)
	}
	own, _ := os.Readlink("/proc/self/ns/net")
	its, err := os.ReadFile(filepath.Join(dir, "ns"))
	if err != nil || own == "" || strings.TrimSpace(string(its)) == own {
		t.Errorf("sops has the network of the node: %q, %v", its, err)
	}
	if routes, err := os.ReadFile(filepath.Join(dir, "routes")); err != nil || strings.Count(string(routes), "\n") > 1 {
		t.Errorf("sops has a way out:\n%s%v", routes, err)
	}
}
