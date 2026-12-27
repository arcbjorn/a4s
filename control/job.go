package control

import (
	"fmt"
	"slices"
	"strconv"
	"time"
)

// Jobs: workloads that run when they are due and are done when they exit.
//
// Everything about a service is judged by whether it is serving now. A job is
// judged by its latest run, so the world remembers one run per scheduled
// workload: which scheduled time it is for, which copies succeeded, and how
// often one failed. All of it comes from evidence, so a restarted control plane
// neither repeats a run nor forgets that one failed.
//
// A copy of a job is named like a replica and lives by other rules. Its exit is
// its result, its node never starts it a second time, and it is removed as soon
// as it has ended. What it wrote stays in its log.

// JobTerms are the conditions one run was started under. They are fixed when it
// starts: a goal that changes later applies to the next run, and cannot turn a
// finished one into one that is missing something.
type JobTerms struct {
	// Slot is the scheduled time this run is for, which can be earlier than the
	// moment it started.
	Slot        time.Time `json:"slot"`
	Completions int       `json:"completions"`
	Retries     int       `json:"retries,omitempty"`
	Deadline    Duration  `json:"deadline"`
}

// Equal compares terms, and the slots as moments rather than as they are written.
func (t JobTerms) Equal(other JobTerms) bool {
	return t.Slot.Equal(other.Slot) && t.Completions == other.Completions &&
		t.Retries == other.Retries && t.Deadline == other.Deadline
}

// terms are the conditions a run for the given slot starts under.
func (s *Schedule) terms(slot time.Time) JobTerms {
	return JobTerms{
		Slot: slot, Completions: s.RequiredCompletions(), Retries: s.Retries,
		Deadline: Duration(s.RunDeadline()),
	}
}

// JobRun is the latest run of a scheduled workload.
type JobRun struct {
	JobTerms
	StartedAt time.Time `json:"started_at"`
	// Image is what the run's newest copy runs. It is kept from being reclaimed
	// between runs, when no copy refers to it.
	Image string `json:"image,omitempty"`
	// Succeeded lists the replica indexes that exited successfully. Each index
	// has to succeed once.
	Succeeded []int `json:"succeeded,omitempty"`
	// Failed counts the copies that ended without success.
	Failed int `json:"failed,omitempty"`
	// Problem is how the last of them ended.
	Problem string `json:"problem,omitempty"`
	// LastExit is when a copy last ended, successfully or not.
	LastExit time.Time `json:"last_exit,omitzero"`
	// Completed is when a run last succeeded, this one or one before it. It is what
	// tells a job that failed tonight from one that has not worked for a week.
	Completed time.Time `json:"completed,omitzero"`
	// CompletedSlot is the slot of that run. Jobs that follow this one run for it.
	CompletedSlot time.Time `json:"completed_slot,omitzero"`
}

// GenerationVariable is the environment variable every copy of a job finds its generation
// in, for what it writes and what it looks for.
const GenerationVariable = "A4S_JOB_GENERATION"

// Generation names the run. Every job of a chain has the same one, which is the scheduled
// time of the first: a file that carries it in its name cannot be taken for the one from
// the day before.
func (t JobTerms) Generation() string {
	if t.Slot.IsZero() {
		return ""
	}
	return t.Slot.UTC().Format("20060102T150405Z")
}

// Done reports whether every copy the run needs has succeeded.
func (r *JobRun) Done() bool { return r != nil && len(r.Succeeded) >= r.Completions }

// expiresAt is when the run has taken as long as it may.
func (r *JobRun) expiresAt() time.Time { return r.StartedAt.Add(r.Deadline.Duration()) }

// Failure describes why the run failed, and is empty while it is active and
// after it succeeded.
func (r *JobRun) Failure(now time.Time) string {
	switch {
	case r == nil || r.Done():
		return ""
	case r.Failed > r.Retries:
		return fmt.Sprintf("%s; %d of %d attempts failed", r.Problem, r.Failed, r.Completions+r.Retries)
	case !now.Before(r.expiresAt()):
		return fmt.Sprintf("it did not finish within %s", r.Deadline.Duration())
	}
	return ""
}

// Active reports whether the run may still start copies and wait for them.
func (r *JobRun) Active(now time.Time) bool {
	return r != nil && !r.Done() && r.Failure(now) == ""
}

// endedAt is when a run that is no longer active came to its end.
func (r *JobRun) endedAt() time.Time {
	if r.Done() || r.Failed > r.Retries {
		return r.LastExit
	}
	return r.expiresAt()
}

// JobFailed reports that the latest run of a job failed. Nothing repeats it: the
// goal stays unmet until the next scheduled run succeeds.
type JobFailed struct {
	Workload string
	Slot     time.Time
	Reason   string
}

func (e *JobFailed) Error() string {
	return fmt.Sprintf("the run of job %q due at %s failed: %s",
		e.Workload, e.Slot.UTC().Format(time.RFC3339), e.Reason)
}

// failedRun returns the failure of a scheduled goal's latest run, or nil.
//
// Once the next run is due the failure is history. If that one does not start,
// what keeps it from starting is what there is to know.
func failedRun(goal Goal, world World) *JobFailed {
	run := world.Jobs[goal.Workload.Name]
	if goal.Workload.Schedule == nil || run.Failure(world.Now()) == "" {
		return nil
	}
	if _, due := dueSlot(goal, world); due {
		return nil
	}
	return &JobFailed{Workload: goal.Workload.Name, Slot: run.Slot, Reason: run.Failure(world.Now())}
}

// AcceptedAfter returns the goal as accepted at the given moment, in place of the
// version before it, if one was standing.
//
// A schedule that stays the same goes on from when it was first accepted. A goal
// is updated for all kinds of reasons, and none of them should make a run that
// was missed look as though it had never been due.
func (g Goal) AcceptedAfter(previous *Goal, at time.Time) Goal {
	g.AcceptedAt = at.UTC()
	if previous != nil && previous.Workload.Name == g.Workload.Name && sameJob(*previous, g) {
		g.AcceptedAt = previous.AcceptedAt
		return g
	}
	if previous != nil && previous.Workload.Name == g.Workload.Name &&
		previous.Workload.Schedule != nil && g.Workload.Schedule != nil &&
		previous.Workload.Schedule.Cron == g.Workload.Schedule.Cron &&
		previous.Workload.Schedule.After == g.Workload.Schedule.After &&
		previous.Workload.Schedule.Once == g.Workload.Schedule.Once &&
		(!g.Workload.Schedule.Once || sameWork(previous.Workload, g.Workload)) {
		g.AcceptedAt = previous.AcceptedAt
	}
	return g
}

// Apart returns a goal that was just accepted, so that its run can be told from that of the version
// before it, whether that one still stands or was withdrawn. Runs are told apart by the second in which
// their goal was accepted, and a short job is over within less. The next version counts from the next
// second then. Otherwise it would look as if it had run already.
func (g Goal) Apart(last *Goal) Goal {
	if last == nil || g.Workload.Schedule == nil || !g.Workload.Schedule.Once || last.Workload.Schedule == nil || g.AcceptedAt.Equal(last.AcceptedAt) {
		return g
	}
	if before := last.AcceptedAt.Truncate(time.Second); !g.AcceptedAt.Truncate(time.Second).After(before) {
		g.AcceptedAt = before.Add(time.Second)
	}
	return g
}

// sameJob reports whether two versions follow one Job of a Kubernetes API. That runs once, whatever changes
// about it while its first copy is being made: another Job has another revision.
func sameJob(a, b Goal) bool {
	once := func(goal Goal) bool {
		return goal.Kubernetes != nil && goal.Kubernetes.Live && goal.Workload.Schedule != nil && goal.Workload.Schedule.Once
	}
	return once(a) && once(b) && a.Workload.Revision != "" && a.Workload.Revision == b.Workload.Revision
}

// sameWork reports whether a job that runs once would do the same again. How often it is
// tried and who may talk to it is not part of that, nor is anything else that changes while a
// copy runs.
func sameWork(a, b WorkloadSpec) bool {
	return Goal{Workload: a.lasting()}.Equal(Goal{Workload: b.lasting()})
}

func (w WorkloadSpec) lasting() WorkloadSpec {
	w.Schedule, w.Policy, w.Names = nil, nil, nil
	w.Containers, w.Init = slices.Clone(w.Containers), slices.Clone(w.Init)
	for i := range w.Containers {
		w.Containers[i].Env = settled(w.Containers[i].Env)
	}
	for i := range w.Init {
		w.Init[i].Env = settled(w.Init[i].Env)
	}
	return w
}

// StandingGoal returns the version of a goal that history says is being driven,
// or nil if none is.
func StandingGoal(events []Event, id string) *Goal {
	standing, _ := LatestGoal(events, id)
	return standing
}

// LatestGoal returns the same, and the last version there ever was, which is another one
// once the goal was withdrawn. The next version goes on counting from that.
func LatestGoal(events []Event, id string) (standing, last *Goal) {
	for _, event := range events {
		if event.GoalID != id {
			continue
		}
		switch {
		case event.Type == EventGoalWithdrawn:
			standing = nil
		case event.Type == EventGoalSubmitted && event.Goal != nil:
			goal := event.Accepted(standing, last)
			standing, last = &goal, &goal
		}
	}
	return standing, last
}

// dueSlot returns the scheduled time a run has to start for now, if there is one.
//
// A time that passed while nobody was looking is caught up, and only the latest
// of several: a nightly export missed three times is one export behind, not
// three. What does not count is anything from before the schedule was accepted,
// or a time at which an earlier run was still going, which "forbid" says to skip.
func dueSlot(goal Goal, world World) (time.Time, bool) {
	schedule, now := goal.Workload.Schedule, world.Now()
	if schedule == nil {
		return time.Time{}, false
	}
	if schedule.After != "" {
		return followedSlot(goal, world)
	}
	if schedule.Once {
		return onlySlot(goal, world)
	}
	cron, err := ParseCron(schedule.Cron)
	if err != nil {
		return time.Time{}, false
	}
	run := world.Jobs[goal.Workload.Name]
	earliest := goal.AcceptedAt.Truncate(time.Minute)
	if run == nil && goal.AcceptedAt.IsZero() {
		// Nothing says since when this schedule applies, so nothing can have been
		// missed. Only the present minute counts.
		earliest = now.Truncate(time.Minute)
	}
	if run != nil {
		// One run per slot, whatever became of it.
		earliest = later(earliest, run.Slot.Add(time.Minute))
		if schedule.ConcurrencyPolicyOrDefault() != ConcurrencyReplace {
			if run.Active(now) {
				return time.Time{}, false
			}
			earliest = later(earliest, run.endedAt().Add(time.Nanosecond))
		}
	}
	return cron.Latest(now, earliest)
}

// onlySlot is dueSlot for a job that runs once: the moment its workload was accepted, until
// there is a run for it. Whatever became of that one, there is no other.
func onlySlot(goal Goal, world World) (time.Time, bool) {
	slot := goal.AcceptedAt.UTC().Truncate(time.Second)
	run := world.Jobs[goal.Workload.Name]
	switch {
	case goal.AcceptedAt.IsZero():
		// Nothing says since when it is there, as in a simulation.
		return world.Now().UTC().Truncate(time.Second), run == nil
	case run == nil:
		return slot, true
	case run.Active(world.Now()) && goal.Workload.Schedule.ConcurrencyPolicyOrDefault() != ConcurrencyReplace:
		return time.Time{}, false
	}
	return slot, slot.After(run.Slot)
}

// followedSlot is dueSlot for a job that follows another one: the slot of the latest run
// of that one that succeeded, if this one has not worked on it yet.
//
// Runs that succeeded while this one was busy are skipped but for the last. A run that
// failed over there makes nothing due here, so what this job has reported goes on being
// about the generation it was about, and gets older.
func followedSlot(goal Goal, world World) (time.Time, bool) {
	first := world.Jobs[goal.Workload.Schedule.After]
	if first == nil || first.CompletedSlot.IsZero() || first.Completed.Before(goal.AcceptedAt) {
		return time.Time{}, false
	}
	run := world.Jobs[goal.Workload.Name]
	if run != nil {
		if !first.CompletedSlot.After(run.Slot) {
			return time.Time{}, false
		}
		if run.Active(world.Now()) && goal.Workload.Schedule.ConcurrencyPolicyOrDefault() != ConcurrencyReplace {
			return time.Time{}, false
		}
	}
	return first.CompletedSlot, true
}

// nextRun returns the scheduled time after the present run, or after now. A job that
// follows another one has none.
func nextRun(goal Goal, world World) (time.Time, bool) {
	if goal.Workload.Schedule == nil {
		return time.Time{}, false
	}
	cron, err := ParseCron(goal.Workload.Schedule.Cron)
	if err != nil {
		return time.Time{}, false
	}
	return cron.Next(world.Now())
}

func later(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}

// missingCopies returns the run a scheduled goal has to work on now and the
// replica indexes that have to be created for it.
//
// The placement agent proposes from it and the kernel checks against it, so
// neither can start a job that is not due.
func missingCopies(goal Goal, world World) (JobTerms, []int) {
	name := goal.Workload.Name
	var terms JobTerms
	var succeeded []int
	if slot, due := dueSlot(goal, world); due {
		terms = goal.Workload.Schedule.terms(slot)
	} else if run := world.Jobs[name]; run.Active(world.Now()) {
		terms, succeeded = run.JobTerms, run.Succeeded
	}
	var missing []int
	for index := range terms.Completions {
		if world.Allocations[AllocationID(name, index)] == nil && !slices.Contains(succeeded, index) {
			missing = append(missing, index)
		}
	}
	return terms, missing
}

// currentCopy reports why a copy does not belong to a run that is going on now,
// or nil if it does.
func currentCopy(goal Goal, world World, allocation *Allocation) error {
	run := world.Jobs[goal.Workload.Name]
	switch slot, due := dueSlot(goal, world); {
	case allocation.Slot.IsZero() || run == nil:
		return fmt.Errorf("allocation %q was not created for a run", allocation.ID)
	case !allocation.Slot.Equal(run.Slot):
		return fmt.Errorf("allocation %q belongs to the run due at %s, and the latest is the one due at %s",
			allocation.ID, allocation.Slot.Format(time.RFC3339), run.Slot.Format(time.RFC3339))
	case !run.Active(world.Now()):
		return fmt.Errorf("the run allocation %q belongs to is over", allocation.ID)
	case due:
		return fmt.Errorf("the run due at %s replaces the one allocation %q belongs to",
			slot.Format(time.RFC3339), allocation.ID)
	}
	return nil
}

// endedCopies returns the copies of a scheduled goal that are of no more use:
// those that exited, those of a run that is over or replaced, those that nobody is
// known to have started before the goal changed, and those from when it was a service.
//
// One that is running for the current run is never among them, whatever has
// changed about the goal since. Half a job is worth nothing.
func endedCopies(goal Goal, world World) []*Allocation {
	var ended []*Allocation
	for _, id := range sortedNames(world.Allocations) {
		allocation := world.Allocations[id]
		// What an unreachable node holds cannot be removed through it.
		node := world.Nodes[allocation.Node]
		if allocation.Workload != goal.Workload.Name || node == nil || !node.Healthy {
			continue
		}
		unstarted := allocation.Phase == AllocationCreated &&
			!(allocation.runs(goal.Workload) && nodeAllowed(goal.Constraints, *node))
		if allocation.Phase == AllocationStopped || unstarted || currentCopy(goal, world, allocation) != nil {
			ended = append(ended, allocation)
		}
	}
	return ended
}

// jobSettled reports whether a scheduled goal asks for nothing at the moment.
//
// That includes a run that is going on: it is as it should be until it ends or
// takes too long. A run that failed is not, until a later one succeeds.
func jobSettled(goal Goal, world World) bool {
	if _, missing := missingCopies(goal, world); len(missing) > 0 {
		return false
	}
	if _, due := dueSlot(goal, world); due || failedRun(goal, world) != nil || len(endedCopies(goal, world)) > 0 {
		return false
	}
	for _, allocation := range world.Allocations {
		if allocation.Workload == goal.Workload.Name && allocation.Phase == AllocationCreated {
			return false
		}
	}
	return true
}

// repeatable reports whether another copy would be started if this one were lost.
func repeatable(world World, allocation *Allocation) bool {
	run := world.Jobs[allocation.Workload]
	return run.Active(world.Now()) && allocation.Slot.Equal(run.Slot) &&
		allocation.Phase != AllocationStopped && run.Failed < run.Retries
}

// checkJobCreate holds a create action to the run that is due.
func checkJobCreate(goal Goal, world World, action Action) error {
	if goal.Workload.Schedule == nil {
		if action.Job != nil {
			return fmt.Errorf("workload %q has no schedule and cannot be started as a job", goal.Workload.Name)
		}
		return nil
	}
	if action.Job == nil {
		return fmt.Errorf("workload %q is scheduled, and the action does not say for which run", goal.Workload.Name)
	}
	terms, missing := missingCopies(goal, world)
	if len(missing) == 0 {
		return fmt.Errorf("no copy of job %q is due", goal.Workload.Name)
	}
	if !terms.Equal(*action.Job) {
		return fmt.Errorf("the action is for the run due at %s, and the one to start is due at %s",
			action.Job.Slot.Format(time.RFC3339), terms.Slot.Format(time.RFC3339))
	}
	if !slices.Contains(missing, action.Replica) {
		return fmt.Errorf("the run due at %s does not need replica %d", terms.Slot.Format(time.RFC3339), action.Replica)
	}
	return nil
}

// checkJobStop refuses to end a copy whose run still needs it. Stopping a job
// halfway loses the whole run, so no other reason is good enough: not a changed
// goal, and not a node being drained, which can wait until the job is done.
func checkJobStop(goal Goal, world World, allocation *Allocation) error {
	if goal.Workload.Schedule == nil || allocation.Slot.IsZero() || currentCopy(goal, world, allocation) != nil {
		return nil
	}
	return fmt.Errorf("allocation %q is still working on the run due at %s", allocation.ID, allocation.Slot.Format(time.RFC3339))
}

// observeJobTerms adds the terms of a create action to the evidence that answers
// it, which is what the run is judged by from then on.
func observeJobTerms(observed map[string]string, terms *JobTerms) {
	if terms == nil {
		return
	}
	observed["slot"] = terms.Slot.UTC().Format(time.RFC3339)
	observed["completions"] = strconv.Itoa(terms.Completions)
	observed["retries"] = strconv.Itoa(terms.Retries)
	observed["deadline"] = terms.Deadline.Duration().String()
}

// observedJobTerms reads them back. A copy of a service has none.
func observedJobTerms(evidence Evidence) (JobTerms, error) {
	if evidence.Observed["slot"] == "" {
		return JobTerms{}, nil
	}
	slot, err := time.Parse(time.RFC3339, evidence.Observed["slot"])
	if err != nil {
		return JobTerms{}, fmt.Errorf("evidence %q: slot: %w", evidence.Kind, err)
	}
	deadline, err := time.ParseDuration(evidence.Observed["deadline"])
	if err != nil {
		return JobTerms{}, fmt.Errorf("evidence %q: deadline: %w", evidence.Kind, err)
	}
	terms := JobTerms{
		Slot: slot.UTC(), Completions: observedInt(evidence, "completions"),
		Retries: observedInt(evidence, "retries"), Deadline: Duration(deadline),
	}
	if terms.Completions < 1 || deadline <= 0 {
		return JobTerms{}, fmt.Errorf("evidence %q must observe positive completions and a deadline", evidence.Kind)
	}
	return terms, nil
}

// copyCreated records that a copy was created for a run, beginning the run if it
// is the first one.
func copyCreated(world *World, allocation *Allocation, terms JobTerms, at time.Time) {
	run := world.Jobs[allocation.Workload]
	if run == nil || terms.Slot.After(run.Slot) {
		started := &JobRun{JobTerms: terms, StartedAt: at}
		if run != nil {
			started.Completed, started.CompletedSlot = run.Completed, run.CompletedSlot
		}
		run = started
		if world.Jobs == nil {
			world.Jobs = make(map[string]*JobRun)
		}
		world.Jobs[allocation.Workload] = run
	}
	allocation.Slot, run.Image = terms.Slot, allocation.Image
	// The delay between attempts belongs to one run. What failed last night
	// should not slow down tonight.
	if state := world.Backoff[allocation.ID]; state != nil && !state.LastFailure.After(run.StartedAt) {
		clearBackoff(world, allocation.ID)
	}
}

// copyEnded counts a copy that ended by itself, or with its node, towards its run.
// An empty problem means that it succeeded.
func copyEnded(world *World, allocation *Allocation, problem string, at time.Time) {
	run := world.Jobs[allocation.Workload]
	if run == nil || !allocation.Slot.Equal(run.Slot) {
		return
	}
	run.LastExit = later(run.LastExit, at)
	switch {
	case problem != "":
		run.Failed++
		run.Problem = problem
	case !slices.Contains(run.Succeeded, allocation.Replica):
		run.Succeeded = append(run.Succeeded, allocation.Replica)
		if run.Done() {
			run.Completed, run.CompletedSlot = run.LastExit, run.Slot
		}
	}
}

// projectJob records what a node measured about a copy of a job. While the copy
// runs there is nothing to keep, because the start was recorded already.
func projectJob(world *World, allocation *Allocation, evidence Evidence) error {
	if allocation.Slot.IsZero() {
		return fmt.Errorf("allocation %q is not a copy of a job", allocation.ID)
	}
	if evidence.Observed["finished"] != "true" || allocation.Phase == AllocationStopped {
		return nil
	}
	ended := evidence.ObservedAt
	if at, err := time.Parse(time.RFC3339Nano, evidence.Observed["finished_at"]); err == nil && at.Before(ended) {
		ended = at.UTC()
	}
	// Only an exit code of zero is a success. An exit nobody knows the code of,
	// because the node was restarted in the meantime, is not.
	problem := ""
	if evidence.Observed["exit_code"] != "0" {
		if problem = evidence.Observed["reason"]; problem == "" {
			problem = fmt.Sprintf("allocation %q exited with code %s", allocation.ID, evidence.Observed["exit_code"])
		}
	}
	allocation.Phase = AllocationStopped
	allocation.ExitCode = observedInt(evidence, "exit_code")
	copyEnded(world, allocation, problem, ended)
	if problem == "" {
		clearBackoff(world, allocation.ID)
	} else {
		recordFailure(world, allocation.ID, evidence.ObservedAt)
	}
	return nil
}
