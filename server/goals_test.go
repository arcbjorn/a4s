package server

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/arcbjorn/a4s/control"
	"github.com/arcbjorn/a4s/eventlog"
)

const nextImage = "registry.example/web@sha256:eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"

func goalWithImage(image string) control.Goal {
	goal := testGoal()
	goal.Workload.Image = image
	return goal
}

func reopen(t *testing.T, server *Server, path string) *Server {
	t.Helper()
	if err := server.Close(); err != nil {
		t.Fatal(err)
	}
	return openServer(t, path)
}

func drivenImage(server *Server) string {
	for _, goal := range server.Goals() {
		if goal.ID == testGoal().ID {
			return goal.Workload.Image
		}
	}
	return ""
}

func countEvents(server *Server, kind control.EventType) int {
	count := 0
	for _, event := range server.Events() {
		if event.Type == kind {
			count++
		}
	}
	return count
}

// An accepted goal used to live only in memory. After any restart the server
// came back driving nothing, and an approval for the goal was refused because
// the goal "has not been submitted".
func TestGoalsSurviveRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "events.jsonl")
	server := openServer(t, path)
	full := testGoal()
	full.Workload.Secrets = []control.SecretRef{{Name: "token", Version: "v1", MountPath: "/run/token"}}
	full.Workload.Policy = &control.NetworkPolicy{Workload: "web", Ingress: []control.IngressRule{{FromWorkload: "gateway"}}}
	if err := server.SubmitAs("operator:arc", full); err != nil {
		t.Fatal(err)
	}
	if err := server.Submit(func() control.Goal {
		other := testGoal()
		other.ID, other.Workload.Name = "api-internal", "api"
		return other
	}()); err != nil {
		t.Fatal(err)
	}
	before := server.Goals()

	server = reopen(t, server, path)
	defer server.Close()
	if after := server.Goals(); !reflect.DeepEqual(before, after) {
		t.Fatalf("goals changed across a restart:\nbefore %+v\nafter  %+v", before, after)
	}
	if events := server.Events(); events[0].Actor != "operator:arc" {
		t.Fatalf("the submission is attributed to %q", events[0].Actor)
	}
}

func TestLatestSubmissionWinsAndRepeatsAreNotRecorded(t *testing.T) {
	path := filepath.Join(t.TempDir(), "events.jsonl")
	server := openServer(t, path)
	for _, image := range []string{testImage, testImage, nextImage, nextImage} {
		if err := server.Submit(goalWithImage(image)); err != nil {
			t.Fatal(err)
		}
	}
	server = reopen(t, server, path)
	defer server.Close()
	if got := countEvents(server, control.EventGoalSubmitted); got != 2 {
		t.Fatalf("two different goals were recorded %d times", got)
	}
	// Git resubmits every goal on each commit, including after a restart. That it asks
	// for this one as well is recorded once.
	for range 3 {
		if err := server.SubmitAs(SourceGit, goalWithImage(nextImage)); err != nil {
			t.Fatal(err)
		}
		server = reopen(t, server, path)
	}
	if got := drivenImage(server); got != nextImage {
		t.Fatalf("driving %s after a restart", got)
	}
	if got := countEvents(server, control.EventGoalSubmitted); got != 3 {
		t.Fatalf("two different goals, and one of them from git as well, were recorded %d times", got)
	}
}

func TestRefusedGoalsLeaveNoTrace(t *testing.T) {
	server := openServer(t, filepath.Join(t.TempDir(), "events.jsonl"))
	defer server.Close()
	invalid := goalWithImage("registry.example/web:latest")
	oversized := testGoal()
	oversized.Objective = strings.Repeat("<", MaxGoalBytes/4) // six bytes each once encoded
	for name, goal := range map[string]control.Goal{"invalid": invalid, "oversized": oversized} {
		if err := server.Submit(goal); err == nil {
			t.Errorf("%s goal was accepted", name)
		}
		if _, err := server.SubmitFile(goal); err == nil {
			t.Errorf("%s goal was accepted from a file", name)
		}
	}
	if len(server.Goals()) != 0 || len(server.Events()) != 0 {
		t.Fatalf("refused goals left %d goals and %d events", len(server.Goals()), len(server.Events()))
	}
}

// The largest goal accepted has to fit through replication, or the standby
// stops there for good.
func TestLargestGoalStillReplicates(t *testing.T) {
	server := openServer(t, filepath.Join(t.TempDir(), "events.jsonl"))
	defer server.Close()
	for i := range 3 {
		goal := testGoal()
		goal.Objective = strings.Repeat("x", MaxGoalBytes-2000) + string(rune('a'+i))
		if err := server.Submit(goal); err != nil {
			t.Fatal(err)
		}
	}
	standby, err := OpenStandby(Config{EventLog: filepath.Join(t.TempDir(), "standby.db"),
		Anchor: filepath.Join(t.TempDir(), "anchor.jsonl")})
	if err != nil {
		t.Fatal(err)
	}
	defer standby.Close()
	for standby.Head().Sequence < 3 {
		batch, err := server.readBatch(standby.Head().Sequence, 0)
		if err != nil || len(batch) == 0 {
			t.Fatalf("replication stopped at %d: %v", standby.Head().Sequence, err)
		}
		if _, err := standby.Ingest(batch); err != nil {
			t.Fatal(err)
		}
	}
}

func TestWithdrawnGoalStaysWithdrawn(t *testing.T) {
	path := filepath.Join(t.TempDir(), "events.jsonl")
	server := openServer(t, path)
	if err := server.Submit(testGoal()); err != nil {
		t.Fatal(err)
	}
	executor := control.NewMemoryExecutor(baseWorld())
	if err := server.Reconcile("web-public", executorOver{executor}, webProber(executor, "web-0")()); err != nil {
		t.Fatal(err)
	}
	if err := server.Withdraw("web-public", "moved elsewhere", "arc"); err != nil {
		t.Fatal(err)
	}

	check := func(server *Server) {
		t.Helper()
		if len(server.Goals()) != 0 {
			t.Fatal("a withdrawn goal is still driven")
		}
		if err := server.Reconcile("web-public", executorOver{executor}); err == nil {
			t.Fatal("a withdrawn goal was reconciled")
		}
		// Withdrawing intent destroys nothing.
		if allocation := server.World().Allocations["web-0"]; allocation == nil ||
			allocation.Phase != control.AllocationRunning {
			t.Fatalf("withdrawing the goal touched its workload: %+v", allocation)
		}
		diagnosis := server.Diagnose("web-public", nil)
		if diagnosis.Converged || len(diagnosis.Findings) != 1 ||
			diagnosis.Findings[0].Cause != "withdrawn" ||
			!strings.Contains(diagnosis.Findings[0].Detail, "operator:arc: goal withdrawn: moved elsewhere") {
			t.Fatalf("the diagnosis does not say the goal was withdrawn: %+v", diagnosis)
		}
	}
	check(server)
	server = reopen(t, server, path)
	defer func() { server.Close() }()
	check(server)

	for name, withdraw := range map[string]func() error{
		"twice":         func() error { return server.Withdraw("web-public", "", "arc") },
		"unknown":       func() error { return server.Withdraw("nope", "", "arc") },
		"unnamed":       func() error { return server.Withdraw("", "", "arc") },
		"unattributed":  func() error { return server.Withdraw("web-public", "", "") },
		"endless words": func() error { return server.Withdraw("web-public", strings.Repeat("x", maxReason+1), "arc") },
	} {
		if err := withdraw(); err == nil {
			t.Errorf("%s: withdrawal was accepted", name)
		}
	}

	if err := server.Submit(testGoal()); err != nil {
		t.Fatal(err)
	}
	server = reopen(t, server, path)
	if len(server.Goals()) != 1 {
		t.Fatal("the goal did not resume when it was submitted again")
	}
	if err := server.Reconcile("web-public", executorOver{executor}, webProber(executor, "web-0")()); err != nil {
		t.Fatal(err)
	}
	if diagnosis := server.Diagnose("web-public", nil); !diagnosis.Converged {
		t.Fatalf("the resumed goal still reads as withdrawn: %+v", diagnosis)
	}
}

// The scenario file is read at every start. It is a statement made once, not a
// standing order to undo whatever was decided later.
func TestScenarioFileDoesNotUndoLaterDecisions(t *testing.T) {
	path := filepath.Join(t.TempDir(), "events.jsonl")
	server := openServer(t, path)
	defer func() { server.Close() }()
	file := func(image string, want bool) {
		t.Helper()
		applied, err := server.SubmitFile(goalWithImage(image))
		if err != nil {
			t.Fatal(err)
		}
		if applied != want {
			t.Fatalf("file naming %s applied=%v, want %v", image[len(image)-4:], applied, want)
		}
	}
	file(testImage, true)
	server = reopen(t, server, path)
	file(testImage, false)

	// Updated over the API since.
	if err := server.SubmitAs("operator:arc", goalWithImage(nextImage)); err != nil {
		t.Fatal(err)
	}
	server = reopen(t, server, path)
	file(testImage, false)
	if got := drivenImage(server); got != nextImage {
		t.Fatalf("a restart reverted the operator's update to %s", got)
	}

	// The file catches up, and later falls behind again. What it said last has
	// to be remembered even though it changed nothing at the time.
	file(nextImage, true)
	if err := server.SubmitAs("operator:arc", goalWithImage(testImage)); err != nil {
		t.Fatal(err)
	}
	server = reopen(t, server, path)
	file(nextImage, false)
	if got := drivenImage(server); got != testImage {
		t.Fatalf("a restart reverted the operator's second update to %s", got)
	}

	if err := server.Withdraw("web-public", "", "arc"); err != nil {
		t.Fatal(err)
	}
	server = reopen(t, server, path)
	file(nextImage, false)
	if len(server.Goals()) != 0 {
		t.Fatal("a restart resumed a withdrawn goal")
	}
	// Editing the file is a new statement.
	file(testImage, true)
	if got := drivenImage(server); got != testImage {
		t.Fatalf("an edited file did not take effect: driving %q", got)
	}
}

// One goal that no longer fits must not keep a server, and every other goal on
// it, from starting.
func TestInvalidRecordedGoalIsSuspended(t *testing.T) {
	path := filepath.Join(t.TempDir(), "events.jsonl")
	server := openServer(t, path)
	if err := server.Submit(testGoal()); err != nil {
		t.Fatal(err)
	}
	if err := server.Close(); err != nil {
		t.Fatal(err)
	}
	// What an older, laxer build could have accepted.
	log, err := eventlog.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	stale := testGoal()
	stale.ID, stale.Workload.Name, stale.Workload.Image = "stale", "stale", "registry.example/stale:latest"
	if _, err := log.AppendNext(control.Event{Type: control.EventGoalSubmitted,
		Actor: "operator:arc", GoalID: stale.ID, Goal: &stale}); err != nil {
		t.Fatal(err)
	}
	// And a record without the document it should carry.
	if _, err := log.AppendNext(control.Event{Type: control.EventGoalSubmitted,
		Actor: "operator:arc", GoalID: "empty"}); err != nil {
		t.Fatal(err)
	}
	if err := log.Close(); err != nil {
		t.Fatal(err)
	}

	server = openServer(t, path)
	defer func() { server.Close() }()
	if got := server.Goals(); len(got) != 1 || got[0].ID != "web-public" {
		t.Fatalf("driving %+v", got)
	}
	suspended := server.SuspendedGoals()
	if len(suspended) != 1 || !strings.Contains(suspended["stale"], "digest") {
		t.Fatalf("suspended %v", suspended)
	}
	if server.Status().Suspended != 1 {
		t.Fatal("status does not count the suspended goal")
	}
	if err := server.Withdraw("stale", "", "arc"); err != nil {
		t.Fatalf("a suspended goal cannot be withdrawn: %v", err)
	}
	if server.Status().Suspended != 0 {
		t.Fatal("the withdrawn goal is still suspended")
	}
}

// A name nobody knows is a mistake while a goal is new. Later it means that the
// machine was retired, and the workload still has to be looked after.
func TestRouteNodeHasToExistWhenAGoalIsNew(t *testing.T) {
	path := filepath.Join(t.TempDir(), "events.jsonl")
	server := openServer(t, path)
	defer func() { server.Close() }()
	goal := testGoal()
	goal.Route = &control.RouteSpec{Host: "app.example.com", Port: 443, Exposure: "tailnet", Node: "nowhere"}
	if err := server.Submit(goal); err == nil || !strings.Contains(err.Error(), `route node "nowhere" is not in the inventory`) {
		t.Fatalf("accepted: %v", err)
	}
	goal.Route.Node = "base"
	if err := server.Submit(goal); err != nil {
		t.Fatal(err)
	}
	if err := server.Close(); err != nil {
		t.Fatal(err)
	}
	inventory := baseWorld()
	inventory.Nodes["other"] = inventory.Nodes["base"]
	inventory.Nodes["other"].ID = "other"
	delete(inventory.Nodes, "base")
	var err error
	if server, err = Open(Config{EventLog: path, Base: inventory}, control.NetworkAgent{}); err != nil {
		t.Fatal(err)
	}
	if got := server.Goals(); len(got) != 1 || len(server.SuspendedGoals()) != 0 {
		t.Fatalf("driving %d goals, suspended %v", len(got), server.SuspendedGoals())
	}
}

// A decision that reached history has been made, whether or not the anchor
// could be told. Reporting it as refused would leave the caller and the server
// disagreeing until the next restart.
func TestUnwitnessedGoalTakesEffect(t *testing.T) {
	dir := t.TempDir()
	path, anchor := filepath.Join(dir, "events.db"), filepath.Join(dir, "anchors", "anchor.jsonl")
	if err := os.Mkdir(filepath.Dir(anchor), 0o700); err != nil {
		t.Fatal(err)
	}
	server, err := Open(Config{EventLog: path, Base: baseWorld(), Anchor: anchor})
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	if err := os.RemoveAll(filepath.Dir(anchor)); err != nil {
		t.Fatal(err)
	}
	err = server.Submit(testGoal())
	if err == nil || !strings.Contains(err.Error(), "recorded, but the anchor could not witness it") {
		t.Fatalf("want the missing witness reported, got %v", err)
	}
	if len(server.Goals()) != 1 || countEvents(server, control.EventGoalSubmitted) != 1 {
		t.Fatal("the recorded goal did not take effect")
	}
}

// Promotion opens the replica as an ordinary server, so the goals come with it.
func TestPromotedStandbyDrivesThePrimarysGoals(t *testing.T) {
	primary, _, standby, _ := standbyPair(t)
	if _, err := standby.Ingest(primary.Records(standby.Head().Sequence, 0)); err != nil {
		t.Fatal(err)
	}
	want := primary.Goals()
	if len(want) == 0 {
		t.Fatal("the fixture's primary drives nothing")
	}
	if err := primary.Close(); err != nil {
		t.Fatal(err)
	}
	promoted, err := standby.Promote(control.PlacementAgent{})
	if err != nil {
		t.Fatal(err)
	}
	defer promoted.Close()
	if got := promoted.Goals(); !reflect.DeepEqual(got, want) {
		t.Fatalf("promoted server drives %+v, want %+v", got, want)
	}
}

func TestAPIWithdrawsAGoal(t *testing.T) {
	api, key := operatorAPI(t)
	server := api.server
	if err := server.Submit(testGoal()); err != nil {
		t.Fatal(err)
	}
	post := func(goal string, body any) int {
		return call(t, api, key, http.MethodPost, "/v1/goals/"+goal+"/withdraw", body).Code
	}
	if code := post("web-public", map[string]string{"raeson": "typo"}); code != http.StatusBadRequest {
		t.Fatalf("a misspelled reason returned %d", code)
	}
	if code := post("web-public", map[string]string{"reason": "retired"}); code != http.StatusOK {
		t.Fatalf("withdrawal returned %d", code)
	}
	if code := post("web-public", nil); code != http.StatusUnprocessableEntity {
		t.Fatalf("a second withdrawal returned %d", code)
	}
	events := server.Events()
	last := events[len(events)-1]
	if last.Type != control.EventGoalWithdrawn || last.Actor != "operator:arc" ||
		last.Message != "goal withdrawn: retired" {
		t.Fatalf("recorded %+v", last)
	}
}

func TestAPIRemovesAGoal(t *testing.T) {
	api, key := operatorAPI(t)
	if err := api.server.SubmitAs(SourceGit, testGoal()); err != nil {
		t.Fatal(err)
	}
	post := func(goal string, body any) (int, string) {
		answer := call(t, api, key, http.MethodPost, "/v1/goals/"+goal+"/remove", body)
		return answer.Code, answer.Body.String()
	}
	if code, _ := post("web-public", map[string]string{"raeson": "typo"}); code != http.StatusBadRequest {
		t.Fatalf("a misspelled reason returned %d", code)
	}
	if code, body := post("web-public", map[string]string{"reason": "retired"}); code != http.StatusOK || !strings.Contains(body, `"in_repository":true`) {
		t.Fatalf("removal returned %d %s", code, body)
	}
	if code, _ := post("nope", nil); code != http.StatusUnprocessableEntity || !api.server.Leaving("web-public") {
		t.Fatalf("an unknown goal returned %d", code)
	}
	request := httptest.NewRequest(http.MethodPost, "/v1/goals/web-public/remove", nil)
	answer := httptest.NewRecorder()
	api.Handler().ServeHTTP(answer, request)
	if answer.Code != http.StatusUnauthorized {
		t.Fatalf("without a signature: %d", answer.Code)
	}
}
