package control

import (
	"errors"
	"fmt"
	"strings"
	"time"
)

// Repairing a copy that runs and does not serve.
//
// A process that ends is started again by its node. One that hangs is not: it runs, so
// the node is content, and it is not ready, so it gets no requests, and that used to be
// all that ever happened. Somebody had to notice.
//
// What is done instead goes from the harmless to the drastic, one step at a time and
// each after the last one had time to work: the gateway leaves the copy out at once, the
// copy is restarted in place, twice at most, a copy without data of its own is replaced,
// and then nothing more is tried and the goal says what was measured. A restart helps a
// process that got stuck and nothing else, so doing it for ever would only hide the
// fault.
//
// A version that has never served here is another matter. Restarting it is not going to
// make it work, and going back to the one before is what RollbackRequired and the trial
// of an updated image are for.

// Health sets when a4s repairs a replica that runs but does not serve. It restarts the
// replica up to twice, and then replaces one without volumes.
type Health struct {
	// Time that a replica has to become ready after its start, at most `24h`. Default: `3m`,
	// or `10m` for a workload with volumes.
	Startup Duration `json:"startup,omitempty"`
	// Time that a replica may be not ready after it has served, at most `24h`. Default: `1m`,
	// or `10m` for a workload with volumes.
	Unhealthy Duration `json:"unhealthy,omitempty"`
	// Set to `never` to turn off the repair, for example for a workload that takes hours to
	// load its data. Default: replicas are repaired.
	Restart string `json:"restart,omitempty"`
}

// RestartNever is the one value Health.Restart may have.
const RestartNever = "never"

const (
	DefaultStartup   = 3 * time.Minute
	DefaultUnhealthy = time.Minute
	// StatefulPatience is the default for both where a workload keeps data. A database
	// that crashed reads its journal before it answers, and starting it again makes it
	// begin anew.
	StatefulPatience = 10 * time.Minute
	// maxHealthWait bounds both. A copy that is given longer is given up on by nobody.
	maxHealthWait = 24 * time.Hour
	// MaxRestartsInPlace is how often a copy is restarted before it is replaced.
	MaxRestartsInPlace = 2
	// RepairMemory is how long a copy has to serve without interruption before the
	// repairs it took are forgotten.
	RepairMemory = 10 * time.Minute
	// maxFailedRestarts is how often a node may fail to restart a copy before that is
	// not tried any more. Every attempt can end the process that is there.
	maxFailedRestarts = 3
	// confirmEvery is how old a failed measurement may be to act on it.
	confirmEvery = 30 * time.Second
)

func (h *Health) validate() error {
	if h == nil {
		return nil
	}
	for name, value := range map[string]Duration{"startup": h.Startup, "unhealthy": h.Unhealthy} {
		if value < 0 || value.Duration() > maxHealthWait {
			return fmt.Errorf("health %s must be between nothing and %s", name, maxHealthWait)
		}
	}
	if h.Restart != "" && h.Restart != RestartNever {
		return fmt.Errorf("health restart may be %q or left out, not %q", RestartNever, h.Restart)
	}
	return nil
}

// patience returns how long a copy may run without serving.
func (w WorkloadSpec) patience(served bool) time.Duration {
	wait, standard := Duration(0), DefaultStartup
	if served {
		standard = DefaultUnhealthy
	}
	if w.Stateful || len(w.Volumes) > 0 || w.Engine != "" {
		standard = StatefulPatience
	}
	if w.Health != nil {
		if wait = w.Health.Startup; served {
			wait = w.Health.Unhealthy
		}
	}
	if wait <= 0 {
		return standard
	}
	return wait.Duration()
}

// Repair is what was done about a copy that did not serve.
type Repair struct {
	// Version is what the copy ran. Another version starts from nothing.
	Version string `json:"version"`
	// Steps counts restarts, and the replacement after them.
	Steps int       `json:"steps"`
	Last  time.Time `json:"last"`
}

// lastStep is the number of repairs after which nobody tries any more.
func lastStep(allocation *Allocation) int {
	if allocation.Stateful {
		// Replacing it means giving its data up, which is for an operator to decide.
		return MaxRestartsInPlace
	}
	return MaxRestartsInPlace + 1
}

func versionOf(allocation *Allocation) string {
	return strings.TrimSpace(allocation.Image + " " + allocation.Launch + " " + allocation.Digest)
}

// restartOf is the action that restarts a copy in place.
func restartOf(allocation *Allocation) Action {
	return Action{
		ID: "restart-" + allocation.ID, Kind: ActionRestartAllocation, Target: allocation.ID,
		Workload: allocation.Workload, Node: allocation.Node,
	}
}

func repairSteps(world World, allocation *Allocation) int {
	if repair := world.Repairs[allocation.ID]; repair != nil && repair.Version == versionOf(allocation) {
		return repair.Steps
	}
	return 0
}

// recordRepair counts one, and lets the next wait longer.
func recordRepair(world *World, allocation *Allocation, at time.Time) {
	steps := repairSteps(*world, allocation)
	if world.Repairs == nil {
		world.Repairs = make(map[string]*Repair)
	}
	world.Repairs[allocation.ID] = &Repair{Version: versionOf(allocation), Steps: steps + 1, Last: at}
	recordFailure(world, allocation.ID, at)
}

// measuredUnready notes that a copy was found not to serve.
func (a *Allocation) measuredUnready(world *World, evidence Evidence) {
	if process := evidence.Observed["pid"]; process != "" {
		// The node has started it anew, after a crash or because the machine did. This
		// process has served nobody yet, and gets the time that a start may take.
		if a.Process != "" && a.Process != process {
			a.StartedAt, a.Served, a.UnreadySince = evidence.ObservedAt, false, time.Time{}
		}
		a.Process = process
	}
	if a.UnreadySince.IsZero() {
		a.UnreadySince = evidence.ObservedAt
		if !a.ReadySince.IsZero() && evidence.ObservedAt.Sub(a.ReadySince) >= RepairMemory {
			delete(world.Repairs, a.ID)
		}
	}
	a.UnreadySeen = evidence.ObservedAt
	a.Problem = ""
	for _, key := range []string{"reason", "status"} {
		if said := evidence.Observed[key]; said != "" {
			a.Problem = strings.TrimSpace(a.Problem + " " + said)
		}
	}
}

// downSince returns since when a copy has run without serving, and whether that is longer
// than its goal allows.
func downSince(goal Goal, world World, allocation *Allocation) (time.Time, bool) {
	if allocation.Phase != AllocationRunning || !allocation.Slot.IsZero() || allocation.UnreadySince.IsZero() {
		return time.Time{}, false
	}
	since := later(allocation.UnreadySince, allocation.StartedAt)
	if !allocation.Served {
		// The start is what it is measured from, not the first look at it.
		since = later(allocation.StartedAt, allocation.CreatedAt)
	}
	return since, world.Now().Sub(since) >= goal.Workload.patience(allocation.Served)
}

// errUnconfirmed says that the last failed measurement is too old to act on.
var errUnconfirmed = errors.New("nobody has measured it lately")

// confirmRepair reports whether a failed measurement that says nothing new is worth
// recording, because a copy is about to be repaired on the strength of it.
func confirmRepair(goal Goal, world World, allocation *Allocation) bool {
	return allocation.UnreadySince.IsZero() || errors.Is(repairable(goal, world, allocation), errUnconfirmed)
}

// repairable returns why a copy must not be repaired now, or nil. The remediation agent
// proposes from it and the kernel checks it again.
func repairable(goal Goal, world World, allocation *Allocation) error {
	if goal.Workload.Schedule != nil || goal.Workload.Runtime != nil {
		return fmt.Errorf("allocation %q is not a service", allocation.ID)
	}
	if goal.leaving() {
		return fmt.Errorf("allocation %q is being taken away", allocation.ID)
	}
	if goal.Workload.Health != nil && goal.Workload.Health.Restart == RestartNever {
		return fmt.Errorf("goal %q does not want its copies restarted", goal.ID)
	}
	if _, over := downSince(goal, world, allocation); !over {
		return fmt.Errorf("allocation %q has not been without an answer for long enough", allocation.ID)
	}
	node := world.Nodes[allocation.Node]
	if node == nil || !node.Healthy {
		return fmt.Errorf("allocation %q is on a node that cannot be asked", allocation.ID)
	}
	if !current(goal, world, allocation) {
		return fmt.Errorf("allocation %q is to be replaced in any case", allocation.ID)
	}
	giveUp := func(problem string) error {
		return &GaveUp{Allocation: allocation.ID, Steps: repairSteps(world, allocation), Since: allocation.UnreadySince, Problem: problem}
	}
	if known := world.KnownGood[goal.Workload.Name]; known != "" && known != allocation.Image &&
		repairSteps(world, allocation) > 0 {
		if len(goal.Workload.images()) > 1 {
			// There is no way back that a4s could offer, see RollbackTarget.
			return giveUp(strings.TrimSpace("this version has never served here, and its old goal can be submitted again. " + allocation.Problem))
		}
		return fmt.Errorf("the image of allocation %q has never served here, and a restart did not help", allocation.ID)
	}
	if repairSteps(world, allocation) >= lastStep(allocation) {
		return giveUp(allocation.Problem)
	}
	if limits := world.limits; repairSteps(world, allocation) >= MaxRestartsInPlace && limits != nil && limits.Environment == Production {
		// The kernel would refuse to take it away, because it would not let another one in.
		if err := CheckProduction(goal, limits.Workloads); err != nil {
			return giveUp("it would have to be replaced, and the goal is not fit for production: " + strings.ReplaceAll(err.Error(), "\n", "; "))
		}
	}
	if repairSteps(world, allocation) < MaxRestartsInPlace {
		// A node that cannot restart it is a fault that another attempt will not repair,
		// and neither will another copy, which needs the same from it.
		if failed, why := world.retries.failures(goal.ID, restartOf(allocation)); failed >= maxFailedRestarts {
			return giveUp(fmt.Sprintf("its node could not restart it %d times: %s", failed, why))
		}
		if err := world.retries.held(goal.ID, world.Now(), restartOf(allocation)); err != nil {
			return err
		}
	}
	if state := world.Backoff[allocation.ID]; state.Active(world.Now()) {
		return Pacing{
			Reason: fmt.Sprintf("%s does not serve and was repaired %d times", allocation.ID, repairSteps(world, allocation)),
			Until:  state.Until,
		}
	}
	if err := checkNodeServes(world, allocation); err != nil {
		return err
	}
	if world.Now().Sub(allocation.UnreadySeen) >= confirmEvery {
		return fmt.Errorf("repair allocation %q: %w", allocation.ID, errUnconfirmed)
	}
	return nil
}

// checkNodeServes refuses to repair one copy after another on a node where nothing serves
// any more. That is not something several workloads have at once by themselves, and
// restarting them all would turn a network that is down into an outage of its own.
func checkNodeServes(world World, failing *Allocation) error {
	others, serving := make(map[string]bool), false
	for _, allocation := range world.Allocations {
		if allocation.Node != failing.Node || allocation.Workload == failing.Workload ||
			allocation.Phase != AllocationRunning || !allocation.Slot.IsZero() {
			continue
		}
		others[allocation.Workload] = true
		serving = serving || allocation.ReadyAt(world.Now())
	}
	if len(others) > 0 && !serving {
		return fmt.Errorf("nothing on node %q serves, %q among it; that is the node and not the workload",
			failing.Node, failing.ID)
	}
	return nil
}

// GaveUp says that a copy does not serve, that everything that may be done about it was
// done, and what was measured last.
type GaveUp struct {
	Allocation string
	Steps      int
	// Since is when it was first found not to serve.
	Since   time.Time
	Problem string
}

func (e *GaveUp) Error() string {
	why := e.Problem
	if why == "" {
		why = "its probe fails"
	}
	return fmt.Sprintf("allocation %q runs and has not served since %s, after %d repairs: %s",
		e.Allocation, e.Since.UTC().Format(time.RFC3339), e.Steps, why)
}

// Escalated returns what a goal needs a person for: copies that were repaired as often as
// they may be and still do not serve, and those that ended as often. It is empty for a
// goal that can still be helped.
func Escalated(goal Goal, world World) []string {
	effective, _, _ := CompensatedGoal(goal, world)
	var reasons []string
	for _, id := range sortedNames(world.Allocations) {
		allocation := world.Allocations[id]
		if allocation.Workload != goal.Workload.Name || !allocation.Slot.IsZero() {
			continue
		}
		var gaveUp *GaveUp
		if err := repairable(effective, world, allocation); errors.As(err, &gaveUp) {
			reasons = append(reasons, gaveUp.Error())
		}
		if state := world.Backoff[id]; allocation.Phase == AllocationStopped && state != nil && state.Failures >= MaxRemediationAttempts {
			reasons = append(reasons, fmt.Sprintf("allocation %q ended %d times in a row", id, state.Failures))
		}
	}
	if _, failed := RollbackTarget(effective, world); failed {
		reasons = append(reasons, fmt.Sprintf("image %s failed here, and an earlier one served", effective.Workload.Image))
	}
	return reasons
}

// repairCopy proposes the next step for the first copy that needs one, and reports what
// keeps it from being taken.
func repairCopy(goal Goal, world World) ([]Action, string, error) {
	var kept error
	for _, id := range sortedNames(world.Allocations) {
		allocation := world.Allocations[id]
		if allocation.Workload != goal.Workload.Name {
			continue
		}
		since, over := downSince(goal, world, allocation)
		if !over || goal.Workload.Schedule != nil {
			continue
		}
		if err := repairable(goal, world, allocation); err != nil {
			kept = errors.Join(kept, err)
			continue
		}
		// Without how long that is by now: the same thing said again is not recorded again,
		// and a number that grows would make it another.
		reason := fmt.Sprintf("%q runs and has not served since %s", id, since.UTC().Format(time.RFC3339))
		if repairSteps(world, allocation) < MaxRestartsInPlace {
			restart := restartOf(allocation)
			restart.Reason = reason
			return []Action{restart}, reason + "; restart it", nil
		}
		return retire(allocation), reason + " although it was restarted; replace it", nil
	}
	return nil, "", kept
}

func validateRestartAllocation(goal Goal, world World, action Action) error {
	allocation, ok := world.Allocations[action.Target]
	if !ok {
		return fmt.Errorf("allocation %q does not exist", action.Target)
	}
	if action.Workload != allocation.Workload {
		return fmt.Errorf("workload differs from allocation")
	}
	if allocation.ReadyAt(world.Now()) {
		return fmt.Errorf("allocation %q serves", action.Target)
	}
	if repairSteps(world, allocation) >= MaxRestartsInPlace {
		return fmt.Errorf("allocation %q was restarted %d times already", action.Target, MaxRestartsInPlace)
	}
	return repairable(goal, world, allocation)
}

// restarted applies the evidence of a restart: what was known about the copy's readiness
// was about the process before.
func restarted(world *World, allocation *Allocation, at time.Time) {
	recordDisruption(world, allocation, EvidenceAllocationRestarted, at)
	recordRepair(world, allocation, at)
	allocation.Phase, allocation.Ready, allocation.Served = AllocationRunning, false, false
	allocation.ReadySince, allocation.UnreadySince, allocation.UnreadySeen = time.Time{}, time.Time{}, time.Time{}
	allocation.Process = ""
	allocation.StartedAt = at
	allocation.Restarts++
}

// neverServed reports whether an image that is being rolled out has shown that it does
// not work: one of its copies ran for as long as it may take to start, was restarted, and
// has still not served.
func neverServed(goal Goal, world World, allocation *Allocation) bool {
	_, over := downSince(goal, world, allocation)
	return over && !allocation.Served && repairSteps(world, allocation) > 0
}

// cloneRepairs copies the record of repairs.
func cloneRepairs(repairs map[string]*Repair) map[string]*Repair {
	if repairs == nil {
		return nil
	}
	clone := make(map[string]*Repair, len(repairs))
	for id, repair := range repairs {
		copied := *repair
		clone[id] = &copied
	}
	return clone
}
