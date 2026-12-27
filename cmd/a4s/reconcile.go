package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"time"

	"github.com/arcbjorn/a4s/control"
	a4snode "github.com/arcbjorn/a4s/node"
	"github.com/arcbjorn/a4s/obs"
	"github.com/arcbjorn/a4s/server"
)

// lane is a queue with its own workers.
//
// Two of them keep a deployment from holding up a repair: an image that does not arrive
// occupies one of the places for deployments, for as long as a goal may take, and every
// copy that crashed, every backup that is due and every measurement goes its way.
type lane int

const (
	repairs lane = iota
	deployments
	lanes
)

func (l lane) String() string {
	if l == deployments {
		return "deployment"
	}
	return "repair"
}

// reconcilerConfig bounds how goals are driven beside each other.
type reconcilerConfig struct {
	// Repairs and Deployments are how many goals of each kind go on at a time.
	Repairs, Deployments int
	// Deadline is how long one goal may be driven before it has to make room and start
	// over. An image that is half there goes on from where it was.
	Deadline time.Duration
	// Updates is how often a registry is asked for each goal, and zero for never.
	Updates time.Duration
	// Releases is the file that says which image of each goal was accepted. Empty
	// writes none.
	Releases string
}

const (
	reconcileInterval = 5 * time.Second
	// startInterval applies until the known nodes are back after a start of the server.
	startInterval = 500 * time.Millisecond
	// firstLook is when a goal that has just changed is driven again if it is not met yet. The pause
	// doubles each time, until it reaches the interval of all goals.
	firstLook = 250 * time.Millisecond
	// stopLimit is how long a stopping server waits for actions that nobody can take
	// back. It is less than what systemd gives it.
	stopLimit = 20 * time.Second
)

// run is a goal that is being driven.
type run struct {
	lane    lane
	started time.Time
}

// driven is how that ended for one version of a goal.
type driven struct {
	goal    control.Goal
	leaving bool
	took    time.Duration
	err     error
}

// followedImage is what asking a registry came to.
type followedImage struct {
	goal   string
	change *server.ImageChange
	err    error
}

// reconciler drives the accepted goals. One goroutine keeps the books, which are this
// struct, and starts others that each drive one goal.
type reconciler struct {
	config    reconcilerConfig
	logger    *slog.Logger
	instance  *server.Server
	executor  *a4snode.RegistryExecutor
	observer  *a4snode.RegistryObserver
	registry  *a4snode.Registry
	metrics   *obs.Metrics
	inventory control.World

	outcomes, lookups outcomeLog
	states            *goalStates
	// waiting says since when each goal has been due to be driven, running which are, and
	// ended how each was when it last came to an end.
	waiting map[string]time.Time
	running map[string]run
	ended   map[string]driven
	took    map[string]int64
	results chan driven
	follows chan followedImage
	asking  bool
	accepts releaseManifest
	// hurried is the next pause of each goal that has just changed. again are the goals that changed
	// while they were driven, and soon announces that a pause is over.
	hurried map[string]time.Duration
	again   map[string]bool
	soon    chan string
}

func newReconciler(config reconcilerConfig, logger *slog.Logger, instance *server.Server,
	executor *a4snode.RegistryExecutor, observer *a4snode.RegistryObserver,
	registry *a4snode.Registry, metrics *obs.Metrics, inventory control.World) *reconciler {
	return &reconciler{
		config: config, logger: logger, instance: instance, executor: executor, observer: observer,
		registry: registry, metrics: metrics, inventory: inventory,
		outcomes: outcomeLog{logger: logger, last: make(map[string]string)},
		lookups:  outcomeLog{logger: logger, last: make(map[string]string)},
		states:   newGoalStates(metrics),
		waiting:  make(map[string]time.Time), running: make(map[string]run),
		ended: make(map[string]driven), took: make(map[string]int64),
		// There is room for every result, so nobody waits to hand one in after the
		// loop has ended.
		results: make(chan driven, config.Repairs+config.Deployments),
		follows: make(chan followedImage, 1),
		accepts: openReleaseManifest(config.Releases, logger),
		hurried: make(map[string]time.Duration), again: make(map[string]bool), soon: make(chan string, 64),
	}
}

// prober is new for every goal because its target set is the engine's, and the engine is
// rebuilt per reconciliation. The observer underneath keeps its node connections.
func (r *reconciler) prober() control.Prober {
	return control.NewMeasuredProber(r.observer, map[string]control.ProbeTarget{})
}

// loop drives accepted goals whenever nodes are connected. A goal that cannot converge is
// reported and retried rather than terminating the server, because the cause is usually a
// node that has not connected yet.
func (r *reconciler) loop(ctx context.Context) error {
	ticker := time.NewTicker(startInterval)
	defer ticker.Stop()
	started, settled, starting := time.Now(), false, true
	// Nothing was checked yet. That is worth a call once it has gone on for a while.
	r.metrics.SetGauge("a4s_goals_checked_timestamp_seconds", started.Unix())
	for {
		select {
		case <-ctx.Done():
			r.logger.Info("shutting down", slog.Int("still_driven", len(r.running)))
			r.wait()
			return nil
		case result := <-r.results:
			r.finish(result)
			// Whoever was waiting for the place does not wait for the next tick.
			r.start(ctx)
		case followed := <-r.follows:
			r.asking = false
			r.answered(followed)
		case id := <-r.instance.Changed():
			r.hasten(id)
			if settled && len(r.registry.Nodes()) > 0 {
				r.start(ctx)
			}
		case id := <-r.soon:
			if _, hurried := r.hurried[id]; hurried && settled && len(r.registry.Nodes()) > 0 {
				r.due(id)
				r.start(ctx)
			}
		case <-ticker.C:
			// A tick and a shutdown can be ready together. The sessions are
			// being closed by then, and recording that as every node having
			// stopped answering would date an outage that never happened.
			if ctx.Err() != nil {
				continue
			}
			connected := r.registry.Nodes()
			r.metrics.SetGauge("a4s_connected_nodes", int64(len(connected)))
			r.metrics.SetGauges("a4s_node_connected", "node", nodeStates(r.inventory, connected))
			recordNodeBuilds(r.metrics, r.registry.Builds())
			recordGPUs(r.metrics, r.instance.World())
			if !settled && settling(time.Since(started), r.instance.World(), connected) {
				continue
			}
			if starting {
				starting = false
				ticker.Reset(reconcileInterval)
			}
			// Reachability is recorded before reconciling, so this round's
			// placement decisions are made against what the control plane can
			// actually talk to rather than against last tick's belief.
			if err := r.instance.ObserveSessions(r.registry.Sessions()); err != nil {
				r.logger.Warn("record node reachability", slog.Any("error", err))
			}
			if len(connected) == 0 {
				continue
			}
			if !settled {
				settled = true
				if err := r.instance.Measure(r.prober); err != nil {
					r.logger.Warn("measure running workloads", slog.Any("error", err))
				}
			}
			r.tick(ctx)
		}
	}
}

// tick makes every goal due that is not being driven, and starts as many as there is room
// for.
func (r *reconciler) tick(ctx context.Context) {
	goals, now := r.instance.Goals(), time.Now()
	r.states.begin(goals, r.instance.SuspendedGoals())
	known := make(map[string]bool, len(goals))
	for _, goal := range goals {
		known[goal.ID] = true
		if _, busy := r.running[goal.ID]; busy {
			continue
		}
		if _, due := r.waiting[goal.ID]; !due {
			r.waiting[goal.ID] = now
		}
	}
	gone := func(id string) bool { return !known[id] }
	maps.DeleteFunc(r.waiting, func(id string, _ time.Time) bool { return gone(id) })
	maps.DeleteFunc(r.ended, func(id string, _ driven) bool { return gone(id) })
	maps.DeleteFunc(r.took, func(id string, _ int64) bool { return gone(id) })
	maps.DeleteFunc(r.hurried, func(id string, _ time.Duration) bool { return gone(id) })
	maps.DeleteFunc(r.again, func(id string, _ bool) bool { return gone(id) })
	r.start(ctx)
	r.follow(goals)
	r.accepts.keep(goals)

	world := r.instance.View()
	recordJobs(r.metrics, goals, world)
	recordBackups(r.metrics, goals, world)
	recordWorld(r.metrics, goals, world)
	recordImages(r.metrics, r.instance.ImageStates())
	r.metrics.SetGauges("a4s_goal_held", "goal", marks(goals, r.instance.Held()))
	r.metrics.SetGauge("a4s_deciding_seconds", int64(r.instance.Deciding().Seconds()))
	r.recordQueue(now)
	if len(goals) == 0 {
		// There is nothing to be late with.
		r.metrics.SetGauge("a4s_goals_checked_timestamp_seconds", now.Unix())
	}
}

// hasten makes a goal due that has just changed, or all of them if something was released that any
// of them may wait for.
func (r *reconciler) hasten(id string) {
	if id != "" {
		r.hurried[id] = firstLook
		r.due(id)
		return
	}
	for _, goal := range r.instance.Goals() {
		r.due(goal.ID)
	}
}

// due has a goal driven as soon as there is room. One that is being driven follows itself, because
// the present run may have begun before the change.
func (r *reconciler) due(id string) {
	if _, busy := r.running[id]; busy {
		r.again[id] = true
		return
	}
	if _, waits := r.waiting[id]; !waits {
		r.waiting[id] = time.Now()
	}
}

// lookAgain has a goal that has just changed driven again shortly, for as long as there is something
// to wait for: a replica that starts, an init step, or a job that runs.
func (r *reconciler) lookAgain(result driven) {
	id := result.goal.ID
	if r.again[id] {
		delete(r.again, id)
		r.due(id)
		return
	}
	pause, hurried := r.hurried[id]
	if !hurried {
		return
	}
	state, standing := r.instance.GoalState(id)
	waits := standing && (result.err != nil || state.Job.Active(time.Now()))
	if !waits || pause >= reconcileInterval {
		delete(r.hurried, id)
		return
	}
	r.hurried[id] = 2 * pause
	time.AfterFunc(pause, func() {
		// Without room for it, the goal is driven at the next interval.
		select {
		case r.soon <- id:
		default:
		}
	})
}

// start gives the free places to the goals that have waited longest.
func (r *reconciler) start(ctx context.Context) {
	if ctx.Err() != nil || len(r.waiting) == 0 {
		return
	}
	places := [lanes]int{repairs: r.config.Repairs, deployments: r.config.Deployments}
	for _, busy := range r.running {
		places[busy.lane]--
	}
	if places[repairs] < 1 && places[deployments] < 1 {
		return
	}
	goals := make(map[string]control.Goal)
	for _, goal := range r.instance.Goals() {
		goals[goal.ID] = goal
	}
	world := r.instance.View()
	due := slices.SortedFunc(maps.Keys(r.waiting), func(a, b string) int {
		return cmp.Or(r.waiting[a].Compare(r.waiting[b]), cmp.Compare(a, b))
	})
	for _, id := range due {
		goal, standing := goals[id]
		if !standing {
			delete(r.waiting, id)
			continue
		}
		in := deployments
		if control.Urgent(goal, world) {
			in = repairs
		}
		if places[in] < 1 {
			continue
		}
		places[in]--
		delete(r.waiting, id)
		r.running[id] = run{lane: in, started: time.Now()}
		r.metrics.Count("a4s_reconciliations_total")
		go r.drive(ctx, goal, r.instance.Leaving(id))
	}
}

// drive drives one goal and hands in how that ended.
func (r *reconciler) drive(ctx context.Context, goal control.Goal, leaving bool) {
	limited, cancel := context.WithTimeoutCause(ctx, r.config.Deadline,
		fmt.Errorf("it took longer than %s", r.config.Deadline))
	defer cancel()
	started := time.Now()
	err := r.instance.ReconcileContext(limited, goal.ID, r.executor.Fork(), r.prober())
	r.results <- driven{goal: goal, leaving: leaving, took: time.Since(started), err: err}
}

// wait gives the goals that are being driven time to come to a point where they can stop.
func (r *reconciler) wait() {
	limit := time.NewTimer(stopLimit)
	defer limit.Stop()
	for len(r.running) > 0 {
		select {
		case result := <-r.results:
			delete(r.running, result.goal.ID)
		case <-limit.C:
			r.logger.Warn("stopping while goals are still being driven; what their nodes do is recorded there",
				slog.Any("goals", slices.Sorted(maps.Keys(r.running))))
			return
		}
	}
}

// finish keeps the books on a goal that was driven.
func (r *reconciler) finish(result driven) {
	id, err := result.goal.ID, result.err
	delete(r.running, id)
	defer r.lookAgain(result)
	r.ended[id], r.took[id] = result, result.took.Milliseconds()
	// An image is judged by what became of the goal that names it, and not of the version
	// before, which may have been driven until now.
	if state, standing := r.instance.GoalState(id); standing && state.Goal.Equal(result.goal) {
		r.changed(r.instance.JudgeImage(id, err))
	}
	r.states.record(id, err, r.instance.ImageStates()[id].Trying)
	r.metrics.SetGauges("a4s_reconcile_duration_milliseconds", "goal", r.took)
	// What the goals are reported as is as old as this.
	r.metrics.SetGauge("a4s_goals_checked_timestamp_seconds", time.Now().Unix())
	if err != nil {
		// A goal held back by a safeguard is not a failure. Counting
		// it as one would make a working governor indistinguishable
		// from a broken cluster on every dashboard watching this.
		var pacing control.Pacing
		if errors.As(err, &pacing) {
			r.metrics.Count("a4s_reconciliations_paced_total")
			r.outcomes.report(id, slog.LevelInfo, "goal paced by a safeguard",
				slog.String("reason", pacing.Reason),
				slog.Time("until", pacing.Until))
			return
		}
		// Nor is one whose copy is at one of its init steps.
		var step *control.InitStepRunning
		if errors.As(err, &step) {
			r.metrics.Count("a4s_reconciliations_paced_total")
			r.outcomes.report(id, slog.LevelInfo, step.Error())
			return
		}
		// Nor is one that an operator changed in the meantime.
		var changed *control.GoalChanged
		if errors.As(err, &changed) {
			r.outcomes.report(id, slog.LevelInfo, changed.Error())
			return
		}
		r.metrics.Count("a4s_reconcile_failures_total")
		r.outcomes.report(id, slog.LevelWarn, "reconcile failed", slog.Any("error", err))
		return
	}
	if result.leaving {
		r.outcomes.report(id, slog.LevelInfo, "goal removed, nothing of it is left but its volumes")
		return
	}
	// Without the numbers of the whole cluster: goals beside this one change them, and
	// every change would be another line.
	r.outcomes.report(id, slog.LevelInfo, "goal converged")
}

// follow asks a registry for one goal, unless one is being asked.
func (r *reconciler) follow(goals []control.Goal) {
	if r.config.Updates <= 0 || r.asking ||
		!slices.ContainsFunc(goals, func(goal control.Goal) bool { return goal.Update != nil }) {
		return
	}
	r.asking = true
	ended := make(map[string]error, len(r.ended))
	for _, goal := range goals {
		// How an earlier version of the goal ended says nothing about this one, which may
		// not have been rolled out yet.
		if last, known := r.ended[goal.ID]; known && last.goal.Equal(goal) {
			ended[goal.ID] = last.err
		}
	}
	go func() {
		id, change, err := r.instance.FollowImage(ended, r.observer, r.config.Updates)
		r.follows <- followedImage{id, change, err}
	}()
}

func (r *reconciler) answered(followed followedImage) {
	if followed.err != nil {
		r.lookups.report(followed.goal, slog.LevelWarn, "the image of a goal is not updated", slog.Any("error", followed.err))
	} else if followed.goal != "" {
		r.lookups.report(followed.goal, slog.LevelInfo, "the registry of a goal with an update answers")
		r.changed(followed.change, nil)
	}
}

func (r *reconciler) changed(change *server.ImageChange, err error) {
	switch {
	case err != nil:
		r.logger.Warn("change the image of a goal", slog.Any("error", err))
	case change != nil && change.Kind == server.ImageUndone:
		r.logger.Warn(change.String(), slog.String("goal", change.GoalID))
	case change != nil:
		r.logger.Info(change.String(), slog.String("goal", change.GoalID))
	}
}

// recordQueue says how long goals wait for a place, and for how long each of those that
// have one has had it. A stalled deployment shows in the second, and one that keeps
// others waiting in the first as well.
func (r *reconciler) recordQueue(now time.Time) {
	oldest := time.Duration(0)
	for _, since := range r.waiting {
		oldest = max(oldest, now.Sub(since))
	}
	r.metrics.SetGauge("a4s_reconcile_oldest_pending_seconds", int64(oldest.Seconds()))
	since, busy := make(map[string]int64, len(r.running)), make(map[string]int64, lanes)
	busy[repairs.String()], busy[deployments.String()] = 0, 0
	for id, run := range r.running {
		since[id] = int64(now.Sub(run.started).Seconds())
		busy[run.lane.String()]++
	}
	r.metrics.SetGauges("a4s_reconcile_running_seconds", "goal", since)
	r.metrics.SetGauges("a4s_reconcile_busy_workers", "lane", busy)
}
