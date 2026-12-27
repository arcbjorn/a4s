package server

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"testing"
	"time"

	"github.com/arcbjorn/a4s/control"
)

// cluster is a server with simulated nodes and one goal after the other.
type cluster struct {
	*Server
	t        testing.TB
	path     string
	base     control.World
	executor *control.MemoryExecutor
}

func newCluster(t testing.TB, nodes, goals int) *cluster {
	t.Helper()
	c := &cluster{t: t, path: filepath.Join(t.TempDir(), "events.log"), base: control.World{Nodes: map[string]*control.Node{}}}
	var ids []string
	for i := range nodes {
		id := fmt.Sprintf("n%d", i)
		ids = append(ids, id)
		c.base.Nodes[id] = &control.Node{ID: id, Healthy: true, Capacity: control.Resources{CPUMillis: 64_000, MemoryMB: 256_000}}
	}
	c.open()
	c.executor = control.NewMemoryExecutor(c.base)
	if err := c.ObserveNodes(ids); err != nil {
		t.Fatal(err)
	}
	for i := range goals {
		goal := testGoal()
		goal.ID, goal.Workload.Name, goal.Constraints.RequiredLabels = fmt.Sprintf("w%d", i), fmt.Sprintf("w%d", i), nil
		if err := c.Submit(goal); err != nil {
			t.Fatal(err)
		}
		c.look(i)
	}
	return c
}

func (c *cluster) open() {
	c.t.Helper()
	server, err := Open(Config{EventLog: c.path, Base: c.base}, control.StorageAgent{}, control.RemediationAgent{},
		control.RolloutAgent{}, control.PlacementAgent{}, control.NetworkAgent{}, control.CleanupAgent{})
	if err != nil {
		c.t.Fatal(err)
	}
	c.Server = server
}

func (c *cluster) look(goal int) {
	id := fmt.Sprintf("w%d", goal)
	if err := c.Reconcile(id, executorOver{c.executor}, webProber(c.executor, control.AllocationID(id, 0))()); err != nil {
		c.t.Fatalf("%s: %v", id, err)
	}
}

// A server looks at every goal every few seconds, and nearly always there is nothing to do. What
// one such look costs may grow with the number of goals, and not with its square: that ended at
// a hundred goals on ten nodes, where a server was busy with nothing else.
//
// It counts allocations, because they are the same on every machine.
func TestALookAtAnIdleGoalGrowsNoFasterThanTheCluster(t *testing.T) {
	cost := func(nodes, goals int) uint64 {
		c := newCluster(t, nodes, goals)
		defer c.Close()
		c.look(0)
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		for i := range 10 {
			c.look(i)
		}
		runtime.ReadMemStats(&after)
		return (after.Mallocs - before.Mallocs) / 10
	}
	small, large := cost(4, 20), cost(8, 80)
	t.Logf("%d allocations with 20 goals on 4 nodes, %d with 80 on 8", small, large)
	// Twice the nodes and four times the goals are eight times the names that nodes hold.
	if large > 8*small {
		t.Errorf("a look at an idle goal takes %d allocations with 20 goals, and %d with 80", small, large)
	}
}

// BenchmarkCluster says how a server does with NODES and GOALS:
//
//	NODES=30 GOALS=500 go test ./server -run - -bench Cluster -benchtime 200x
func BenchmarkCluster(b *testing.B) {
	number := func(name string, otherwise int) int {
		if value, err := strconv.Atoi(os.Getenv(name)); err == nil {
			return value
		}
		return otherwise
	}
	nodes, goals := number("NODES", 10), number("GOALS", 100)
	begun := time.Now()
	c := newCluster(b, nodes, goals)
	deploy := time.Since(begun) / time.Duration(goals)
	i := 0
	for b.Loop() {
		c.look(i % goals)
		i++
	}
	b.StopTimer()
	b.ReportMetric(float64(deploy.Milliseconds()), "ms/deploy")
	b.ReportMetric(float64(b.Elapsed().Milliseconds())/float64(b.N)*float64(goals)/1000, "s/round")
	events := c.Status().Events
	_ = c.Close()
	begun = time.Now()
	c.open()
	b.ReportMetric(float64(time.Since(begun).Milliseconds()), "ms/restart")
	b.ReportMetric(float64(events), "events")
	_ = c.Close()
}
