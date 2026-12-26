package control

import (
	"testing"
	"time"
)

func chained(name, after string) Goal {
	goal := recoveryGoal(1, 0)
	goal.ID, goal.Workload.Name, goal.Workload.Port = name, name, 0
	goal.Workload.Schedule = &Schedule{After: after}
	return goal
}

// A dump that takes longer than usual must not have the next job work on the one from the
// day before, and what the last job reports is about the generation the first one began.
func TestChainWorksOnOneGeneration(t *testing.T) {
	now := time.Date(2026, 7, 2, 0, 40, 0, 0, time.UTC)
	yesterday, today := now.Add(-24*time.Hour-40*time.Minute), now.Add(-40*time.Minute)
	world := World{ObservedAt: now, Jobs: map[string]*JobRun{
		"dump": {
			JobTerms: JobTerms{Slot: today, Completions: 1, Deadline: Duration(time.Hour)}, StartedAt: today,
			Completed: yesterday.Add(time.Minute), CompletedSlot: yesterday,
		},
		"send": {
			JobTerms:  JobTerms{Slot: yesterday, Completions: 1, Deadline: Duration(time.Hour)},
			Succeeded: []int{0}, Completed: yesterday.Add(2 * time.Minute), CompletedSlot: yesterday,
		},
	}}
	send := chained("send", "dump")
	send.AcceptedAt = yesterday.Add(-time.Hour)
	if slot, due := dueSlot(send, world); due {
		t.Fatalf("the dump is still being written, and it is sent for %s", slot)
	}
	dump := world.Jobs["dump"]
	dump.Succeeded, dump.Completed, dump.CompletedSlot = []int{0}, now, today
	slot, due := dueSlot(send, world)
	if !due || !slot.Equal(today) {
		t.Fatalf("due %v for %s, want %s", due, slot, today)
	}
	if got, want := send.Workload.Schedule.terms(slot).Generation(), dump.Generation(); got != want || got != "20260702T000000Z" {
		t.Fatalf("generation %q, and the dump has %q", got, want)
	}
}

// What was there before a job was accepted is not for it, and neither is a run that failed.
func TestChainWaitsForASuccess(t *testing.T) {
	now := time.Date(2026, 7, 2, 0, 40, 0, 0, time.UTC)
	check := chained("check", "send")
	check.AcceptedAt = now
	world := World{ObservedAt: now, Jobs: map[string]*JobRun{"send": {
		JobTerms:  JobTerms{Slot: now.Add(-time.Hour), Completions: 1, Deadline: Duration(time.Hour)},
		Completed: now.Add(-time.Minute), CompletedSlot: now.Add(-time.Hour),
	}}}
	if _, due := dueSlot(check, world); due {
		t.Fatal("a run from before the job was accepted is due")
	}
	world.Jobs["send"] = &JobRun{JobTerms: JobTerms{Slot: now, Completions: 1}, Failed: 1}
	if _, due := dueSlot(check, world); due {
		t.Fatal("a run that failed is followed")
	}
	if _, due := dueSlot(chained("check", "nobody"), world); due {
		t.Fatal("a job that does not exist is followed")
	}
}

func TestScheduleFollowsTheClockOrAJob(t *testing.T) {
	for name, test := range map[string]struct {
		schedule Schedule
		fine     bool
	}{
		"clock":             {Schedule{Cron: "0 3 * * *"}, true},
		"job":               {Schedule{After: "dump"}, true},
		"both":              {Schedule{Cron: "0 3 * * *", After: "dump"}, false},
		"neither":           {Schedule{}, false},
		"no name":           {Schedule{After: "Not A Name"}, false},
		"protects":          {Schedule{After: "dump", Protects: []string{"db"}}, true},
		"protects it twice": {Schedule{After: "dump", Protects: []string{"db", "db"}}, false},
	} {
		if err := test.schedule.Validate(); (err == nil) != test.fine {
			t.Errorf("%s: %v", name, err)
		}
	}
}
