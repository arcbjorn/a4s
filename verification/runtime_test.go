//go:build architecture

package verification_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/arcbjorn/a4s/control"
	"github.com/arcbjorn/a4s/node"
)

// Record the exact specification crossing the containerd adapter boundary.
// Embedded methods outside the placement path must never be reached.
type captureBackend struct {
	node.ContainerBackend
	spec    node.ContainerSpec
	started string
}

func (b *captureBackend) Pull(_ context.Context, ref string) (string, error) {
	_, digest, _ := strings.Cut(ref, "@")
	return digest, nil
}

func (b *captureBackend) Create(_ context.Context, spec node.ContainerSpec) (bool, error) {
	b.spec = spec
	return true, nil
}

func (b *captureBackend) Start(_ context.Context, id, log string) (node.BackendTask, error) {
	b.started = id
	return node.BackendTask{PID: 42}, nil
}

type localTransport struct{ dispatcher *node.Dispatcher }

func (l localTransport) Send(signed node.SignedAction) (node.DispatchResponse, error) {
	result, err := l.dispatcher.Dispatch(context.Background(), signed)
	return node.DispatchResponse{Result: &result}, err
}

func (localTransport) Close() error { return nil }

func TestFirstStartIncludesPreparedResources(t *testing.T) {
	goal, world := service("web"), inventory()
	goal.Workload.Volumes = []control.VolumeRef{{Name: "data", MountPath: "/data"}}
	goal.Workload.Secrets = []control.SecretRef{{Name: "config", Version: "v1", MountPath: "/run/config"}}
	scenario := control.Scenario{Goal: goal, World: world}
	check(t, scenario.NormalizeAndValidate())
	agent := control.PlacementAgent{}
	plan, err := agent.Propose(goal, world)
	check(t, err)
	kernel := control.Kernel{Policy: control.DefaultPolicy()}
	check(t, kernel.Authorize(agent.Descriptor(), goal, world, plan))

	dir := t.TempDir()
	pub, signer, err := ed25519.GenerateKey(rand.Reader)
	check(t, err)
	identity, key, err := ed25519.GenerateKey(rand.Reader)
	check(t, err)
	sealed, err := node.Seal("config", "v1", "alpha", identity, []byte("synthetic"))
	check(t, err)
	raw, err := json.Marshal(sealed)
	check(t, err)
	check(t, os.WriteFile(filepath.Join(dir, "config.v1.sealed"), raw, 0600))
	broker, err := node.NewFileBroker(dir, "alpha", key)
	check(t, err)
	secrets, err := node.NewSecrets(broker, filepath.Join(dir, "mounts"))
	check(t, err)
	defer secrets.Close()
	volumes, err := node.OpenVolumes(filepath.Join(dir, "volumes"), filepath.Join(dir, "ownership.json"))
	check(t, err)
	defer volumes.Close()
	desired, err := node.OpenDesiredState(filepath.Join(dir, "desired.json"))
	check(t, err)
	memory, err := node.NewMemoryNetwork("10.42.0.0/24")
	check(t, err)
	network := node.NewNetwork(memory)
	defer network.Close()

	// Mirror the lookup callbacks used by cmd/a4s/node.go.
	backend := &captureBackend{}
	runtime := node.NewContainerRuntime(backend)
	runtime.Namespaces = func(id string) string {
		attachment, err := network.Attachment(t.Context(), id)
		if err != nil {
			return ""
		}
		return attachment.Namespace
	}
	runtime.VolumeMountsFor = func(id string) []node.VolumeMountSpec {
		entry, _ := desired.Get(id)
		return volumes.Mounts(id, entry.Volumes)
	}
	runtime.SecretMountsFor = func(id string) []node.SecretMountSpec {
		var result []node.SecretMountSpec
		for _, mount := range secrets.Mounts(id) {
			result = append(result, node.SecretMountSpec{Source: mount.Path, Destination: mount.MountPath})
		}
		return result
	}
	dispatcher := &node.Dispatcher{
		NodeID: "alpha", Keys: map[string]ed25519.PublicKey{"control": pub},
		Runtime: &node.CompositeRuntime{Containers: runtime, Networks: network, Volumes: volumes, Secrets: secrets},
		Desired: desired, Ledger: node.NewMemoryLedger(), Now: time.Now, IdentityKey: key,
	}
	executor := node.NewRemoteExecutor("alpha", "control", signer, localTransport{dispatcher})
	executor.NodeKeys = map[string]ed25519.PublicKey{"alpha": identity}
	executor.RequireAttestation = true
	executor.Bind(goal.ID, plan.ID, plan.BasedOnRevision, "test-lease")
	for _, action := range plan.Actions {
		evidence, err := executor.Execute(action)
		check(t, err)
		check(t, control.AdmitActionEvidence(action, evidence))
		world, err = control.Project(world, evidence)
		check(t, err)
	}
	id := "web-0"
	entry, ok := desired.Get(id)
	if !ok || !entry.Running || backend.started != id || backend.spec.ID != id {
		t.Fatal("did not reach first start")
	}
	if runtime.Namespace(id) == "" || len(runtime.VolumeMountsFor(id)) != 1 || len(runtime.SecretMountsFor(id)) != 1 {
		t.Fatal("test setup did not prepare all three resources")
	}
	if backend.spec.Namespace != runtime.Namespace(id) {
		t.Errorf("created namespace %q, attached %q", backend.spec.Namespace, runtime.Namespace(id))
	}
	if len(backend.spec.VolumeMounts) != 1 {
		t.Errorf("created with %d data mounts", len(backend.spec.VolumeMounts))
	}
	if len(backend.spec.SecretMounts) != 1 {
		t.Errorf("created with %d secret mounts", len(backend.spec.SecretMounts))
	}
	if entry.Probe.Port != goal.Workload.Port {
		t.Errorf("desired endpoint port %d, workload port %d", entry.Probe.Port, goal.Workload.Port)
	}
}

// Accept the admin request without contacting a server. Inspect what a
// successful config load actually told the gateway to serve.
type adminRecorder struct{ body []byte }

func (a *adminRecorder) RoundTrip(req *http.Request) (*http.Response, error) {
	defer req.Body.Close()
	var err error
	a.body, err = io.ReadAll(req.Body)
	return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, err
}

func TestRouteEvidenceRequiresServingEndpoint(t *testing.T) {
	admin := &adminRecorder{}
	gateway, err := node.NewCaddyGateway(node.CaddyConfig{Client: &http.Client{Transport: admin}, TLSInternal: true})
	check(t, err)
	router := node.NewRouter(gateway)
	router.Endpoints = func(string) []control.Endpoint { return nil }
	action := control.Action{ID: "publish", Kind: control.ActionPublishRoute, Node: "alpha", Target: "web.example", Workload: "web", Port: 443, Exposure: "tailnet"}
	evidence, err := router.Execute(t.Context(), action)
	if err != nil {
		t.Logf("empty route refused: %v", err)
		return
	}
	if evidence.Kind != control.EvidenceRouteReachable {
		return
	}
	if !json.Valid(admin.body) {
		t.Fatal("no valid gateway request")
	}
	var compact bytes.Buffer
	check(t, json.Compact(&compact, admin.body))
	if bytes.Contains(compact.Bytes(), []byte(`"status_code":503`)) {
		t.Error("route reported reachable while configured to return 503")
	}
}

func TestAbsentResolverCannotConfirmPublication(t *testing.T) {
	zone := control.ServiceZone{Node: "alpha", Records: map[string][]control.ResolvedEndpoint{
		"web.a4s.internal": {{Address: "10.42.0.2", Port: 8080}},
	}}
	runtime := &node.CompositeRuntime{}
	action := control.Action{Kind: control.ActionPublishZone, Target: "alpha", Node: "alpha", Zone: &zone}
	evidence, err := runtime.Execute(t.Context(), action)
	if err != nil {
		return
	}
	if control.AdmitActionEvidence(action, evidence) != nil {
		return
	}
	next, err := control.Project(inventory(), evidence)
	check(t, err)
	if next.Nodes["alpha"].ZoneFingerprint == zone.Fingerprint() {
		t.Error("confirmed installation with no DNS resolver")
	}
}

func TestFirewallDryRunCannotConfirmEnforcement(t *testing.T) {
	world := inventory()
	policy, err := control.CompilePolicies(world, nil, nil, "alpha")
	check(t, err)
	runtime := &node.CompositeRuntime{Firewall: node.NewFirewall(node.FirewallConfig{DryRun: true})}
	action := control.Action{Kind: control.ActionApplyPolicy, Target: "alpha", Node: "alpha", Policy: &policy}
	evidence, err := runtime.Execute(t.Context(), action)
	check(t, err)
	if control.AdmitActionEvidence(action, evidence) != nil {
		return
	}
	next, err := control.Project(world, evidence)
	check(t, err)
	if next.Nodes["alpha"].PolicyFingerprint == policy.Fingerprint() {
		t.Error("simulation recorded as installed firewall policy")
	}
}
