package main

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"

	a4snode "github.com/arcbjorn/a4s/node"
)

// A secret is bound where the goal declared it, not at the node's tmpfs path.
func TestSecretMountSpecsUseDeclaredDestination(t *testing.T) {
	specs := secretMountSpecs([]a4snode.SecretMount{
		{Name: "db", Version: "v1", Path: "/run/a4s/secrets/web-0/db", MountPath: "/run/secrets/db"},
	})
	if len(specs) != 1 {
		t.Fatalf("want one mount, got %d", len(specs))
	}
	if specs[0].Source != "/run/a4s/secrets/web-0/db" {
		t.Fatalf("source = %q, want the node's tmpfs path", specs[0].Source)
	}
	if specs[0].Destination != "/run/secrets/db" {
		t.Fatalf("destination = %q, want the declared mount path", specs[0].Destination)
	}
}

func TestSecretMountSpecsEmpty(t *testing.T) {
	if specs := secretMountSpecs(nil); len(specs) != 0 {
		t.Fatalf("no mounts should produce no specs, got %v", specs)
	}
}

func TestNameserversForContainers(t *testing.T) {
	host := func() []string { return []string{"192.0.2.1", "192.0.2.2"} }
	const own = "10.42.0.1"
	for _, test := range []struct {
		configured, dnsListen string
		containers, upstream  []string
		refused               bool
	}{
		{"", "", host(), host(), false},
		// This node's own is the only one: with another beside it, the first answer wins.
		{"", own + ":53", []string{own}, host(), false},
		{"198.51.100.1, 198.51.100.2", own + ":53", []string{own}, []string{"198.51.100.1", "198.51.100.2"}, false},
		{"198.51.100.1", "", []string{"198.51.100.1"}, []string{"198.51.100.1"}, false},
		// None of these is an address a container can ask on port 53.
		{"", ":53", host(), host(), false},
		{"", "0.0.0.0:53", host(), host(), false},
		{"", "127.0.0.1:53", host(), host(), false},
		{"", own + ":5353", host(), host(), false},
		// It would ask itself without end.
		{own + ",198.51.100.1", own + ":53", []string{own}, []string{"198.51.100.1"}, false},
		// The node can ask a server on the host's loopback, and a container cannot.
		{"127.0.0.53", own + ":53", []string{own}, []string{"127.0.0.53"}, false},
		{"127.0.0.53", "", nil, nil, true},
		{"0.0.0.0", "", nil, nil, true},
		{"0.0.0.0", own + ":53", nil, nil, true},
		{"resolver.example", "", nil, nil, true},
	} {
		got, err := nameserversFor(test.configured, test.dnsListen, host)
		if (err != nil) != test.refused || !slices.Equal(got.containers, test.containers) || !slices.Equal(got.upstream, test.upstream) {
			t.Errorf("nameservers %q with dns %q: got %+v and %v", test.configured, test.dnsListen, got, err)
		}
		// Only this server tells apart who may ask for external names.
		if own := got.own; own != "" && !slices.Equal(got.containers, []string{own}) || own == "" && !slices.Equal(got.containers, got.upstream) {
			t.Errorf("nameservers %q with dns %q: the server of the node is %q, and containers use %q", test.configured, test.dnsListen, own, got.containers)
		}
	}
}

func TestContainersGetThroughToTheirNameservers(t *testing.T) {
	names := nameservers{containers: []string{"10.42.0.1"}, upstream: []string{"127.0.0.53", "192.0.2.1", "2001:db8::1"}}
	// A container from before the resolver asks the host's, and never one on loopback.
	if got := names.reachable(); !slices.Equal(got, []string{"10.42.0.1", "192.0.2.1", "2001:db8::1"}) {
		t.Errorf("containers get through to %q", got)
	}
	if got := fmt.Sprint(names.upstreams()); got != "[127.0.0.53:53 192.0.2.1:53 [2001:db8::1]:53]" {
		t.Errorf("this node asks %s", got)
	}
	if got := (nameservers{containers: names.upstream, upstream: names.upstream}).reachable(); len(got) != 3 {
		t.Errorf("without a resolver of its own: %q", got)
	}
}

func TestAPendingRestartIsReported(t *testing.T) {
	file := filepath.Join(t.TempDir(), "reboot-required")
	if got := rebootRequired(file); got != 0 {
		t.Errorf("without the file: %d", got)
	}
	if err := os.WriteFile(file, []byte("*** System restart required ***\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := rebootRequired(file); got != 1 {
		t.Errorf("with the file: %d", got)
	}
}
