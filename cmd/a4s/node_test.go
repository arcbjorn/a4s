package main

import (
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
	host := func() []string { return []string{"192.0.2.1"} }
	for _, test := range []struct {
		configured, dnsListen string
		want                  []string
		refused               bool
	}{
		{"", "", []string{"192.0.2.1"}, false},
		{"", "10.42.0.1:53", []string{"10.42.0.1", "192.0.2.1"}, false},
		{"198.51.100.1, 198.51.100.2", "10.42.0.1:53", []string{"10.42.0.1", "198.51.100.1", "198.51.100.2"}, false},
		// None of these is an address a container can ask on port 53.
		{"", ":53", []string{"192.0.2.1"}, false},
		{"", "0.0.0.0:53", []string{"192.0.2.1"}, false},
		{"", "127.0.0.1:53", []string{"192.0.2.1"}, false},
		{"", "10.42.0.1:5353", []string{"192.0.2.1"}, false},
		{"127.0.0.53", "", nil, true},
		{"0.0.0.0", "", nil, true},
		{"resolver.example", "", nil, true},
	} {
		got, err := nameserversFor(test.configured, test.dnsListen, host)
		if (err != nil) != test.refused || !slices.Equal(got, test.want) {
			t.Errorf("nameservers %q with dns %q: got %q and %v", test.configured, test.dnsListen, got, err)
		}
	}
}
