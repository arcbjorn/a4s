package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"net/netip"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/arcbjorn/a4s/control"
	"github.com/arcbjorn/a4s/obs"
	"github.com/arcbjorn/a4s/recovery"
	"github.com/arcbjorn/a4s/server"
	"github.com/arcbjorn/a4s/source"
	"github.com/arcbjorn/a4s/update"
)

// goalStates reports for every goal whether it was met when it was last driven.
type goalStates struct {
	metrics      *obs.Metrics
	met, waiting map[string]int64
}

func newGoalStates(metrics *obs.Metrics) *goalStates {
	return &goalStates{metrics: metrics, met: map[string]int64{}, waiting: map[string]int64{}}
}

// begin starts a pass over the goals there are now. One that was withdrawn is no longer
// reported, one that was not driven yet keeps what it had, and one that is suspended is
// not met: nothing drives it.
func (g *goalStates) begin(goals []control.Goal, suspended map[string]string) {
	driven := make(map[string]bool, len(goals))
	for _, goal := range goals {
		driven[goal.ID] = true
	}
	for _, states := range []map[string]int64{g.met, g.waiting} {
		maps.DeleteFunc(states, func(id string, _ int64) bool { return !driven[id] })
		for id := range suspended {
			states[id] = 0
		}
	}
	g.publish()
}

// record notes how driving a goal ended, and whether it has a new image on trial while
// enough copies serve.
func (g *goalStates) record(id string, err error, trying bool) {
	var changed *control.GoalChanged
	if errors.As(err, &changed) {
		return
	}
	var pacing control.Pacing
	g.met[id], g.waiting[id] = 0, 0
	switch {
	case err == nil:
		g.met[id] = 1
	case trying, errors.As(err, &pacing) && pacing.Chosen:
		g.waiting[id] = 1
	}
	g.publish()
}

func (g *goalStates) publish() {
	g.metrics.SetGauges("a4s_goal_met", "goal", g.met)
	g.metrics.SetGauges("a4s_goal_waiting", "goal", g.waiting)
}

// recordImages notes for every goal that follows a registry when that last answered, and
// whether what it has was tried and undone.
func recordImages(metrics *obs.Metrics, states map[string]server.ImageState) {
	checked, undone := make(map[string]int64, len(states)), make(map[string]int64, len(states))
	for id, state := range states {
		checked[id], undone[id] = state.Checked.Unix(), 0
		if state.Undone {
			undone[id] = 1
		}
	}
	metrics.SetGauges("a4s_image_checked_timestamp_seconds", "goal", checked)
	metrics.SetGauges("a4s_image_update_undone", "goal", undone)
}

// recordJobs notes for every goal with a schedule when a run of it last succeeded, and when
// it was accepted. One that never succeeded has only the latter: an alert can give it time
// from there on, and nobody takes it for one that works.
func recordJobs(metrics *obs.Metrics, goals []control.Goal, world control.World) {
	succeeded, accepted := map[string]int64{}, map[string]int64{}
	for _, goal := range goals {
		if goal.Workload.Schedule == nil {
			continue
		}
		accepted[goal.ID] = goal.AcceptedAt.Unix()
		if run := world.Jobs[goal.Workload.Name]; run != nil && !run.Completed.IsZero() {
			succeeded[goal.ID] = run.Completed.Unix()
		}
	}
	metrics.SetGauges("a4s_job_success_timestamp_seconds", "goal", succeeded)
	metrics.SetGauges("a4s_job_accepted_timestamp_seconds", "goal", accepted)
}

// nodeStates says for each node of the inventory whether it is connected. A node that
// only history knows is gone, and nobody expects it back.
func nodeStates(inventory control.World, connected []string) map[string]int64 {
	states := make(map[string]int64, len(inventory.Nodes))
	for id := range inventory.Nodes {
		states[id] = 0
	}
	for _, id := range connected {
		if _, known := states[id]; known {
			states[id] = 1
		}
	}
	return states
}

// recordGitSync notes how reading the goals from the repository went. The time is that of
// the last read that worked, so that one which hangs shows as well as one that fails.
func recordGitSync(metrics *obs.Metrics, now time.Time, result source.Result, err error) {
	refused := int64(0)
	if errors.Is(err, source.ErrMovedBack) {
		refused = 1
	}
	metrics.SetGauge("a4s_git_history_refused", refused)
	// What was refused stands until another commit is read: a repository that has not
	// changed since is skipped, and says nothing about it.
	if result.Changed {
		metrics.SetGauge("a4s_git_rejected_files", int64(len(result.Rejected)))
	}
	// A commit in which every goal is refused is an error too, and yet it was read.
	if err == nil || result.Changed {
		metrics.SetGauge("a4s_git_read_timestamp_seconds", now.Unix())
		// With the goals it is in, so that whoever pushed a change can wait for it.
		if result.Commit != "" {
			metrics.SetGauges("a4s_git_commit_info", "commit", map[string]int64{result.Commit: 1})
		}
	}
}

// metricsAddress checks the address for metrics. They are served without a signature, so
// one that the internet or every network of the host reaches is refused.
func metricsAddress(value string) error {
	address, err := netip.ParseAddrPort(value)
	if err != nil {
		return fmt.Errorf("metrics needs an IP address and a port: %w", err)
	}
	ip := address.Addr().Unmap()
	if !ip.IsLoopback() && !ip.IsPrivate() && !control.IsPrivateRange(netip.PrefixFrom(ip, ip.BitLen())) {
		return fmt.Errorf("metrics are readable without a signature, so %s has to be a loopback, private or tailnet address", ip)
	}
	return nil
}

// serveMetrics answers a scraper until the context ends. The address is often one of the
// tailnet, which a host that has just booted does not have yet, and monitoring that is
// not there must not keep the control plane from running: it keeps trying.
func serveMetrics(ctx context.Context, logger *slog.Logger, handler http.Handler, address string, retry time.Duration) {
	var reported string
	for ctx.Err() == nil {
		listener, err := net.Listen("tcp", address)
		if err == nil {
			logger.Info("serving metrics without a signature", slog.String("addr", listener.Addr().String()))
			httpServer := &http.Server{
				Handler: handler, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second,
				WriteTimeout: 30 * time.Second, IdleTimeout: 2 * time.Minute, MaxHeaderBytes: 16 << 10,
			}
			stop := context.AfterFunc(ctx, func() { _ = httpServer.Close() })
			err = httpServer.Serve(listener)
			stop()
			if errors.Is(err, http.ErrServerClosed) {
				return
			}
		}
		if message := err.Error(); message != reported {
			logger.Warn("not serving metrics, will keep trying", slog.Any("error", err))
			reported = message
		}
		select {
		case <-ctx.Done():
		case <-time.After(retry):
		}
	}
}

// recordBackups notes how old the data is that a job has proved to be restorable, for
// every workload that one protects. It is the time the data was copied, not the time it
// was looked at: a check that goes on succeeding with last week's copy grows old here.
//
// A workload whose job never succeeded has no such time. Since when there is a job that
// should have proved it is told for every one.
func recordBackups(metrics *obs.Metrics, goals []control.Goal, world control.World) {
	generations, verified, expected := map[string]int64{}, map[string]int64{}, map[string]int64{}
	for _, goal := range goals {
		schedule := goal.Workload.Schedule
		if schedule == nil {
			continue
		}
		for _, workload := range schedule.Protects {
			if at := goal.AcceptedAt.Unix(); expected[workload] == 0 || at < expected[workload] {
				expected[workload] = at
			}
		}
		run := world.Jobs[goal.Workload.Name]
		if run == nil || run.CompletedSlot.IsZero() {
			continue
		}
		at := run.CompletedSlot.Unix()
		generations[goal.ID] = at
		for _, workload := range schedule.Protects {
			verified[workload] = max(verified[workload], at)
		}
	}
	metrics.SetGauges("a4s_job_generation_timestamp_seconds", "goal", generations)
	metrics.SetGauges("a4s_backup_verified_timestamp_seconds", "workload", verified)
	metrics.SetGauges("a4s_backup_expected_timestamp_seconds", "workload", expected)
}

// recordWorld notes for every goal whether what runs is what it asks for, and whether it
// is beyond what is repaired automatically, and for every route whether it answers.
func recordWorld(metrics *obs.Metrics, goals []control.Goal, world control.World) {
	current, escalated, routes := map[string]int64{}, map[string]int64{}, map[string]int64{}
	restarts := map[string]int64{}
	now := world.Now()
	for _, goal := range goals {
		goal = goal.Effective()
		escalated[goal.ID] = 0
		if len(control.Escalated(goal, world)) > 0 {
			escalated[goal.ID] = 1
		}
		if goal.Workload.Schedule == nil {
			current[goal.ID] = 1
		}
		if goal.Route != nil {
			routes[goal.Route.Key()] = 0
			if world.Routes[goal.Route.Key()].ReachableAt(now) {
				routes[goal.Route.Key()] = 1
			}
		}
		copies := 0
		for id, allocation := range world.Allocations {
			if allocation.Workload != goal.Workload.Name || goal.Workload.Schedule != nil {
				continue
			}
			restarts[id] = int64(allocation.Restarts)
			copies++
			if allocation.Image != goal.Workload.Image || allocation.Digest != goal.Workload.Digest() {
				current[goal.ID] = 0
			}
		}
		if copies == 0 && goal.Workload.Schedule == nil {
			current[goal.ID] = 0
		}
	}
	metrics.SetGauges("a4s_goal_image_current", "goal", current)
	metrics.SetGauges("a4s_goal_escalated", "goal", escalated)
	metrics.SetGauges("a4s_route_verified", "route", routes)
	metrics.SetGauges("a4s_allocation_repair_restarts", "allocation", restarts)
}

// marks gives every goal a 1 if it is among the named ones, and a 0 if not.
func marks(goals []control.Goal, named []string) map[string]int64 {
	values := make(map[string]int64, len(goals))
	for _, goal := range goals {
		values[goal.ID] = 0
	}
	for _, id := range named {
		values[id] = 1
	}
	return values
}

// recordNodeBuilds notes which version of a4s each connected node runs.
func recordNodeBuilds(metrics *obs.Metrics, builds map[string]string) {
	series := make([]obs.Series, 0, len(builds))
	for _, node := range slices.Sorted(maps.Keys(builds)) {
		series = append(series, obs.Series{
			Labels: []obs.Label{{Name: "node", Value: node}, {Name: "version", Value: cmp.Or(builds[node], "unknown")}}, Value: 1,
		})
	}
	metrics.SetSeries("a4s_node_info", series)
}

// recordController notes what does not change while this process runs.
func recordController(metrics *obs.Metrics, environment control.Environment, epoch string) {
	metrics.SetGauges("a4s_build_info", "version", map[string]int64{buildVersion(): 1})
	metrics.SetGauges("a4s_environment", "environment", map[string]int64{string(environment): 1})
	metrics.SetGauge("a4s_controller_epoch", int64(control.EpochNumber(epoch)))
	metrics.SetGauge("a4s_controller_superseded", 0)
	metrics.SetGauge("a4s_git_history_refused", 0)
}

// watchController keeps up what changes without anybody driving a goal: how much memory
// this process takes, and when each destination last got a backup of it. The backups are
// made by another process, which leaves a note.
func watchController(ctx context.Context, logger *slog.Logger, metrics *obs.Metrics, instance *server.Server, status, updates string) {
	ticker := time.NewTicker(controllerInterval)
	defer ticker.Stop()
	var reported, reportedUpdate string
	for {
		if updates != "" {
			noted, err := update.ReadStatus(updates)
			if err == nil {
				recordUpdate(metrics, noted)
			} else if message := err.Error(); message != reportedUpdate {
				logger.Warn("cannot tell which release this host should run", slog.Any("error", err))
				reportedUpdate = message
			}
		}
		if bytes, err := residentMemory("/proc/self/statm"); err == nil {
			metrics.SetGauge("a4s_controller_memory_bytes", bytes)
		}
		if instance.Superseded() != nil {
			metrics.SetGauge("a4s_controller_superseded", 1)
		}
		if status != "" {
			noted, err := recovery.ReadStatus(status)
			if err != nil {
				if message := err.Error(); message != reported {
					logger.Warn("cannot tell how old the backups of this controller are", slog.Any("error", err))
					reported = message
				}
			} else {
				recordRecovery(metrics, noted)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

const controllerInterval = 15 * time.Second

// recordRecovery notes the age of the latest archive, here and at every destination. One
// that never got any has the age of the epoch, which nobody takes for a recent backup.
func recordRecovery(metrics *obs.Metrics, status recovery.Status) {
	ages := map[string]int64{"local": unixOrZero(status.Created.TakenAt)}
	for name, receipt := range status.Sent {
		ages[name] = unixOrZero(receipt.TakenAt)
	}
	metrics.SetGauges("a4s_controller_backup_timestamp_seconds", "destination", ages)
}

func unixOrZero(at time.Time) int64 {
	if at.IsZero() {
		return 0
	}
	return at.Unix()
}

// residentMemory reads the second field of statm, in pages.
func residentMemory(path string) (int64, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return 0, err
	}
	fields := strings.Fields(string(raw))
	if len(fields) < 2 {
		return 0, fmt.Errorf("%s has %d fields", path, len(fields))
	}
	pages, err := strconv.ParseInt(fields[1], 10, 64)
	return pages * int64(os.Getpagesize()), err
}

// recordGPUs notes how many copies have each GPU that a node may hand out: none, one that has it
// alone, or several that share it.
func recordGPUs(metrics *obs.Metrics, world control.World) {
	var series []obs.Series
	for _, id := range slices.Sorted(maps.Keys(world.Nodes)) {
		holders := control.GPUHolders(world, id)
		for _, gpu := range world.Nodes[id].GPUs {
			series = append(series, obs.Series{
				Labels: []obs.Label{{Name: "gpu", Value: gpu.Device}, {Name: "node", Value: id}}, Value: int64(len(holders[gpu.Device])),
			})
		}
	}
	metrics.SetSeries("a4s_gpu_copies", series)
}
