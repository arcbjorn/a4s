package control

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Steps that run before a workload starts.
//
// A step can be a migration, and running one twice can destroy what it migrates. The node
// that runs it can lose its power, and the server that asked for it can lose the answer.
// So that a step runs again is never the consequence of something having been forgotten:
//
// The server writes down that an attempt is about to be made before it tells the node.
// While it is not known how that attempt ended, the kernel allows no other one, neither
// for this copy nor for another of the same workload, and does not let the copy be taken
// away. The node keeps a journal of its own and starts each attempt at most once. Where
// both cannot say what happened, a person has to, with an approval that names the attempt.
//
// Starting a step and looking at it are separate, like for a job, because a node does one
// thing at a time and a migration can take an hour.

// ScopeInitStep is the approval that settles an attempt whose end is not known, or that
// failed and may not simply be repeated.
const ScopeInitStep = "resolve-init-step"

// What an operator can decide about an attempt.
const (
	DecisionSucceeded = "succeeded"
	DecisionRetry     = "retry"
)

// InitPhase is what is known about an attempt.
type InitPhase string

const (
	// InitIntended means that the node was told to run it, or was about to be.
	InitIntended  InitPhase = "intended"
	InitSucceeded InitPhase = "succeeded"
	InitFailed    InitPhase = "failed"
	// InitUnknown means that it was started and that nothing is left to tell the end by.
	InitUnknown InitPhase = "unknown"
	// InitWaiting means that it was written down and that the node never started it. The
	// same attempt can still be made.
	InitWaiting InitPhase = "waiting"
	// InitRunning is what a node answers while the step runs. The world never holds it:
	// for the control plane that is the same as intended.
	InitRunning InitPhase = "running"
)

// InitRun is the last attempt at one step for one copy.
type InitRun struct {
	Attempt int       `json:"attempt"`
	Phase   InitPhase `json:"phase"`
	// Again says that the step does no harm when it runs again. It is kept here because
	// the goal may have changed since.
	Again bool `json:"again,omitempty"`
	// Steps is the version of the steps that this one is done for once and for all. It is
	// empty for a step that every copy repeats.
	Steps string `json:"steps,omitempty"`
	// Retry says that an operator allowed another attempt after this one.
	Retry     bool      `json:"retry,omitempty"`
	ExitCode  int       `json:"exit_code,omitempty"`
	Reason    string    `json:"reason,omitempty"`
	StartedAt time.Time `json:"started_at,omitzero"`
}

// open reports whether another attempt, or the end of the copy, would be made without
// knowing what this one did.
func (r *InitRun) open() bool {
	return r != nil && (r.Phase == InitIntended || r.Phase == InitUnknown && !r.Again)
}

// InitProgress is what is known about the steps that are done once for one version of the
// steps, whichever copy did them.
type InitProgress struct {
	Digest string `json:"digest"`
	// Steps are the ones that are done.
	Steps []string `json:"steps,omitempty"`
	// Asking are attempts that did not end well at steps that must not simply run again.
	// They count for the next copy too: otherwise any change of the goal, which replaces
	// the copy, would run the step again without anybody having been asked.
	Asking []InitQuestion `json:"asking,omitempty"`
}

// InitQuestion is an attempt that an operator has to decide about.
type InitQuestion struct {
	Allocation string `json:"allocation"`
	UID        string `json:"uid"`
	Step       string `json:"step"`
	Attempt    int    `json:"attempt"`
	What       string `json:"what"`
}

// maxInitVersions is for how many versions of its steps a workload is remembered. Going back
// to one of them must not migrate again.
const maxInitVersions = 32

// progress returns what is known for one version of the steps of a workload, or nil.
func (w World) progress(workload, digest string) *InitProgress {
	for _, known := range w.InitDone[workload] {
		if known.Digest == digest {
			return known
		}
	}
	return nil
}

// remembered returns the same to write to. A version that is new comes last, and the oldest
// one is forgotten for it once there are many.
func (w *World) remembered(workload, digest string) *InitProgress {
	if known := w.progress(workload, digest); known != nil {
		return known
	}
	if w.InitDone == nil {
		w.InitDone = make(map[string][]*InitProgress)
	}
	made := &InitProgress{Digest: digest}
	versions := append(w.InitDone[workload], made)
	w.InitDone[workload] = versions[max(0, len(versions)-maxInitVersions):]
	return made
}

// answered takes a question back.
func (p *InitProgress) answered(step string) {
	p.Asking = slices.DeleteFunc(p.Asking, func(q InitQuestion) bool { return q.Step == step })
}

// InitAttempt names an attempt in an action or a probe. Again and Steps are as in InitRun,
// and written down with the intent.
type InitAttempt struct {
	Step    string `json:"step"`
	Attempt int    `json:"attempt"`
	Again   bool   `json:"again,omitempty"`
	Steps   string `json:"steps,omitempty"`
}

// attemptAt describes one attempt at a step of a workload.
func (g ContainerGroup) attemptAt(step InitStep, attempt int) *InitAttempt {
	made := &InitAttempt{Step: step.Name, Attempt: attempt, Again: step.mayRunAgain()}
	if step.perChange() {
		made.Steps = g.initDigest()
	}
	return made
}

// InitSubject is how an approval names an attempt.
func InitSubject(uid, step string, attempt int) string {
	return fmt.Sprintf("%s/%s/%d", uid, step, attempt)
}

// InitStepRunning reports that a goal waits for a step that runs.
type InitStepRunning struct {
	Allocation string
	Step       string
	Attempt    int
}

func (e *InitStepRunning) Error() string {
	return fmt.Sprintf("init step %q of %q is running, attempt %d", e.Step, e.Allocation, e.Attempt)
}

// InitStepUnresolved reports a step that nobody but a person can go on from.
type InitStepUnresolved struct {
	Allocation string
	Step       string
	Attempt    int
	UID        string
	What       string
}

func (e *InitStepUnresolved) Error() string {
	return fmt.Sprintf("init step %q of %q %s; find out what it did, then approve %s for %q with the decision %s or %s",
		e.Step, e.Allocation, e.What, ScopeInitStep, InitSubject(e.UID, e.Step, e.Attempt), DecisionSucceeded, DecisionRetry)
}

// validateDecision checks that a grant decides something exactly where there is something
// to decide.
func validateDecision(grant ApprovalGrant) error {
	if grant.Scope != ScopeInitStep {
		if grant.Decision != "" {
			return fmt.Errorf("approval scope %q takes no decision", grant.Scope)
		}
		return nil
	}
	if parts := strings.Split(grant.Subject, "/"); len(parts) != 3 || slices.Contains(parts, "") {
		return fmt.Errorf("%s must name the attempt it is about, as copy/step/attempt", ScopeInitStep)
	}
	if grant.Decision != DecisionSucceeded && grant.Decision != DecisionRetry {
		return fmt.Errorf("%s needs the decision %s or %s", ScopeInitStep, DecisionSucceeded, DecisionRetry)
	}
	return nil
}

// stepDone reports whether a step needs no attempt for this copy any more.
func stepDone(goal Goal, world World, allocation *Allocation, step InitStep) bool {
	if run := allocation.Init[step.Name]; run != nil && run.Phase == InitSucceeded {
		return true
	}
	if !step.perChange() {
		return false
	}
	done := world.progress(goal.Workload.Name, goal.Workload.initDigest())
	return done != nil && slices.Contains(done.Steps, step.Name)
}

// pendingStep returns the first step of a copy that is not done, or false once they all are.
func pendingStep(goal Goal, world World, allocation *Allocation) (InitStep, bool) {
	for _, step := range goal.Workload.Init {
		if !stepDone(goal, world, allocation, step) {
			return step, true
		}
	}
	return InitStep{}, false
}

// mayAttempt reports why a step may not be tried now, or which attempt it would be.
func mayAttempt(goal Goal, world World, allocation *Allocation, step InitStep) (int, error) {
	// Whichever copy it was made for, an attempt nobody knows the end of comes first.
	if err := openElsewhere(goal, world, allocation, step); err != nil {
		return 0, err
	}
	run := allocation.Init[step.Name]
	if step.perChange() {
		if known := world.progress(goal.Workload.Name, goal.Workload.initDigest()); known != nil {
			for _, q := range known.Asking {
				if q.Step == step.Name {
					return 0, &InitStepUnresolved{Allocation: q.Allocation, Step: q.Step, Attempt: q.Attempt, UID: q.UID, What: q.What}
				}
			}
		}
	}
	if run == nil {
		return 1, nil
	}
	unresolved := &InitStepUnresolved{
		Allocation: allocation.ID, Step: step.Name, Attempt: run.Attempt, UID: allocation.UID,
	}
	switch run.Phase {
	case InitIntended:
		return 0, &InitStepRunning{Allocation: allocation.ID, Step: step.Name, Attempt: run.Attempt}
	case InitWaiting:
		return run.Attempt, nil
	case InitUnknown:
		unresolved.What = "was cut short, and it is not known what it did"
	default:
		unresolved.What = "failed: " + run.outcome()
	}
	if run.Retry || step.mayRunAgain() && run.Attempt < step.attempts() {
		return run.Attempt + 1, nil
	}
	return 0, unresolved
}

func (r InitRun) outcome() string {
	if r.Reason != "" {
		return r.Reason
	}
	return fmt.Sprintf("exit code %d", r.ExitCode)
}

// openElsewhere finds an attempt at the same step for another copy of the workload that
// may still be going on, one on a lost node included.
//
// Copies that are meant to run side by side each do a step of their own, and those do not
// wait for each other. A step that has to be alone is one that is done once for a change.
func openElsewhere(goal Goal, world World, allocation *Allocation, step InitStep) error {
	if !step.perChange() && goal.Workload.Replicas > 1 {
		return nil
	}
	for _, held := range []map[string]*Allocation{world.Allocations, world.Abandoned} {
		for _, key := range sortedNames(held) {
			other := held[key]
			if other == allocation || other.Workload != goal.Workload.Name {
				continue
			}
			run := other.Init[step.Name]
			if !run.open() {
				continue
			}
			if _, counts := world.Allocations[key]; counts && run.Phase == InitIntended {
				// Its node is asked about it, so this ends by itself.
				return &InitStepRunning{Allocation: other.ID, Step: step.Name, Attempt: run.Attempt}
			}
			return &InitStepUnresolved{
				Allocation: other.ID, Step: step.Name, Attempt: run.Attempt, UID: other.UID,
				What: fmt.Sprintf("may still be running on node %q", other.Node),
			}
		}
	}
	return nil
}

// nextInit plans what comes before the start of a copy that has everything else, or
// nothing if no step is left. A copy that is only being created is given as an empty one.
func nextInit(goal Goal, world World, allocationID, node string, held *Allocation, after []string) ([]Action, error) {
	step, pending := pendingStep(goal, world, held)
	if !pending {
		return nil, nil
	}
	action := Action{
		Target: allocationID, Workload: goal.Workload.Name, Node: node, DependsOn: slices.Clone(after),
	}
	run := held.Init[step.Name]
	attempt, err := mayAttempt(goal, world, held, step)
	if err != nil {
		return nil, err
	}
	begin, start := action, action
	start.ID, start.Kind = fmt.Sprintf("run-%s-%d-%s", step.Name, attempt, allocationID), ActionStartInit
	start.Init = goal.Workload.attemptAt(step, attempt)
	if run != nil && run.Attempt == attempt {
		// Written down already, and the node says that it never started.
		return []Action{start}, nil
	}
	begin.ID, begin.Kind = fmt.Sprintf("begin-%s-%d-%s", step.Name, attempt, allocationID), ActionBeginInit
	begin.Init = goal.Workload.attemptAt(step, attempt)
	start.DependsOn = append(slices.Clone(after), begin.ID)
	return []Action{begin, start}, nil
}

// initObstacle reports what a goal waits for because of its steps, once nothing else can
// be done for it.
func initObstacle(goal Goal, world World) error {
	made := false
	for _, id := range sortedNames(world.Allocations) {
		allocation := world.Allocations[id]
		if allocation.Workload != goal.Workload.Name {
			continue
		}
		for _, name := range sortedNames(allocation.Init) {
			if run := allocation.Init[name]; run.Phase == InitIntended {
				return &InitStepRunning{Allocation: id, Step: name, Attempt: run.Attempt}
			} else if run.open() {
				return &InitStepUnresolved{Allocation: id, Step: name, Attempt: run.Attempt, UID: allocation.UID,
					What: "was cut short, and it is not known what it did"}
			}
		}
		if !allocation.runs(goal.Workload) {
			continue
		}
		made = true
		if allocation.Phase != AllocationCreated {
			continue
		}
		if step, pending := pendingStep(goal, world, allocation); pending {
			if _, err := mayAttempt(goal, world, allocation, step); err != nil {
				return err
			}
		}
	}
	if made || goal.leaving() {
		return nil
	}
	// There is no copy, and an open question about a step is why none is made.
	none := &Allocation{}
	if step, pending := pendingStep(goal, world, none); pending {
		_, err := mayAttempt(goal, world, none, step)
		return err
	}
	return nil
}

// checkInitSettled refuses to stop or to delete a copy while it is not known how one of
// its steps ends. The next copy would run that step again.
func checkInitSettled(allocation *Allocation) error {
	for _, name := range sortedNames(allocation.Init) {
		run := allocation.Init[name]
		if !run.open() {
			continue
		}
		if run.Phase == InitIntended {
			return &InitStepRunning{Allocation: allocation.ID, Step: name, Attempt: run.Attempt}
		}
		return &InitStepUnresolved{Allocation: allocation.ID, Step: name, Attempt: run.Attempt, UID: allocation.UID,
			What: "was cut short, and it is not known what it did"}
	}
	return nil
}

// declaredStep checks what every action about a step has in common.
func declaredStep(goal Goal, world World, action Action) (*Allocation, InitStep, error) {
	if action.Init == nil {
		return nil, InitStep{}, fmt.Errorf("%s requires an init step", action.Kind)
	}
	allocation, ok := world.Allocations[action.Target]
	if !ok {
		return nil, InitStep{}, fmt.Errorf("allocation %q does not exist", action.Target)
	}
	if allocation.Phase != AllocationCreated {
		return nil, InitStep{}, fmt.Errorf("allocation %q is past its init steps", action.Target)
	}
	step, declared := goal.Workload.Step(action.Init.Step)
	if !declared || !allocation.runs(goal.Workload) {
		return nil, InitStep{}, fmt.Errorf("allocation %q has no init step %q that the goal asks for", action.Target, action.Init.Step)
	}
	if *action.Init != *goal.Workload.attemptAt(step, action.Init.Attempt) {
		return nil, InitStep{}, fmt.Errorf("init step %q of %q is described otherwise than by the goal", action.Init.Step, action.Target)
	}
	return allocation, step, nil
}

func validateBeginInit(goal Goal, world World, action Action) error {
	allocation, step, err := declaredStep(goal, world, action)
	if err != nil {
		return err
	}
	if next, pending := pendingStep(goal, world, allocation); !pending || next.Name != step.Name {
		return fmt.Errorf("init step %q of %q is not the one that is due", step.Name, action.Target)
	}
	attempt, err := mayAttempt(goal, world, allocation, step)
	if err != nil {
		return err
	}
	if run := allocation.Init[step.Name]; attempt != action.Init.Attempt || run != nil && run.Attempt == attempt {
		return fmt.Errorf("init step %q of %q is due for attempt %d, not %d", step.Name, action.Target, attempt, action.Init.Attempt)
	}
	// Everything has to be there that the workload itself would need. A step that starts
	// without its volume migrates an empty directory and reports success.
	return checkPrepared(goal, world, allocation)
}

func validateStartInit(goal Goal, world World, action Action) error {
	allocation, step, err := declaredStep(goal, world, action)
	if err != nil {
		return err
	}
	run := allocation.Init[step.Name]
	if run == nil || run.Phase != InitIntended && run.Phase != InitWaiting || run.Attempt != action.Init.Attempt {
		return fmt.Errorf("attempt %d at init step %q of %q was not written down first", action.Init.Attempt, step.Name, action.Target)
	}
	return checkPrepared(goal, world, allocation)
}

// checkInitDone refuses to start a copy before its steps are over.
func checkInitDone(goal Goal, world World, allocation *Allocation) error {
	if step, pending := pendingStep(goal, world, allocation); pending {
		return fmt.Errorf("allocation %q starts after init step %q", allocation.ID, step.Name)
	}
	return nil
}

// initEvidence renders the intent to make an attempt, which the control plane writes down
// by itself.
func initEvidence(action Action) (Evidence, error) {
	if action.Init == nil {
		return Evidence{}, fmt.Errorf("%s requires an init step", action.Kind)
	}
	observed := map[string]string{
		"node": action.Node, "uid": action.UID,
		"again": strconv.FormatBool(action.Init.Again), "steps": action.Init.Steps,
	}
	ObserveInit(observed, *action.Init)
	return Evidence{Kind: EvidenceInitIntended, Target: action.Target, Observed: observed}, nil
}

// ObserveInit adds to evidence which attempt it is about.
func ObserveInit(observed map[string]string, attempt InitAttempt) {
	observed["step"], observed["attempt"] = attempt.Step, strconv.Itoa(attempt.Attempt)
}

// projectInit advances what is known about the steps of a copy.
func projectInit(world *World, evidence Evidence) error {
	allocation, ok := world.Allocations[evidence.Target]
	if !ok {
		return fmt.Errorf("evidence %q names unknown allocation %q", evidence.Kind, evidence.Target)
	}
	name, attempt := evidence.Observed["step"], observedInt(evidence, "attempt")
	if name == "" || attempt < 1 {
		return fmt.Errorf("evidence %q must name an init step and an attempt", evidence.Kind)
	}
	run := allocation.Init[name]
	if evidence.Kind == EvidenceInitIntended {
		// The same intent again, after a crash between the two, changes nothing.
		if run != nil && run.Attempt >= attempt {
			return nil
		}
		if allocation.Init == nil {
			allocation.Init = make(map[string]*InitRun)
		}
		allocation.Init[name] = &InitRun{
			Attempt: attempt, Phase: InitIntended, StartedAt: evidence.ObservedAt,
			Again: evidence.Observed["again"] == "true", Steps: evidence.Observed["steps"],
		}
		return nil
	}
	if run == nil || run.Attempt != attempt {
		// About an attempt that a later one has replaced.
		return nil
	}
	switch phase := InitPhase(evidence.Observed["state"]); {
	case evidence.Kind == EvidenceInitStarted:
		// The node has it now, whatever it said before.
		if run.Phase == InitWaiting {
			run.Phase = InitIntended
		}
		return nil
	case phase == InitSucceeded:
		run.Phase = InitSucceeded
	case phase == InitWaiting:
		if run.Phase == InitIntended {
			run.Phase = InitWaiting
		}
	case phase == InitFailed, phase == InitUnknown:
		// What an operator decided is not taken back by a late answer.
		if run.Phase != InitSucceeded && !run.Retry {
			run.Phase, run.ExitCode, run.Reason = phase, observedInt(evidence, "exit_code"), shorten(evidence.Observed["reason"], maxConditionMessage)
		}
	default:
		// It runs.
		return nil
	}
	if run.Steps == "" {
		return nil
	}
	known := world.remembered(allocation.Workload, run.Steps)
	switch {
	case run.Phase == InitSucceeded:
		known.done(name)
	case !run.Again && !run.Retry && (run.Phase == InitFailed || run.Phase == InitUnknown):
		known.answered(name)
		what := "was cut short, and it is not known what it did"
		if run.Phase == InitFailed {
			what = "failed: " + run.outcome()
		}
		known.Asking = append(known.Asking, InitQuestion{
			Allocation: allocation.ID, UID: allocation.UID, Step: name, Attempt: attempt, What: what,
		})
	}
	return nil
}

// done remembers a step that is not needed again until the steps change.
func (p *InitProgress) done(step string) {
	p.answered(step)
	if !slices.Contains(p.Steps, step) {
		p.Steps = append(p.Steps, step)
	}
}

// decideInit takes over what an operator found out about an attempt. It takes effect when it
// is given, and not for as long as the approval stands: what a step did does not lapse.
//
// A step that a node can still be asked about is not decided over its head. The copy on a
// node that is lost is another matter, since nothing will ever be heard of it, perhaps.
//
// The attempt has to be one of the goal's workload, when that is known: an operator who
// looked at one goal has not decided about another.
func decideInit(world *World, workload, subject, decision string) error {
	settle := func(owner, steps, step string) error {
		if workload != "" && workload != owner {
			return fmt.Errorf("attempt %s is one of workload %q, not %q", subject, owner, workload)
		}
		if steps == "" {
			return nil
		}
		if known := world.remembered(owner, steps); decision == DecisionSucceeded {
			known.done(step)
		} else {
			known.answered(step)
		}
		return nil
	}
	for _, held := range []map[string]*Allocation{world.Allocations, world.Abandoned} {
		for _, key := range sortedNames(held) {
			for _, name := range sortedNames(held[key].Init) {
				allocation, run := held[key], held[key].Init[name]
				if allocation.UID == "" || InitSubject(allocation.UID, name, run.Attempt) != subject {
					continue
				}
				_, live := world.Allocations[key]
				if run.Phase == InitSucceeded || live && (run.Phase == InitIntended || run.Phase == InitWaiting) {
					return fmt.Errorf("attempt %s is %s, so there is nothing to decide about it", subject, run.Phase)
				}
				if err := settle(allocation.Workload, run.Steps, name); err != nil {
					return err
				}
				if decision == DecisionSucceeded {
					run.Phase = InitSucceeded
				} else {
					run.Phase, run.Retry = InitFailed, true
				}
				return nil
			}
		}
	}
	// The copy may have been replaced since, and what it left open is still a question.
	for _, owner := range sortedNames(world.InitDone) {
		for _, known := range world.InitDone[owner] {
			for _, q := range known.Asking {
				if InitSubject(q.UID, q.Step, q.Attempt) == subject {
					return settle(owner, known.Digest, q.Step)
				}
			}
		}
	}
	return fmt.Errorf("no copy has an attempt %s", subject)
}

// refreshInit asks the nodes how the steps are doing that were started for a goal, and
// records the end of one. A step that still runs is no news.
//
// It looks at every copy of the workload, also at one that the goal does not want any more,
// because nothing happens to that one before its step has ended.
func (e *Engine) refreshInit(goal Goal) error {
	world := e.observedWorld()
	for _, id := range sortedNames(world.Allocations) {
		allocation := world.Allocations[id]
		if allocation.Workload != goal.Workload.Name || runningStep(allocation) == nil {
			continue
		}
		check := Check{Kind: CheckInitStep, Target: id, Want: "true"}
		for _, prober := range e.Probers {
			asked := e.observedWorld()
			evidence, ok, before := e.probe(prober, asked, check)
			if !ok || !sameCopy(asked.Allocations[id], before.Allocations[id]) {
				continue
			}
			if gone, err := e.dropReplaced(goal, before, check, evidence); err != nil {
				return err
			} else if gone {
				break
			}
			if err := admitProbe(before, check, evidence); err != nil {
				return fmt.Errorf("refuse what was said about the init step of %q: %w", id, err)
			}
			if evidence.Observed["state"] == string(InitRunning) {
				continue
			}
			projectErr, recordErr := e.accept(Event{
				Type: EventObservationRecorded, Actor: "prober", GoalID: goal.ID, Target: id,
				Kind: evidence.Kind, Message: evidence.Kind, Evidence: &evidence,
			})
			if projectErr != nil {
				return fmt.Errorf("project the init step of %q: %w", id, projectErr)
			}
			if recordErr != nil {
				return recordErr
			}
		}
	}
	return nil
}

// runningStep returns the attempt that a copy is at, or nil.
func runningStep(allocation *Allocation) *InitAttempt {
	for _, name := range sortedNames(allocation.Init) {
		if run := allocation.Init[name]; run.Phase == InitIntended {
			return &InitAttempt{Step: name, Attempt: run.Attempt}
		}
	}
	return nil
}
