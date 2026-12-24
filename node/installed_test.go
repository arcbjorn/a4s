package node

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"testing"

	"github.com/arcbjorn/a4s/control"
)

func zoneFor(node string) control.ServiceZone {
	return control.ServiceZone{Node: node, Records: map[string][]control.ResolvedEndpoint{
		control.ServiceName("api"): {{Address: "10.88.0.2", Port: 8000, Local: true}}}}
}

// The names a node had come back with it, before the server does.
func TestServiceNamesSurviveARestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state", "zone.json")
	if err := os.Mkdir(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	open := func(node string) (*Resolver, error) {
		resolver := NewResolver(node)
		resolver.StatePath = path
		return resolver, resolver.Restore()
	}
	first, err := open("alpha")
	if err != nil {
		t.Fatalf("a new node has no zone yet, and that is no failure: %v", err)
	}
	if err := first.Apply(zoneFor("alpha")); err != nil {
		t.Fatal(err)
	}
	second, err := open("alpha")
	if err != nil {
		t.Fatal(err)
	}
	if got := second.Lookup("api"); len(got) != 1 || got[0] != "10.88.0.2" {
		t.Fatalf("after a restart api resolves to %v", got)
	}

	// Addresses are only right on the node they were computed for.
	other, err := open("beta")
	if served := other.Lookup("api"); err == nil || len(served) > 0 {
		t.Fatalf("a zone of another node was served: %v", err)
	}
	if err := os.WriteFile(path, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	damaged, err := open("alpha")
	if served := damaged.Lookup("api"); err == nil || len(served) > 0 {
		t.Fatalf("a damaged zone was not reported: %v", err)
	}
	if err := damaged.Apply(zoneFor("alpha")); err != nil {
		t.Fatalf("a damaged zone cannot be replaced: %v", err)
	}
}

// A zone that could not be kept was not accepted, and the server is told.
func TestZoneThatCannotBeKeptIsAnError(t *testing.T) {
	router := &CompositeRuntime{Resolver: NewResolver("alpha")}
	router.Resolver.StatePath = filepath.Join(t.TempDir(), "missing", "zone.json")
	zone := zoneFor("alpha")
	if _, err := router.Execute(context.Background(), control.Action{
		Kind: control.ActionPublishZone, Node: "alpha", Zone: &zone}); err == nil {
		t.Fatal("the zone was confirmed although it could not be kept")
	}
}

// Said the second time too: the repeat is what the server hears after it has
// lost track of the node.
func TestRepeatedRehearsalIsStillARehearsal(t *testing.T) {
	firewall := NewFirewall(FirewallConfig{DryRun: true})
	action := control.Action{Kind: control.ActionApplyPolicy, Node: "alpha", Policy: apiPolicy()}
	for _, when := range []string{"first", "repeated"} {
		evidence, err := firewall.Execute(context.Background(), action)
		if err != nil {
			t.Fatal(err)
		}
		if evidence.Observed["dry_run"] != "true" {
			t.Fatalf("%s: the rehearsal reads as installed: %v", when, evidence.Observed)
		}
	}
}

// A node can leave and return between two looks. The session tells.
func TestSessionsAreTold(t *testing.T) {
	registry := NewRegistry()
	open := func() uint64 {
		server, node := net.Pipe()
		t.Cleanup(func() { node.Close() })
		registry.add(newNodeConnection("base", server, server, func(ended *NodeConnection, _ error) {
			registry.release(ended)
		}))
		return registry.Sessions()["base"]
	}
	defer registry.CloseAll()
	first := open()
	if again := registry.Sessions()["base"]; first == 0 || again != first {
		t.Fatalf("one session is counted as %d and then %d", first, again)
	}
	if second := open(); second == first {
		t.Fatal("a new session looks like the old one")
	}
}

// Moving a secret inside the container needs a new container and no new
// material, so the node reports the place it was asked for.
func TestSecretIsReportedWhereItIsAskedFor(t *testing.T) {
	broker, _, _ := sealedFixture(t, secretValue)
	secrets, err := NewSecrets(broker, filepath.Join(t.TempDir(), "secrets"))
	if err != nil {
		t.Fatal(err)
	}
	ref := secretRef()
	for _, path := range []string{ref.MountPath, "/run/elsewhere"} {
		ref := ref
		ref.MountPath = path
		evidence, err := secrets.Execute(context.Background(), control.Action{
			Kind: control.ActionMountSecret, Target: "web-0", Workload: "web", Secret: &ref})
		if err != nil {
			t.Fatal(err)
		}
		if got := evidence.Observed["mounted_at"]; got != path {
			t.Fatalf("asked for %s, reported %q", path, got)
		}
		if mounts := secrets.Mounts("web-0"); len(mounts) != 1 || mounts[0].MountPath != path {
			t.Fatalf("asked for %s, mounted %+v", path, mounts)
		}
	}
}
