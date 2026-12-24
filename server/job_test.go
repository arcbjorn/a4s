package server

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/arcbjorn/a4s/control"
)

func jobGoal() control.Goal {
	goal := testGoal()
	goal.Route, goal.Workload.Port = nil, 0
	goal.Workload.Schedule = &control.Schedule{Cron: "0 3 * * *", Deadline: control.Duration(time.Hour)}
	return goal
}

// acceptedAt is since when the server holds the schedule to be standing.
func acceptedAt(t *testing.T, server *Server) time.Time {
	t.Helper()
	for _, goal := range server.Goals() {
		if goal.ID == jobGoal().ID {
			return goal.AcceptedAt
		}
	}
	t.Fatal("the goal is not driven")
	return time.Time{}
}

// A run is due from the moment its schedule was accepted. A restart and an
// unrelated change of the goal must not move that moment, or a run that was
// missed would be forgotten.
func TestScheduleIsStandingSinceItWasAccepted(t *testing.T) {
	path := filepath.Join(t.TempDir(), "events.jsonl")
	server := openServer(t, path)
	defer func() { server.Close() }()
	before := time.Now()
	submit := func(change func(*control.Goal)) time.Time {
		t.Helper()
		goal := jobGoal()
		change(&goal)
		// Whatever a client claims about it does not count.
		goal.AcceptedAt = time.Date(2001, 1, 1, 0, 0, 0, 0, time.UTC)
		if err := server.Submit(goal); err != nil {
			t.Fatal(err)
		}
		now := acceptedAt(t, server)
		server = reopen(t, server, path)
		if after := acceptedAt(t, server); !after.Equal(now) {
			t.Fatalf("a restart moved it from %s to %s", now, after)
		}
		return now
	}
	first := submit(func(*control.Goal) {})
	if first.Before(before) || first.After(time.Now()) {
		t.Fatalf("accepted at %s", first)
	}
	if again := submit(func(g *control.Goal) { g.Workload.Image = nextImage }); !again.Equal(first) {
		t.Fatal("a new image made the schedule a new one")
	}
	changed := submit(func(g *control.Goal) { g.Workload.Schedule.Cron = "0 4 * * *" })
	if !changed.After(first) {
		t.Fatal("a changed schedule is due for times before the change")
	}
	if err := server.Withdraw(jobGoal().ID, "", "arc"); err != nil {
		t.Fatal(err)
	}
	if back := submit(func(g *control.Goal) { g.Workload.Schedule.Cron = "0 4 * * *" }); !back.After(changed) {
		t.Fatal("a withdrawn schedule is due for the time it was gone")
	}
}
