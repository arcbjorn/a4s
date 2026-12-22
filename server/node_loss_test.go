package server

import (
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/arcbjorn/a4s/control"
)

// Retiring a machine is taking it out of the inventory. History still mentions
// it, and that must not stop the goals that have nothing to do with it.
func TestRetiredNodeDoesNotSuspendGoals(t *testing.T) {
	path := filepath.Join(t.TempDir(), "events.jsonl")
	first := openServer(t, path)
	if err := first.Submit(testGoal()); err != nil {
		t.Fatal(err)
	}
	if err := first.Cordon("base", "retiring", "arc"); err != nil {
		t.Fatal(err)
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}

	world := baseWorld()
	successor := *world.Nodes["base"]
	successor.ID = "successor"
	world.Nodes = map[string]*control.Node{"successor": &successor}
	restarted, err := Open(Config{EventLog: path, Base: world},
		control.RemediationAgent{}, control.PlacementAgent{}, control.NetworkAgent{}, control.CleanupAgent{})
	if err != nil {
		t.Fatal(err)
	}
	defer restarted.Close()
	if suspended := restarted.SuspendedGoals(); len(suspended) != 0 {
		t.Fatalf("a retired node suspended goals: %v", suspended)
	}
	another := testGoal()
	another.ID, another.Workload.Name = "another", "another"
	if err := restarted.Submit(another); err != nil {
		t.Fatalf("a retired node blocks new goals: %v", err)
	}
}

// lostCluster opens a server with every agent over two nodes, base and spare.
func lostCluster(t *testing.T, path string) *Server {
	t.Helper()
	world := baseWorld()
	for _, node := range world.Nodes {
		spare := *node
		spare.ID = "spare"
		// Less room, so that placement prefers base while it has the choice.
		spare.Capacity.MemoryMB--
		world.Nodes["spare"] = &spare
		break
	}
	server, err := Open(Config{EventLog: path, Base: world}, control.RemediationAgent{},
		control.RolloutAgent{}, control.PlacementAgent{}, control.NetworkAgent{}, control.CleanupAgent{})
	if err != nil {
		t.Fatal(err)
	}
	return server
}

func TestLostNodeSurvivesARestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "events.jsonl")
	server := lostCluster(t, path)
	if err := server.Submit(testGoal()); err != nil {
		t.Fatal(err)
	}
	executor := control.NewMemoryExecutor(server.World())
	reconcile := func(s *Server) error {
		return s.Reconcile("web-public", executorOver{executor}, webProber(executor, "web-0")())
	}
	if err := reconcile(server); err != nil {
		t.Fatal(err)
	}
	if node := server.World().Allocations["web-0"].Node; node != "base" {
		t.Fatalf("web-0 started on %q", node)
	}

	// The outage is dated in the past, because the server's clock is real.
	if err := server.appendObservation("controller", "", "base", "node stopped answering", control.Evidence{
		Kind: control.EvidenceNodeUnreachable, Target: "base", Source: "controller",
		ObservedAt: time.Now().Add(-2 * control.NodeFailureGrace).UTC(),
		Observed:   map[string]string{"node": "base"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := server.appendObservation("prober", "", "web-0", "allocation.ready", control.Evidence{
		Kind: control.EvidenceAllocationReady, Target: "web-0", ObservedAt: time.Now().UTC(),
		Observed: map[string]string{"node": "base", "ready": "false"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := executor.Project(control.Evidence{Kind: control.EvidenceAllocationReady, Target: "web-0",
		Observed: map[string]string{"ready": "false"}}); err != nil {
		t.Fatal(err)
	}
	server.agents = server.agents[:1] // stop at the point where it was given up on
	_ = server.Reconcile("web-public", executorOver{executor})
	if status := server.Status(); status.Abandoned != 1 || status.Allocations != 0 {
		t.Fatalf("status after the loss: %+v", status)
	}
	if err := server.Close(); err != nil {
		t.Fatal(err)
	}

	restarted := lostCluster(t, path)
	defer restarted.Close()
	world := restarted.World()
	if left := world.Abandoned["base/web-0"]; left == nil || !world.Nodes["base"].CordonAutomatic {
		t.Fatalf("the restarted server forgot the lost copy: %+v", world.Abandoned)
	}
	if evacuation := restarted.Evacuation("base"); evacuation.Empty() || len(evacuation.Abandoned) != 1 {
		t.Fatalf("the node reads as drained: %+v", evacuation)
	}

	// An operator can always have a node back, whatever it still holds.
	if err := restarted.Uncordon("base", "arc"); err != nil {
		t.Fatal(err)
	}
	if err := restarted.ObserveNodes([]string{"base", "spare"}); err != nil {
		t.Fatal(err)
	}
	if err := reconcile(restarted); err != nil {
		t.Fatal(err)
	}
	world = restarted.World()
	if len(world.Abandoned) != 0 || world.Allocations["web-0"].Node != "base" || !world.Nodes["base"].Schedulable() {
		t.Fatalf("the copy was not taken back: %+v", world.Allocations["web-0"])
	}
}

// Being down for a while is not being gone. A goal that needs every node must
// still be driven by a server that restarts while one of them is away.
func TestOutageDoesNotSuspendGoals(t *testing.T) {
	path := filepath.Join(t.TempDir(), "events.jsonl")
	first := lostCluster(t, path)
	goal := testGoal()
	goal.Workload.Replicas = 2
	goal.Workload.Placement = &control.Placement{MaxPerDomain: 1}
	if err := first.Submit(goal); err != nil {
		t.Fatal(err)
	}
	if err := first.ObserveNodes([]string{"spare"}); err != nil {
		t.Fatal(err)
	}
	if err := first.Cordon("spare", "maintenance", "arc"); err != nil {
		t.Fatal(err)
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	restarted := lostCluster(t, path)
	defer restarted.Close()
	if suspended := restarted.SuspendedGoals(); len(suspended) != 0 {
		t.Fatalf("an outage suspended goals: %v", suspended)
	}
	if node := restarted.World().Nodes["base"]; node.Healthy {
		t.Fatal("judging the goals changed what is known about the nodes")
	}
}

// Waiting for something is a state, not a stream of events.
func TestWaitingIsRecordedOnce(t *testing.T) {
	for name, wait := range map[string]func(*testing.T, *Server){
		"a drain with nowhere to go": func(t *testing.T, s *Server) {
			for _, node := range []string{"spare", "base"} {
				if err := s.Cordon(node, "maintenance", "arc"); err != nil {
					t.Fatal(err)
				}
			}
		},
		"a replica that may not be replaced": func(t *testing.T, s *Server) {
			if err := s.ObserveNodes([]string{"spare"}); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			server := lostCluster(t, filepath.Join(t.TempDir(), "events.jsonl"))
			defer server.Close()
			if err := server.Submit(testGoal()); err != nil {
				t.Fatal(err)
			}
			executor := control.NewMemoryExecutor(server.World())
			prober := webProber(executor, "web-0")
			tick := func() { _ = server.Reconcile("web-public", executorOver{executor}, prober()) }
			tick()
			wait(t, server)
			if name == "a replica that may not be replaced" {
				prober = func() control.Prober { return control.NewMeasuredProber(nil, nil) }
				if err := server.appendObservation("prober", "", "web-0", "allocation.ready", control.Evidence{
					Kind: control.EvidenceAllocationReady, Target: "web-0", ObservedAt: time.Now().UTC(),
					Observed: map[string]string{"node": "base", "ready": "false"},
				}); err != nil {
					t.Fatal(err)
				}
			}
			for range 3 {
				tick()
			}
			settled := server.Status().Events
			var said bool
			for _, event := range server.Events() {
				said = said || event.Type == control.EventProposalDenied && event.Actor == "remediation-agent"
			}
			if !said {
				t.Fatal("history does not say what is being waited for")
			}
			for range 50 {
				tick()
			}
			if got := server.Status().Events; got != settled {
				t.Fatalf("50 ticks of waiting recorded %d events", got-settled)
			}
		})
	}
}

// A met goal asks only the agents that do upkeep. Two goals that share a node
// would otherwise take turns replacing the names each other published there.
func TestMetGoalsDoNotRepublish(t *testing.T) {
	server := lostCluster(t, filepath.Join(t.TempDir(), "events.jsonl"))
	defer server.Close()
	executor := control.NewMemoryExecutor(server.World())
	prober := webProber(executor, "web-0", "api-0")
	other := testGoal()
	other.ID, other.Workload.Name = "api-public", "api"
	for _, goal := range []control.Goal{testGoal(), other} {
		goal.Constraints.AllowedNodes = []string{"base"}
		if err := server.Submit(goal); err != nil {
			t.Fatal(err)
		}
	}
	tick := func() {
		for _, goal := range server.Goals() {
			if err := server.Reconcile(goal.ID, executorOver{executor}, prober()); err != nil {
				t.Fatal(err)
			}
		}
	}
	for range 3 {
		tick()
	}
	settled := server.Status().Events
	for range 20 {
		tick()
	}
	if got := server.Status().Events; got != settled {
		t.Fatalf("20 ticks with every goal met recorded %d events", got-settled)
	}
}

// The file is read at every start. One that has not changed asks for nothing,
// so the nodes being away is no reason to refuse to start.
func TestOutageDoesNotRefuseGoals(t *testing.T) {
	spread := testGoal()
	spread.Workload.Replicas = 2
	spread.Workload.Placement = &control.Placement{MaxPerDomain: 1}
	path := filepath.Join(t.TempDir(), "events.jsonl")
	first := lostCluster(t, path)
	if applied, err := first.SubmitFile(spread); err != nil || !applied {
		t.Fatalf("applied %v, %v", applied, err)
	}
	if err := first.ObserveNodes(nil); err != nil {
		t.Fatal(err)
	}
	first.Close()

	server := lostCluster(t, path)
	defer server.Close()
	if applied, err := server.SubmitFile(spread); err != nil || applied {
		t.Fatalf("the unchanged file was not passed over: applied %v, %v", applied, err)
	}
	spread.Workload.NodeLoss = control.NodeLossWait
	if applied, err := server.SubmitFile(spread); err != nil || !applied {
		t.Fatalf("a changed file was refused during an outage: applied %v, %v", applied, err)
	}
	// What the inventory could never satisfy is still refused.
	spread.Workload.Replicas = 3
	if err := server.Submit(spread); err == nil {
		t.Fatal("a goal that needs a third failure domain was accepted")
	}
}

// An operator may cordon a node in the moment between an agent being allowed to
// return it to service and that happening. The operator's decision stands, both
// now and after a restart.
func TestOperatorCordonOutlivesAnUncordonUnderWay(t *testing.T) {
	path := filepath.Join(t.TempDir(), "events.jsonl")
	server := lostCluster(t, path)
	if err := server.Submit(testGoal()); err != nil {
		t.Fatal(err)
	}
	if err := server.appendObservation("coordinator", "", "base", "cordoned", control.Evidence{
		Kind: control.EvidenceNodeCordoned, Target: "base",
		Observed: map[string]string{"node": "base", "automatic": "true"},
	}); err != nil {
		t.Fatal(err)
	}
	executor := control.NewMemoryExecutor(server.World())
	raced := false
	_ = server.Reconcile("web-public", interrupting{executorOver{executor}, control.ActionUncordonNode, func() {
		raced = true
		if err := server.Cordon("base", "replacing a disk", "ops"); err != nil {
			t.Error(err)
		}
	}})
	if !raced {
		t.Fatal("no agent tried to return the node to service")
	}
	for _, when := range []string{"now", "after a restart"} {
		if node := server.World().Nodes["base"]; !node.Cordoned || node.CordonAutomatic {
			t.Fatalf("%s: the operator's cordon is gone: %+v", when, node)
		}
		server.Close()
		server = lostCluster(t, path)
	}
	server.Close()
}

// interrupting runs something just before an action of one kind is carried out.
type interrupting struct {
	executorOver
	kind   control.ActionKind
	before func()
}

func (i interrupting) Execute(action control.Action) (control.Evidence, error) {
	if action.Kind == i.kind {
		i.before()
	}
	return i.executorOver.Execute(action)
}

// A node taken out of the inventory can leave the scenario file asking for more
// than there is. The file has not changed, so the server starts, and says which
// goal it cannot drive.
func TestUnchangedFileOutlivesARetiredNode(t *testing.T) {
	spread := testGoal()
	spread.Workload.Replicas = 2
	spread.Workload.Placement = &control.Placement{MaxPerDomain: 1}
	path := filepath.Join(t.TempDir(), "events.jsonl")
	first := lostCluster(t, path)
	if _, err := first.SubmitFile(spread); err != nil {
		t.Fatal(err)
	}
	if err := first.ObserveNodes([]string{"base"}); err != nil {
		t.Fatal(err)
	}
	first.Close()

	server, err := Open(Config{EventLog: path, Base: baseWorld()}, control.PlacementAgent{})
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	if applied, err := server.SubmitFile(spread); err != nil || applied {
		t.Fatalf("applied %v, %v", applied, err)
	}
	if got := server.SuspendedGoals(); len(got) != 1 {
		t.Fatalf("a goal for two failure domains is driven with one left: suspended %v", got)
	}
	if err := server.Submit(spread); err == nil {
		t.Fatal("a retired node was counted as one that could hold a replica")
	}
}

// refusingAll is a node that carries nothing out.
type refusingAll struct{ asked int }

func (r *refusingAll) Execute(action control.Action) (control.Evidence, error) {
	r.asked++
	return control.Evidence{}, errors.New("registry unavailable")
}

func TestServerPacesFailingActions(t *testing.T) {
	server := lostCluster(t, filepath.Join(t.TempDir(), "events.jsonl"))
	defer server.Close()
	goal := testGoal()
	if err := server.Submit(goal); err != nil {
		t.Fatal(err)
	}
	node := &refusingAll{}
	for range 5 {
		if err := server.Reconcile(goal.ID, node); err == nil {
			t.Fatal("a goal nothing was done for was reported met")
		}
	}
	if node.asked != 1 {
		t.Fatalf("the node was asked %d times in a row", node.asked)
	}
	goal.Objective = "try again"
	if err := server.Submit(goal); err != nil {
		t.Fatal(err)
	}
	if _ = server.Reconcile(goal.ID, node); node.asked != 2 {
		t.Fatalf("asked %d times after the goal changed, want 2", node.asked)
	}
}
