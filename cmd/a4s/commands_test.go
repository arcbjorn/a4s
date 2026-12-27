package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"flag"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/arcbjorn/a4s/control"
	"github.com/arcbjorn/a4s/node"
	"github.com/arcbjorn/a4s/server"
	"github.com/arcbjorn/a4s/source"
)

// The settings of whoever runs the tests are nobody's business here.
func TestMain(m *testing.M) {
	directory, err := os.MkdirTemp("", "a4s-settings-")
	if err != nil {
		panic(err)
	}
	empty := filepath.Join(directory, "client.json")
	if err := errors.Join(os.WriteFile(empty, []byte("{}"), 0o600), os.Setenv(settingsVariable, empty)); err != nil {
		panic(err)
	}
	code := m.Run()
	os.RemoveAll(directory)
	os.Exit(code)
}

func TestEveryCommandExplainsItself(t *testing.T) {
	seen := map[string]bool{}
	for _, group := range groups() {
		for _, each := range group.commands {
			if seen[each.name] {
				t.Errorf("%s is there twice", each.name)
			}
			seen[each.name] = true
			if each.name == "convert" {
				continue // another program says that
			}
			stdout, stderr, err := runCLI(t, "help", each.name)
			if err != nil || !strings.HasPrefix(stdout, "a4s "+each.name+": ") && each.name != "help" && each.name != "completion" || stderr != "" {
				t.Errorf("help %s: %v, stdout %q, stderr %q", each.name, err, stdout, stderr)
			}
			for _, line := range strings.Split(each.usage, "\n  ") {
				if !strings.HasPrefix(line, "a4s "+each.name) && !strings.HasPrefix(line, "   ") && !strings.HasPrefix(line, "\nWithout") {
					t.Errorf("the usage of %s has the line %q", each.name, line)
				}
			}
			for _, word := range second[each.name] {
				if !strings.Contains(each.usage, word) {
					t.Errorf("the usage of %s says nothing about %s", each.name, word)
				}
			}
		}
	}
	if _, _, err := runCLI(t, "status", "-h"); !errors.Is(err, flag.ErrHelp) {
		t.Errorf("status -h: %v", err)
	}
	if _, _, err := runCLI(t, "keys", "--help"); !errors.Is(err, flag.ErrHelp) {
		t.Errorf("keys --help: %v", err)
	}
}

func TestAWrongWordGetsTheRightOne(t *testing.T) {
	for word, want := range map[string]string{"statsu": "did you mean status", "apply": "it is a4s submit", "xyzzy": "a4s help"} {
		if _, _, err := runCLI(t, word); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v", word, err)
		}
	}
}

func TestTheShellIsToldWhatCanFollow(t *testing.T) {
	for line, want := range map[string]string{
		"appr": "approve", "help sub": "submit", "keys r": "rotate\nretire", "submit --operator-": "--operator-key",
		"recovery restore --bin": "--binaries", "nothing --x": "", "submit fil": "",
	} {
		words := strings.Split(line, " ")
		if got := strings.TrimSpace(mustRun(t, append([]string{completeWord}, words...)...)); got != want {
			t.Errorf("%q: %q", line, got)
		}
	}
	for shell := range shells {
		if mustRun(t, "completion", shell) == "" {
			t.Errorf("nothing for %s", shell)
		}
	}
}

func TestSettingsSaveTyping(t *testing.T) {
	fixture := newRemoteFixture(t)
	raw, err := json.Marshal(settings{Server: fixture.url, KeyID: "op-1", OperatorKey: filepath.Base(fixture.keyPath)})
	if err != nil {
		t.Fatal(err)
	}
	// The key is beside the settings.
	file := writeFile(t, filepath.Join(filepath.Dir(fixture.keyPath), "client.json"), string(raw))
	t.Setenv(settingsVariable, file)

	if out := mustRun(t, "status"); !strings.Contains(out, "No goals.") {
		t.Errorf("status: %q", out)
	}
	mustRun(t, "submit", example("web-service.json"))
	if _, _, err := runCLI(t, "submit", example("web-service.json"), "--wait", "--timeout", "1ms"); err == nil || !strings.Contains(err.Error(), "a4s diagnose homepage-public") {
		t.Errorf("nobody drives it, and it was waited for: %v", err)
	}
	table := mustRun(t, "status")
	if !strings.Contains(table, "GOAL") || !strings.Contains(table, "homepage-public   new     0/1") || !strings.Contains(table, "https://") {
		t.Errorf("status:\n%s", table)
	}
	if out := mustRun(t, "status", "homepage-public", "--json"); !json.Valid([]byte(out)) {
		t.Errorf("a flag after the goal: %q", out)
	}
	mustRun(t, "approve", "--goal", "homepage-public", "--scope", "public-route")
	mustRun(t, "diagnose", "homepage-public")
	if _, _, err := runCLI(t, "diagnose", "nobody"); err == nil {
		t.Error("a goal that is not there was explained")
	}
	if _, _, err := runCLI(t, "remove", "homepage-public", "--goal", "x"); err == nil || !strings.Contains(err.Error(), "twice") {
		t.Errorf("two goals: %v", err)
	}
	if _, _, err := runCLI(t, "remove", "one", "two"); err == nil || !strings.Contains(err.Error(), "takes one goal") {
		t.Errorf("two goals: %v", err)
	}
	mustRun(t, "remove", "homepage-public", "--reason", "over")

	// A flag goes before the settings.
	if _, _, err := runCLI(t, "status", "--key-id", "stranger"); err == nil || !strings.Contains(err.Error(), "401") {
		t.Errorf("as somebody else: %v", err)
	}
	writeFile(t, file, `{"servre": "http://127.0.0.1:1"}`)
	if _, _, err := runCLI(t, "status"); err == nil || !strings.Contains(err.Error(), "servre") {
		t.Errorf("a typing mistake: %v", err)
	}
	t.Setenv(settingsVariable, filepath.Join(t.TempDir(), "absent.json"))
	if _, _, err := runCLI(t, "status"); err == nil || !errors.Is(err, os.ErrNotExist) {
		t.Errorf("settings that were named and are not there: %v", err)
	}
}

func TestTheTableSaysHowGoalsAre(t *testing.T) {
	now := time.Now()
	state := func(blocked control.Condition) server.GoalState {
		return server.GoalState{Generation: 2, Status: &control.GoalStatus{Generation: 2,
			Conditions: map[string]control.Condition{control.ConditionBlocked: blocked}}}
	}
	behind := state(control.Condition{Reason: "Met"})
	behind.Generation = 3
	for want, state := range map[string]server.GoalState{
		"met":       state(control.Condition{Reason: "Met"}),
		"not met":   state(control.Condition{Reason: "NotMet", Status: true, Message: "why"}),
		"working":   state(control.Condition{Reason: "Waiting", Message: "why"}),
		"new":       behind,
		"suspended": {Suspended: "why"},
		"leaving":   {Leaving: true},
	} {
		word, reason := stateWord(state)
		if word != want || (reason == "why") != (want == "not met" || want == "working" || want == "suspended") {
			t.Errorf("%s: %q, %q", want, word, reason)
		}
	}
	// Something can hold a removal back, such as the budget for disruptions.
	held := state(control.Condition{Reason: "NotMet", Status: true, Message: "why"})
	held.Leaving = true
	if word, reason := stateWord(held); word != "leaving" || reason != "why" {
		t.Errorf("a removal that waits is %q, %q", word, reason)
	}
	job := server.GoalState{Goal: control.Goal{Workload: control.WorkloadSpec{Schedule: &control.Schedule{Cron: "0 2 * * *"}}}}
	if got := servesWhat(job, now); got != "0 2 * * *, no good run yet" {
		t.Error(got)
	}
	job.Job = &control.JobRun{Completed: now.Add(-3 * time.Hour)}
	if got := servesWhat(job, now); got != "0 2 * * *, last good run 3h ago" {
		t.Error(got)
	}
	site := server.GoalState{Goal: control.Goal{Route: &control.RouteSpec{Host: "a.example.com", Port: 8443, Path: "/x"}}}
	for port, want := range map[int]string{8443: "https://a.example.com:8443/x", 443: "https://a.example.com/x", 80: "http://a.example.com/x"} {
		if site.Goal.Route.Port = port; servesWhat(site, now) != want {
			t.Errorf("port %d: %s", port, servesWhat(site, now))
		}
	}
}

func TestAnAppWithoutARouteIsShownByItsName(t *testing.T) {
	model := server.GoalState{Goal: control.Goal{Workload: control.WorkloadSpec{Name: "model", Port: 8080}}}
	if got := servesWhat(model, time.Now()); got != "model.a4s.internal:8080" {
		t.Error(got)
	}
	model.Goal.Workload = control.WorkloadSpec{Name: "bot", ContainerGroup: control.ContainerGroup{Containers: []control.WorkloadContainer{{Name: "bot"}}}}
	if got := servesWhat(model, time.Now()); got != "-" {
		t.Error(got)
	}
}

// wholeInternet is what a new goal may reach unless it says otherwise.
var wholeInternet = []control.EgressRule{{ToCIDR: "0.0.0.0/0", AnyPort: true}}

func TestANewGoalCanBeSubmitted(t *testing.T) {
	asked := ""
	before := inspectImage
	t.Cleanup(func() { inspectImage = before })
	facts := node.ImageFacts{Digest: "sha256:" + strings.Repeat("a", 64), UID: 100, GID: 101}
	inspectImage = func(_ context.Context, image string) (node.ImageFacts, error) {
		asked = image
		return facts, nil
	}
	out := mustRun(t, "new", "shop", "--image", "caddy:2", "--port", "8080", "--host", "shop.example.com:8443", "--public",
		"--volume", "shop-data:/data", "--node", "one", "--memory", "256")
	goal, err := source.DecodeGoal([]byte(out))
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if asked != "docker.io/library/caddy:2" || goal.Workload.Image != asked+"@"+facts.Digest {
		t.Errorf("asked for %s, and the goal has %s", asked, goal.Workload.Image)
	}
	if goal.Workload.User != "100:101" || goal.Route.Exposure != "public" || goal.Route.Host != "shop.example.com" || goal.Route.Port != 8443 || !slices.Equal(goal.Workload.Policy.Egress, wholeInternet) ||
		goal.Constraints.AllowedNodes[0] != "one" || goal.Workload.Volumes[0].MountPath != "/data" {
		t.Errorf("goal %+v", goal)
	}
	file := writeFile(t, filepath.Join(t.TempDir(), "shop.json"), out)
	mustRun(t, "validate", file)

	facts.UID, facts.GID = 0, 0
	stdout, stderr, err := runCLI(t, "new", "--name", "shop", "--image", "example.com/x:1", "--port", "80")
	if err != nil || !strings.Contains(stderr, "runs as root") || strings.Contains(stdout, `"user"`) {
		t.Errorf("%v, %q, %q", err, stderr, stdout)
	}
	for _, args := range [][]string{{"shop"}, {"shop", "--image", "x y", "--port", "1"}, {"shop", "--image", "x"}, {"Shop", "--image", "x", "--port", "1"},
		{"shop", "--image", "x", "--port", "1", "--volume", "data"}, {"shop", "--image", "x", "--port", "1", "--host", "a.example.com:https"}} {
		if _, _, err := runCLI(t, append([]string{"new"}, args...)...); err == nil {
			t.Errorf("%v was taken", args)
		}
	}
}

func TestANewGoalForAnAgent(t *testing.T) {
	before := inspectImage
	t.Cleanup(func() { inspectImage = before })
	inspectImage = func(context.Context, string) (node.ImageFacts, error) {
		return node.ImageFacts{Digest: "sha256:" + strings.Repeat("a", 64), UID: 100, GID: 101}, nil
	}
	written := func(args ...string) control.Goal {
		t.Helper()
		out := mustRun(t, append([]string{"new"}, args...)...)
		goal, err := source.DecodeGoal([]byte(out))
		if err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		mustRun(t, "validate", writeFile(t, filepath.Join(t.TempDir(), "goal.json"), out))
		return goal
	}

	// It asks others and nobody asks it, so it has no port. What follows -- is its own, even
	// if it looks like something for a4s.
	bot := written("bot", "--image", "example.com/bot:1", "--to", "model:8080", "--to", "search:8888", "--env", "MODEL=http://model:8080/?a=b",
		"--volume", "bot-memory:/data", "--", "run", "--image", "x")
	inside := bot.Workload.Containers[0]
	if !slices.Equal(inside.Args, []string{"run", "--image", "x"}) || inside.Env[0].Name != "MODEL" || inside.Env[0].Value != "http://model:8080/?a=b" ||
		*inside.User.UID != 100 || *inside.User.GID != 101 || inside.Mounts[0].Path != "/data" || !bot.Workload.Stateful {
		t.Errorf("container %+v", inside)
	}
	want := append([]control.EgressRule{{ToWorkload: "model", Port: 8080}, {ToWorkload: "search", Port: 8888}}, wholeInternet...)
	if policy := bot.Workload.Policy; !slices.Equal(policy.Egress, want) || len(policy.Ingress) != 0 {
		t.Errorf("it may do %+v", policy)
	}

	model := written("model", "--image", "example.com/model:1", "--port", "8080", "--from", "bot", "--offline", "--user", "10001:10001", "--", "--offline")
	if policy := model.Workload.Policy; len(policy.Ingress) != 1 || policy.Ingress[0].FromWorkload != "bot" || len(policy.Egress) != 0 {
		t.Errorf("it may do %+v", policy)
	}
	github := control.EgressRule{ToHost: "api.github.com", Port: 443}
	for _, each := range []struct {
		args []string
		want []control.EgressRule
	}{
		{nil, wholeInternet},
		{[]string{"--internet"}, wholeInternet},
		{[]string{"--offline"}, nil},
		{[]string{"--offline", "--to", "model:8080"}, []control.EgressRule{{ToWorkload: "model", Port: 8080}}},
		// Whoever names a host means that one, and not all of them.
		{[]string{"--to", "api.github.com"}, []control.EgressRule{github}},
		{[]string{"--to", "api.github.com", "--internet"}, append([]control.EgressRule{github}, wholeInternet...)},
	} {
		if policy := written(append([]string{"bot", "--image", "x"}, each.args...)...).Workload.Policy; !slices.Equal(policy.Egress, each.want) {
			t.Errorf("%v: it may reach %+v", each.args, policy.Egress)
		}
	}
	if !slices.Equal(model.Workload.Args, []string{"--offline"}) || model.Workload.User != "10001:10001" {
		t.Errorf("workload %+v", model.Workload)
	}
	// A model server listens before it has loaded its model, so an open port says nothing.
	served := written("model", "--image", "x", "--port", "8080", "--ready", "/health", "--from", "bot").Workload
	if probe := served.Containers[0].Ready; probe == nil || probe.Kind != control.ProbeHTTP || probe.Path != "/health" || served.Containers[0].Ports[0].Port != 8080 {
		t.Errorf("container %+v", served.Containers[0])
	}
	for _, ready := range []string{"", "/health"} {
		args := []string{"db", "--image", "x", "--port", "5432", "--replicas", "3", "--volume", "db-data:/data", "--node", "one,two"}
		if ready != "" {
			args = append(args, "--ready", ready)
		}
		db := written(args...)
		if w := db.Workload; w.Replicas != 3 || !w.Volumes[0].Each || !w.Stateful || !slices.Equal(db.Constraints.AllowedNodes, []string{"one", "two"}) {
			t.Errorf("three replicas with data: %+v", w)
		}
	}
	if w := written("agent", "--image", "x", "--every-node", "--volume", "buffer:/data").Workload; !w.Placement.EveryNode || w.Replicas != 1 || !w.Volumes[0].Each {
		t.Errorf("on every node: %+v", w)
	}
	card := control.GPURequest{Count: 1, Kind: "nvidia.com/gpu", MemoryMB: 8000, Shared: true}
	if got := written("model", "--image", "x", "--port", "1", "--gpu-kind", "nvidia.com/gpu", "--gpu-memory", "8000", "--gpu-shared").Workload.GPU; got == nil || *got != card {
		t.Errorf("gpu %+v", got)
	}
	if got := written("trainer", "--image", "x", "--gpus", "2").Workload.Containers[0].GPU; got == nil || got.Count != 2 {
		t.Errorf("gpu of an app without a port %+v", got)
	}
	if once := written("ask", "--image", "x", "--once").Workload.Schedule; once == nil || !once.Once {
		t.Errorf("schedule %+v", once)
	}
	if daily := written("ask", "--image", "x", "--every", "0 6 * * *", "--volume", "notes:/data").Workload; daily.Schedule.Cron != "0 6 * * *" || daily.Stateful {
		t.Errorf("workload %+v", daily)
	}
	for _, args := range [][]string{
		{"--once", "--every", "0 6 * * *"}, {"--every", "daily"}, {"--to", "model"}, {"--to", "model:http"}, {"--to", "model:0"},
		{"--every-node", "--once"}, {"--every-node", "--replicas", "2"}, {"--offline", "--internet"}, {"--offline", "--to", "api.github.com"},
		{"--from", "bot"}, {"--env", "MODEL"}, {"--user", "me"}, {"--host", "a.example.com"},
		{"--gpus", "-1"}, {"--gpu-shared"}, {"--ready", "/health"}, {"--port", "1", "--ready", "health"}, {"--port", "1", "--once", "--ready", "/health"},
	} {
		if out, _, err := runCLI(t, append([]string{"new", "ask", "--image", "x"}, args...)...); err == nil {
			t.Errorf("%v was taken: %s", args, out)
		}
	}
}

func TestSubmitWaitsForAJobThatRunsOnce(t *testing.T) {
	accepted := time.Now().Add(-time.Minute).UTC()
	old := &control.JobRun{JobTerms: control.JobTerms{Slot: accepted.Add(-time.Hour), Completions: 1, Deadline: control.Duration(3 * time.Hour)},
		StartedAt: accepted.Add(-time.Hour), Succeeded: []int{0}}
	now := func(change func(*control.JobRun)) *control.JobRun {
		run := &control.JobRun{JobTerms: control.JobTerms{Slot: accepted, Completions: 1, Deadline: control.Duration(time.Hour)}, StartedAt: accepted}
		change(run)
		return run
	}
	done := now(func(run *control.JobRun) { run.Succeeded = []int{0} })
	for name, each := range map[string]struct {
		runs []*control.JobRun
		want string
	}{
		"it succeeds":          {[]*control.JobRun{nil, now(func(*control.JobRun) {}), done}, ""},
		"it fails":             {[]*control.JobRun{nil, now(func(run *control.JobRun) { run.Failed, run.Problem = 1, "exit code 7" })}, "exit code 7"},
		"an older version ran": {[]*control.JobRun{old, old, done}, ""},
		"it never starts":      {[]*control.JobRun{old}, "not met after"},
	} {
		t.Run(name, func(t *testing.T) {
			asked := 0
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				state := server.GoalState{Goal: control.Goal{ID: "ask"}, Generation: 1, AcceptedAt: accepted, Job: each.runs[min(asked, len(each.runs)-1)]}
				state.Goal.Workload.Schedule = &control.Schedule{Once: true}
				state.Status = &control.GoalStatus{Generation: 1, Conditions: map[string]control.Condition{control.ConditionBlocked: {Reason: "Met"}}}
				asked++
				_ = json.NewEncoder(w).Encode(state)
			}))
			defer api.Close()
			_, key, _ := ed25519.GenerateKey(nil)
			var out bytes.Buffer
			err := (&cli{stdout: &out, stderr: &out}).awaitGoal(context.Background(), newOperatorClient(api.URL, "a", "a", key), "ask", 200*time.Millisecond, time.Millisecond)
			if each.want == "" && (err != nil || asked != len(each.runs) || !strings.Contains(out.String(), "ask completed")) {
				t.Errorf("after %d answers: %v, %q", asked, err, &out)
			}
			if each.want != "" && (err == nil || !strings.Contains(err.Error(), each.want)) {
				t.Errorf("err %v", err)
			}
		})
	}
}

func TestSubmitRefusesWhatItDoesNotKnow(t *testing.T) {
	path := writeFile(t, filepath.Join(t.TempDir(), "goal.json"), `{"api_version": "a4s.io/v1alpha1", "id": "a", "replica": 3}`)
	if _, err := loadGoal(path); err == nil || !strings.Contains(err.Error(), "replica") {
		t.Errorf("err %v", err)
	}
}
