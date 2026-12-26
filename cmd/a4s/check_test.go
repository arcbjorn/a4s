package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/arcbjorn/a4s/control"
)

const checkInventory = `{"world": {"revision": 0, "nodes": {"edge": {"id": "edge", "labels": {"host": "edge"},
  "capacity": {"cpu_millis": 1000, "memory_mb": 1024}, "healthy": true}}}}`

// checkedGoal is one that production has nothing against.
func checkedGoal(id string, change func(*control.Goal)) control.Goal {
	goal := control.Goal{
		APIVersion: "a4s.io/v1alpha1", ID: id, Objective: "keep " + id,
		Workload: control.WorkloadSpec{
			Name: id, Image: "registry.example/" + id + "@sha256:" + strings.Repeat("ab", 32), Replicas: 1, Port: 8080,
			Resources: control.Resources{CPUMillis: 100, MemoryMB: 64}, Policy: &control.NetworkPolicy{},
		},
		Constraints: control.Constraints{AllowedNodes: []string{"edge"}},
	}
	goal.Workload.User = "1000"
	if change != nil {
		change(&goal)
	}
	return goal
}

func goalsIn(t *testing.T, goals ...control.Goal) string {
	t.Helper()
	dir := t.TempDir()
	for _, goal := range goals {
		raw, err := json.Marshal(goal)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, goal.ID+".json"), raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func job(id, after string, protects ...string) control.Goal {
	return checkedGoal(id, func(g *control.Goal) {
		g.Workload.Port = 0
		g.Workload.Schedule = &control.Schedule{After: after, Protects: protects}
		if after == "" {
			g.Workload.Schedule.Cron = "0 3 * * *"
		}
	})
}

func TestCheckFindsWhatDoesNotFitTogether(t *testing.T) {
	inventory := written(t, "inventory.json", checkInventory)
	database := checkedGoal("db", func(g *control.Goal) {
		g.Workload.Volumes = []control.VolumeRef{{Name: "data", MountPath: "/data"}}
	})
	for name, test := range map[string]struct {
		goals []control.Goal
		want  string
	}{
		"fine":            {[]control.Goal{checkedGoal("web", nil), database, job("dump", ""), job("verify", "dump", "db")}, ""},
		"no backup":       {[]control.Goal{database}, "schedule.protects"},
		"nobody first":    {[]control.Goal{job("verify", "dump")}, "no such job"},
		"a circle":        {[]control.Goal{job("one", "two"), job("two", "one")}, "follows itself"},
		"too much":        {[]control.Goal{checkedGoal("web", func(g *control.Goal) { g.Workload.Resources.MemoryMB = 2048 })}, "MB"},
		"another machine": {[]control.Goal{checkedGoal("web", func(g *control.Goal) { g.Constraints.AllowedNodes = []string{"moon"} })}, "moon"},
		"as root":         {[]control.Goal{checkedGoal("web", func(g *control.Goal) { g.Workload.User = "0" })}, "root"},
	} {
		t.Run(name, func(t *testing.T) {
			stdout, _, err := runCLI(t, "check", "--goals", goalsIn(t, test.goals...), "--inventory", inventory)
			if test.want == "" {
				if err != nil {
					t.Fatalf("%v\n%s", err, stdout)
				}
				return
			}
			if err == nil || !strings.Contains(stdout, test.want) {
				t.Fatalf("want something about %q, got %v\n%s", test.want, err, stdout)
			}
		})
	}
}

func TestCheckSaysWhatAChangeTakesAway(t *testing.T) {
	inventory := written(t, "inventory.json", checkInventory)
	before := goalsIn(t, checkedGoal("web", nil), checkedGoal("api", nil))
	renamed := checkedGoal("web", nil)
	renamed.ID = "website"
	after := goalsIn(t, renamed)
	args := []string{"check", "--goals", after, "--inventory", inventory, "--against", before}
	stdout, _, err := runCLI(t, args...)
	if err == nil || !strings.Contains(stdout, `goal "web" is now "website"`) || !strings.Contains(stdout, `goal "api" is gone`) {
		t.Fatalf("%v\n%s", err, stdout)
	}
	if _, _, err := runCLI(t, append(args, "--allow-disruptive")...); err != nil {
		t.Fatalf("a change that is meant is refused: %v", err)
	}
}
