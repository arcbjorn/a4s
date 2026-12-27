package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"os"
	"path/filepath"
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

	if out := mustRun(t, "status"); !strings.Contains(out, "There are no goals yet") {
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
		"--volume", "shop-data:/data", "--internet", "--node", "one", "--memory", "256")
	goal, err := source.DecodeGoal([]byte(out))
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if asked != "docker.io/library/caddy:2" || goal.Workload.Image != asked+"@"+facts.Digest {
		t.Errorf("asked for %s, and the goal has %s", asked, goal.Workload.Image)
	}
	if goal.Workload.User != "100:101" || goal.Route.Exposure != "public" || goal.Route.Host != "shop.example.com" || goal.Route.Port != 8443 || len(goal.Workload.Policy.Egress) != 2 ||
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

func TestSubmitRefusesWhatItDoesNotKnow(t *testing.T) {
	path := writeFile(t, filepath.Join(t.TempDir(), "goal.json"), `{"api_version": "a4s.io/v1alpha1", "id": "a", "replica": 3}`)
	if _, err := loadGoal(path); err == nil || !strings.Contains(err.Error(), "replica") {
		t.Errorf("err %v", err)
	}
}
