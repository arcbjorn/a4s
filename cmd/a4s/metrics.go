package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"net/netip"
	"time"

	"github.com/arcbjorn/a4s/control"
	"github.com/arcbjorn/a4s/obs"
	"github.com/arcbjorn/a4s/server"
	"github.com/arcbjorn/a4s/source"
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

// recordJobs notes for every goal with a schedule when a run of it last succeeded. One that
// never did counts from when it was accepted, so that a backup which has not worked once
// grows as old as one that stopped working.
func recordJobs(metrics *obs.Metrics, goals []control.Goal, world control.World) {
	succeeded := map[string]int64{}
	for _, goal := range goals {
		if goal.Workload.Schedule == nil {
			continue
		}
		last := goal.AcceptedAt
		if run := world.Jobs[goal.Workload.Name]; run != nil && !run.Completed.IsZero() {
			last = run.Completed
		}
		succeeded[goal.ID] = last.Unix()
	}
	metrics.SetGauges("a4s_job_success_timestamp_seconds", "goal", succeeded)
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
	// What was refused stands until another commit is read: a repository that has not
	// changed since is skipped, and says nothing about it.
	if result.Changed {
		metrics.SetGauge("a4s_git_rejected_files", int64(len(result.Rejected)))
	}
	// A commit in which every goal is refused is an error too, and yet it was read.
	if err == nil || result.Changed {
		metrics.SetGauge("a4s_git_read_timestamp_seconds", now.Unix())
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
