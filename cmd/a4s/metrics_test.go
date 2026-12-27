package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/arcbjorn/a4s/control"
	"github.com/arcbjorn/a4s/obs"
	"github.com/arcbjorn/a4s/server"
	"github.com/arcbjorn/a4s/source"
)

func reports(t *testing.T, metrics *obs.Metrics, lines ...string) {
	t.Helper()
	text := metrics.Text()
	for _, line := range lines {
		line, absent := strings.CutPrefix(line, "!")
		if strings.Contains(text, line) == absent {
			t.Fatalf("%q: present %v\n%s", line, !absent, text)
		}
	}
}

func TestGoalStates(t *testing.T) {
	metrics := obs.NewMetrics()
	states := newGoalStates(metrics)
	goals := []control.Goal{{ID: "api"}, {ID: "job"}, {ID: "web"}}
	states.begin(goals, nil)
	// What was not looked at yet is not claimed to be anything.
	reports(t, metrics, "!a4s_goal_met", "!a4s_goal_waiting")

	states.record("api", nil, false)
	states.record("job", fmt.Errorf("run: %w", control.Pacing{Reason: "a backoff"}), false)
	states.record("web", fmt.Errorf("run: %w", control.Pacing{Reason: "a canary holds", Chosen: true}), false)
	reports(t, metrics,
		`a4s_goal_met{goal="api"} 1`, `a4s_goal_waiting{goal="api"} 0`,
		`a4s_goal_met{goal="job"} 0`, `a4s_goal_waiting{goal="job"} 0`,
		`a4s_goal_met{goal="web"} 0`, `a4s_goal_waiting{goal="web"} 1`)

	// Nor is one overdue while a new image is on trial and enough copies serve.
	states.record("web", errors.New("copies left to replace"), true)
	reports(t, metrics, `a4s_goal_met{goal="web"} 0`, `a4s_goal_waiting{goal="web"} 1`)
	states.record("web", nil, true)
	reports(t, metrics, `a4s_goal_met{goal="web"} 1`, `a4s_goal_waiting{goal="web"} 0`)
	// A new version of a goal says nothing about how it is.
	states.record("api", &control.GoalChanged{}, false)
	reports(t, metrics, `a4s_goal_met{goal="api"} 1`)
	states.record("api", errors.New("node away"), false)
	reports(t, metrics, `a4s_goal_met{goal="api"} 0`, `a4s_goal_waiting{goal="api"} 0`)

	// One is withdrawn, and one is suspended after it was met.
	states.record("job", nil, false)
	states.begin(goals[:1], map[string]string{"job": "a reason that nobody but an operator may read"})
	reports(t, metrics, `!goal="web"`, `a4s_goal_met{goal="job"} 0`, `a4s_goal_met{goal="api"} 0`, "!reason")
	states.begin(goals[:1], nil)
	reports(t, metrics, `!goal="job"`)
}

func TestImageStatesAreReported(t *testing.T) {
	metrics := obs.NewMetrics()
	recordImages(metrics, map[string]server.ImageState{
		"api": {Checked: time.Unix(100, 0)}, "web": {Checked: time.Unix(200, 0), Undone: true, Trying: true},
	})
	reports(t, metrics,
		`a4s_image_checked_timestamp_seconds{goal="api"} 100`, `a4s_image_checked_timestamp_seconds{goal="web"} 200`,
		`a4s_image_update_undone{goal="api"} 0`, `a4s_image_update_undone{goal="web"} 1`)
	// One that follows nothing any more is not reported as it was last seen.
	recordImages(metrics, map[string]server.ImageState{"api": {Checked: time.Unix(300, 0)}})
	reports(t, metrics, `a4s_image_checked_timestamp_seconds{goal="api"} 300`, `!goal="web"`)
}

func TestNodeStates(t *testing.T) {
	inventory := control.World{Nodes: map[string]*control.Node{"a": {ID: "a"}, "b": {ID: "b"}}}
	got := nodeStates(inventory, []string{"b", "stranger"})
	if len(got) != 2 || got["a"] != 0 || got["b"] != 1 {
		t.Fatalf("got %v", got)
	}
}

// Each of the ways in which reading a repository can go wrong shows, and stays until it
// is over.
func TestGitSyncIsReported(t *testing.T) {
	metrics := obs.NewMetrics()
	at := func(seconds int64) time.Time { return time.Unix(seconds, 0) }
	recordGitSync(metrics, at(100), source.Result{Commit: "one", Changed: true}, nil)
	reports(t, metrics, "a4s_git_read_timestamp_seconds 100", "a4s_git_rejected_files 0", `a4s_git_commit_info{commit="one"} 1`)
	recordGitSync(metrics, at(130), source.Result{}, errors.New("no route to host"))
	reports(t, metrics, "a4s_git_read_timestamp_seconds 100")
	recordGitSync(metrics, at(160), source.Result{Changed: true, Rejected: map[string]string{"web.json": "bad"}}, nil)
	reports(t, metrics, "a4s_git_read_timestamp_seconds 160", "a4s_git_rejected_files 1")
	// Nothing new to read, which does not make the refused file a good one.
	recordGitSync(metrics, at(190), source.Result{}, nil)
	reports(t, metrics, "a4s_git_read_timestamp_seconds 190", "a4s_git_rejected_files 1")
	// Every goal in a commit is refused: that is no trouble with reading it.
	recordGitSync(metrics, at(220), source.Result{Changed: true, Rejected: map[string]string{"a.json": "", "b.json": ""}},
		errors.New("no goal could be applied"))
	reports(t, metrics, "a4s_git_read_timestamp_seconds 220", "a4s_git_rejected_files 2")
	recordGitSync(metrics, at(250), source.Result{Commit: "two", Changed: true}, nil)
	reports(t, metrics, "a4s_git_rejected_files 0", `a4s_git_commit_info{commit="two"} 1`)
	if strings.Contains(metrics.Text(), `commit="one"`) {
		t.Error("two commits apply at once")
	}
}

func TestMetricsAddress(t *testing.T) {
	for _, address := range []string{"127.0.0.1:7481", "[::1]:7481", "10.1.2.3:7481", "192.168.0.9:7481",
		"100.64.0.7:7481", "[fd7a:115c:a1e0::1]:7481", "[::ffff:10.0.0.1]:7481", "[::ffff:100.64.0.7]:7481"} {
		if err := metricsAddress(address); err != nil {
			t.Errorf("%s: %v", address, err)
		}
	}
	for _, address := range []string{"0.0.0.0:7481", "[::]:7481", ":7481", "203.0.113.9:7481", "[2001:db8::1]:7481",
		"[::ffff:203.0.113.9]:7481", "localhost:7481", "127.0.0.1", "100.128.0.1:7481"} {
		if metricsAddress(address) == nil {
			t.Errorf("%s was accepted", address)
		}
	}
	_, _, err := runCLI(t, "server", "--event-log", t.TempDir()+"/events.db", "--listen", "127.0.0.1:0",
		"--environment", "test", "--signing-key", "none", "--node-keys", t.TempDir(), "--metrics", "0.0.0.0:7481")
	if err == nil || !strings.Contains(err.Error(), "without a signature") {
		t.Fatalf("a public address: %v", err)
	}
}

// The address is taken at first, as one that the host does not have yet. The server goes
// on without it, and serves it as soon as it can.
func TestMetricsWaitForTheirAddress(t *testing.T) {
	occupied, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := occupied.Addr().String()
	var log bytes.Buffer
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		handler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "a4s_nodes 1\n") })
		serveMetrics(ctx, slog.New(slog.NewTextHandler(&log, nil)), handler, address, 10*time.Millisecond)
	}()
	time.Sleep(60 * time.Millisecond)
	occupied.Close()
	var body []byte
	for range 200 {
		if answer, err := http.Get("http://" + address + "/metrics"); err == nil {
			body, _ = io.ReadAll(answer.Body)
			answer.Body.Close()
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if string(body) != "a4s_nodes 1\n" {
		t.Fatalf("got %q", body)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("goes on after the server ended")
	}
	if warned := strings.Count(log.String(), "will keep trying"); warned != 1 {
		t.Fatalf("warned %d times:\n%s", warned, log.String())
	}
}

// A backup that never ran is told as expected, and not as good.
func TestABackupThatNeverRanIsNotVerified(t *testing.T) {
	metrics := obs.NewMetrics()
	job := func(id string, accepted int64) control.Goal {
		return control.Goal{ID: id, AcceptedAt: time.Unix(accepted, 0),
			Workload: control.WorkloadSpec{Name: id, Schedule: &control.Schedule{Cron: "0 1 * * *", Protects: []string{"db"}}}}
	}
	goals := []control.Goal{job("copy", 100), job("other", 50)}
	recordBackups(metrics, goals, control.World{})
	reports(t, metrics, `a4s_backup_expected_timestamp_seconds{workload="db"} 50`, `!a4s_backup_verified_timestamp_seconds{`,
		`!a4s_job_generation_timestamp_seconds{`)
	recordBackups(metrics, goals, control.World{Jobs: map[string]*control.JobRun{"copy": {CompletedSlot: time.Unix(70, 0)}}})
	reports(t, metrics, `a4s_backup_verified_timestamp_seconds{workload="db"} 70`, `a4s_job_generation_timestamp_seconds{goal="copy"} 70`,
		`!a4s_job_generation_timestamp_seconds{goal="other"}`)
}

func TestLastGoodRunsAreReported(t *testing.T) {
	metrics := obs.NewMetrics()
	job := func(id string) control.Goal {
		return control.Goal{ID: id, AcceptedAt: time.Unix(100, 0),
			Workload: control.WorkloadSpec{Name: id + "-job", Schedule: &control.Schedule{Cron: "0 1 * * *"}}}
	}
	world := control.World{Jobs: map[string]*control.JobRun{
		// The last run failed, and the one before did not.
		"backup-job": {Failed: 1, LastExit: time.Unix(300, 0), Completed: time.Unix(200, 0)},
		"broken-job": {Failed: 1, LastExit: time.Unix(300, 0)},
	}}
	recordJobs(metrics, []control.Goal{job("backup"), job("broken"), job("new"), {ID: "web"}}, world)
	reports(t, metrics, `a4s_job_success_timestamp_seconds{goal="backup"} 200`, `!a4s_job_success_timestamp_seconds{goal="broken"}`,
		`!a4s_job_success_timestamp_seconds{goal="new"}`, `a4s_job_accepted_timestamp_seconds{goal="new"} 100`,
		`a4s_job_accepted_timestamp_seconds{goal="backup"} 100`, `!goal="web"`)
	recordJobs(metrics, []control.Goal{job("new")}, world)
	reports(t, metrics, `!goal="backup"`)
}
