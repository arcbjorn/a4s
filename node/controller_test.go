package node

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/arcbjorn/a4s/control"
)

// testController is a server's identity, and what a node needs to believe it.
func testController(t *testing.T) (ControllerIdentity, ControllerTrust) {
	t.Helper()
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return ControllerIdentity{KeyID: "control-1", Key: private},
		ControllerTrust{Keys: map[string]ed25519.PublicKey{"control-1": public}}
}

// enroll runs both sides of one handshake.
func enroll(t *testing.T, self ControllerIdentity, trust ControllerTrust) (server, node error) {
	t.Helper()
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	serverConn, nodeConn := net.Pipe()
	defer serverConn.Close()
	defer nodeConn.Close()
	done := make(chan error, 1)
	go func() {
		_, _, err := acceptNode(serverConn, map[string]ed25519.PublicKey{"base": public}, self, 2*time.Second)
		serverConn.Close()
		done <- err
	}()
	_, _, node = connectToServer(nodeConn, "base", private, trust, 2*time.Second)
	nodeConn.Close()
	return <-done, node
}

// Whoever answers at the server's address has to hold the key it names. Before the
// second version of the handshake it was enough to know the name.
func TestNodeRefusesAServerWithoutTheKey(t *testing.T) {
	_, trust := testController(t)
	impostor, _ := testController(t)
	_, err := enroll(t, impostor, trust)
	if err == nil || !strings.Contains(err.Error(), "failed to prove") {
		t.Fatalf("a node enrolled with a server that has another key: %v", err)
	}
}

// A server from before version 2 cannot prove anything, and a node must not fall back to
// believing it: whoever is on the path could ask for that.
func TestNodeDoesNotFallBackToTheUnprovenHandshake(t *testing.T) {
	_, trust := testController(t)
	_, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	serverConn, nodeConn := net.Pipe()
	defer serverConn.Close()
	defer nodeConn.Close()
	go func() {
		var hello Hello
		_ = json.NewDecoder(serverConn).Decode(&hello)
		_ = json.NewEncoder(serverConn).Encode(Challenge{
			Version: unprovenHandshake, Nonce: strings.Repeat("A", 43), ServerKey: "control-1",
		})
	}()
	if _, _, err := connectToServer(nodeConn, "base", private, trust, 2*time.Second); err == nil {
		t.Fatal("a node accepted a server that proves nothing")
	}
}

// Once a node has served the controller that took over, the one before is turned away by
// the node, learns why, and stands down. Another one that took over as often is too.
func TestReplacedControllerIsRefused(t *testing.T) {
	self, trust := testController(t)
	path := filepath.Join(t.TempDir(), "controller.json")
	var err error
	if trust.Epochs, err = OpenControllerEpochs(path); err != nil {
		t.Fatal(err)
	}
	first := self
	second := self
	if second.Epoch, err = control.NextEpoch(first.Epoch); err != nil {
		t.Fatal(err)
	}
	if server, node := enroll(t, first, trust); server != nil || node != nil {
		t.Fatalf("the first controller: %v, %v", server, node)
	}
	if server, node := enroll(t, second, trust); server != nil || node != nil {
		t.Fatalf("the one that took over: %v, %v", server, node)
	}
	// What the node knows has to outlast it.
	if trust.Epochs, err = OpenControllerEpochs(path); err != nil {
		t.Fatal(err)
	}
	twin := self
	if twin.Epoch, err = control.NextEpoch(first.Epoch); err != nil {
		t.Fatal(err)
	}
	for name, late := range map[string]ControllerIdentity{"the first": first, "another at the same number": twin} {
		server, node := enroll(t, late, trust)
		var superseded *SupersededError
		if !errors.As(server, &superseded) || superseded.Epoch != second.Epoch {
			t.Errorf("%s controller was not told that it was replaced: %v", name, server)
		}
		if node == nil {
			t.Errorf("the node enrolled with %s controller", name)
		}
	}
	if server, node := enroll(t, second, trust); server != nil || node != nil {
		t.Fatalf("the present controller after that: %v, %v", server, node)
	}
}

// What an old node says beside its signature could be from anybody on the way, and must
// not stop a controller.
func TestUnsignedWordOfALaterControllerIsRefused(t *testing.T) {
	self, _ := testController(t)
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	serverConn, nodeConn := net.Pipe()
	defer serverConn.Close()
	defer nodeConn.Close()
	done := make(chan error, 1)
	go func() {
		_, _, err := acceptNode(serverConn, map[string]ed25519.PublicKey{"base": public}, self, 2*time.Second)
		done <- err
	}()
	encoder, decoder := json.NewEncoder(nodeConn), json.NewDecoder(nodeConn)
	var challenge Challenge
	if err := errors.Join(encoder.Encode(Hello{Version: unprovenHandshake, NodeID: "base"}), decoder.Decode(&challenge)); err != nil {
		t.Fatal(err)
	}
	nonce, err := base64.RawStdEncoding.DecodeString(challenge.Nonce)
	if err != nil {
		t.Fatal(err)
	}
	payload, err := challengePayload("base", nonce, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := encoder.Encode(Proof{
		Version: unprovenHandshake, NodeID: "base", SupersededBy: "99-x",
		Signature: base64.RawStdEncoding.EncodeToString(ed25519.Sign(private, payload)),
	}); err != nil {
		t.Fatal(err)
	}
	var answer Enrolled
	if err := decoder.Decode(&answer); err != nil || answer.Accepted {
		t.Fatalf("accepted: %v, %v", answer.Accepted, err)
	}
	var superseded *SupersededError
	if err := <-done; err == nil || errors.As(err, &superseded) {
		t.Fatalf("an unsigned claim is believed: %v", err)
	}
}

// A node of the version before refuses what it cannot read, so it is not sent that.
func TestOldNodeGetsWhatItCanRead(t *testing.T) {
	create := createOnBase("web-0")
	create.UID = "al-abc"
	if got, err := forOldNode("base", create); err != nil || got.UID != "" || create.UID == "" {
		t.Fatalf("%+v, %v", got, err)
	}
	for name, action := range map[string]control.Action{
		"restart":    {Kind: control.ActionRestartAllocation},
		"init step":  {Kind: control.ActionStartInit},
		"containers": {Kind: control.ActionCreateAllocation, Group: &control.ContainerGroup{}},
		"new probe":  {Kind: control.ActionProbeReadiness, Probe: &control.ProbeTarget{Failures: 3}},
	} {
		if _, err := forOldNode("base", action); err == nil {
			t.Errorf("%s is sent to a node that does not know it", name)
		}
	}
}

// A server that lost the last hours of its history asks for a run again that is done.
func TestJobIsNotRunTwiceForOneSlot(t *testing.T) {
	action := createOnBase("dump-0")
	slot := time.Date(2026, 7, 1, 3, 0, 0, 0, time.UTC)
	action.Job = &control.JobTerms{Slot: slot, Completions: 1, Deadline: control.Duration(time.Hour)}
	held := reservation(action)
	if held.ranFor(action) {
		t.Error("a copy that was never started counts as having run")
	}
	held.Launched, held.UID = true, "al-old"
	if !held.ranFor(action) {
		t.Error("the same run would be made again")
	}
	action.Job.Slot = slot.Add(24 * time.Hour)
	if held.ranFor(action) {
		t.Error("the run of the next day is taken for this one")
	}
}

// A damaged record is not the same as none.
func TestDamagedEpochIsNotForgotten(t *testing.T) {
	path := filepath.Join(t.TempDir(), "controller.json")
	if err := os.WriteFile(path, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenControllerEpochs(path); err == nil {
		t.Fatal("a damaged record was read as no record")
	}
}

// stalledBackend never finishes a pull until it is told to give up.
type stalledBackend struct {
	*supervisedBackend
	pulling, gaveUp chan struct{}
}

func (s *stalledBackend) Pull(ctx context.Context, _ string) (string, error) {
	close(s.pulling)
	<-ctx.Done()
	close(s.gaveUp)
	return "", ctx.Err()
}

// An image that does not arrive must not keep anything else from the node, and the node
// must stop asking for it once the server gives up.
func TestStalledPullLeavesTheNodeReachable(t *testing.T) {
	fixture := newEnrollFixture(t)
	defer fixture.stop()
	stalled := &stalledBackend{
		supervisedBackend: fixture.backend, pulling: make(chan struct{}), gaveUp: make(chan struct{}),
	}
	fixture.dispatcher.Runtime = NewContainerRuntime(stalled)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		_ = DialServer(ctx, "tcp", fixture.listener.Addr().String(), "base", fixture.nodeKey, fixture.dispatcher, 2*time.Second)
	}()
	waitForNode(t, fixture.registry, "base")

	deployment := boundExecutor(fixture).Fork()
	deployment.Bind("web-public", "placement-r0", 0, "lease-1")
	pulls, giveUp := context.WithCancel(context.Background())
	pulled := make(chan error, 1)
	go func() {
		_, err := deployment.ExecuteContext(pulls, control.Action{
			ID: "pull", Kind: control.ActionPullImage, Target: testImage, Workload: "web", Node: "base", Image: testImage,
		})
		pulled <- err
	}()
	<-stalled.pulling

	repair := boundExecutor(fixture).Fork()
	repair.Bind("api", "placement-r0", 0, "lease-2")
	done := make(chan error, 1)
	go func() {
		action := createOnBase("api-0")
		action.Workload = "api"
		_, err := repair.Execute(action)
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("a create beside the pull: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a pull that stalls keeps the node from everything else")
	}

	giveUp()
	select {
	case <-stalled.gaveUp:
	case <-time.After(5 * time.Second):
		t.Fatal("the node goes on with a pull that was withdrawn")
	}
	if err := <-pulled; err == nil {
		t.Fatal("a pull that was given up is reported as done")
	}
	if _, connected := fixture.registry.Get("base"); !connected {
		t.Fatal("giving up a pull ended the session")
	}
}

// The control group of a process is one line of a file, and version 1 has others.
func TestUnifiedGroup(t *testing.T) {
	for raw, want := range map[string]string{
		"0::/a4s/web-0\n":               "/a4s/web-0",
		"12:memory:/x\n0::/a4s/web-0\n": "/a4s/web-0",
		"12:memory:/x\n":                "",
		"0::/../../etc\n":               "",
		"0::relative\n":                 "",
	} {
		got, err := unifiedGroup([]byte(raw))
		if got != want || (err == nil) != (want != "") {
			t.Errorf("%q: %q, %v", raw, got, err)
		}
	}
}
