package control

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"sort"
	"sync"
	"time"
)

type EventSink interface {
	Append(Event) error
	NextSequence() uint64
}

// SequencingSink is an EventSink that assigns the sequence itself, in the same
// step as the append.
//
// Reading NextSequence and then appending at it is two operations, so two
// writers sharing one log can both read the same number and one of them fails
// its append. When that writer is the engine recording an action's completion,
// the action has already run on a node and the log is left holding a dispatch
// with no completion. A sink that implements this closes the gap; the engine
// prefers it whenever it is available.
type SequencingSink interface {
	EventSink
	// AppendNext records the event at the next sequence and returns it as
	// recorded, sequence included.
	AppendNext(Event) (Event, error)
}

// Projector owns the materialized world. The engine advances it only by
// projecting evidence, so world state is always derived from observation rather
// than asserted by whatever performed the mutation.
type Projector interface {
	WorldSource
	Project(Evidence) error
}

// RecordingProjector is implemented by projections that can record evidence and
// act on it as one step. Operators and the server's own observations reach the
// same history while a goal is being driven. If theirs could land between the
// two, a restart would replay the evidence in an order that never happened.
type RecordingProjector interface {
	Projector
	ProjectWithRecord(evidence Evidence, record func(revision uint64) error) error
}

// ReadinessExtender is implemented by projections that can prolong a readiness
// observation, or one of a route, without recording it.
//
// It reports false for an observation that would change anything else, which
// then has to be projected and recorded like any other.
type ReadinessExtender interface {
	ExtendReadiness(Evidence) bool
}

type Engine struct {
	Kernel   Kernel
	Agents   []Agent
	Executor Executor
	World    Projector
	Probers  []Prober
	// Leases grant exclusive claims on mutation targets, so two proposals
	// built against the same revision cannot interleave on one allocation.
	Leases *LeaseManager
	Events []Event
	Sink   EventSink
	// Retries, when set, paces actions that keep failing.
	Retries *Retries
	// Goals, when set, lists the goals whose workloads share the nodes with the
	// one being driven. Names and firewall rules are replaced for a whole node
	// at a time, so what is right for one goal depends on the others. They are in
	// their effective form, see Goal.Effective, and are not written to.
	Goals func() []Goal
	// Standing, when set, reports why the goal being driven should not be driven
	// any further. An operator can withdraw or change it while a plan made for
	// it is still being carried out.
	Standing func() error
	// Runs, when set, leaves out of the record a run that changed nothing and
	// said only what the goal's previous run said.
	Runs *RunHistory
	// Epoch names the history that this engine continues, see World.Epoch. Empty is the
	// first one.
	Epoch string
	// RecordStatus has every run leave behind how the goal is, see GoalStatus.
	RecordStatus bool
	// Turn, when set, is held while the goal decides and acts, and shared with the
	// goals that are driven beside it. See turn.go.
	Turn sync.Locker
	// Context, when set, ends the run early.
	Context context.Context
	// driving is the goal of the current run.
	driving string
	// held is what the current run has said so far, while nothing it did has
	// needed recording. It is nil once events are being written directly.
	held    []Event
	holding bool
	now     func() time.Time
	// probeTargets is populated from the goal so readiness is measured against
	// the port the workload actually declares.
	probeTargets map[string]ProbeTarget
}

// observedWorld returns the projection stamped with the control plane's current
// time.
//
// A stored projection's timestamp is the moment of its last observation, which
// is the right answer for a snapshot and the wrong one for a decision being made
// now. Everything perishable is measured against it: readiness expiry, a failure
// backoff, a disruption window.
//
// Without this a quiet cluster freezes its own clock. Nothing is happening, so
// no evidence is recorded, so the world's time does not advance, so nothing
// perishable ever expires, so nothing can start happening. That is a deadlock
// rather than a slowdown, and it is self-reinforcing in the worst way: the
// backoff preventing progress is the same thing preventing the clock that would
// clear it from moving. Stale readiness has the same shape, and would keep a
// dead workload looking healthy for as long as the cluster stayed quiet.
//
// Only the snapshot's timestamp comes from the clock. Every fact in the world is
// still derived from recorded evidence, so the projection remains a function of
// the log; what changes is when you are standing while you read it.
func (e *Engine) observedWorld() World {
	world := e.World.World()
	if now := e.now().UTC(); now.After(world.ObservedAt) {
		world.ObservedAt = now
	}
	world.retries, world.limits = e.Retries, &e.Kernel.Policy
	e.Leases.reserved(e.driving, &world)
	if e.Epoch != "" {
		world.Epoch = e.Epoch
	}
	if e.Goals != nil {
		world.goals = e.Goals()
	}
	return world
}

// refreshSharing measures the other goals' workloads again if what is known
// about them has run out, or is about to.
//
// Goals are driven one after another, and pulling an image for one can take
// minutes. Nobody measures the others in the meantime. Publishing names or
// rules from what is left would withdraw services that never stopped.
func (e *Engine) refreshSharing(goal Goal) error {
	if e.Goals == nil || len(e.Probers) == 0 {
		return nil
	}
	world := e.observedWorld()
	soon := lapsing(world)
	if len(soon) == 0 {
		return nil
	}
	for _, other := range world.sharing(goal)[1:] {
		if !soon[other.Workload.Name] {
			continue
		}
		effective, _, _ := CompensatedGoal(other, world)
		if err := e.refreshReadiness(effective); err != nil {
			return err
		}
	}
	return nil
}

// memoryProjector is the default projection used when an engine is built
// directly on a MemoryExecutor.
type memoryProjector struct{ executor *MemoryExecutor }

func (p memoryProjector) World() World             { return p.executor.World() }
func (p memoryProjector) Project(e Evidence) error { return p.executor.Project(e) }

// NewEngine wires an executor whose evidence is projected into the world. The
// spike's MemoryExecutor is also its own projection; a real deployment supplies
// a projection rebuilt from the event log via WithWorld.
func NewEngine(executor *MemoryExecutor, agents ...Agent) *Engine {
	engine := &Engine{
		Kernel: Kernel{Policy: DefaultPolicy()}, Agents: agents,
		Executor: executor, World: memoryProjector{executor: executor},
		Leases: NewLeaseManager(), now: time.Now,
	}
	// The simulation still measures readiness through the probe path rather
	// than assuming it, so the control loop exercises the same contract a real
	// node probe will use.
	prober := NewMeasuredProber(executor, map[string]ProbeTarget{})
	prober.Now = func() time.Time { return engine.now() }
	engine.Probers = []Prober{prober}
	engine.probeTargets = prober.Targets
	return engine
}

// NewEngineWith builds an engine over any executor and projection. This is the
// production wiring: a remote executor that issues signed capabilities to a
// node, and a world rebuilt from the durable event log.
func NewEngineWith(executor Executor, world Projector, agents ...Agent) *Engine {
	return &Engine{
		Kernel: Kernel{Policy: DefaultPolicy()}, Agents: agents,
		Executor: executor, World: world, probeTargets: map[string]ProbeTarget{},
		Leases: NewLeaseManager(), now: time.Now,
	}
}

// WithClock makes the engine take the time from somewhere else, for a simulation
// of another moment.
func (e *Engine) WithClock(now func() time.Time) *Engine {
	e.now = now
	return e
}

func (e *Engine) WithEventSink(sink EventSink) *Engine {
	e.Sink = sink
	return e
}

// WithWorld replaces the projection, allowing a remote executor to be paired
// with a world rebuilt from durable events rather than from executor memory.
func (e *Engine) WithWorld(world Projector) *Engine {
	e.World = world
	return e
}

// WithProbers replaces the evidence sources consulted after execution.
//
// A measured prober decides what to measure from its target map, and the engine
// is what learns those targets from the goal. Sharing the map is what connects
// the two. Without it the engine registers targets into a map the prober never
// reads, every measurement finds nothing to measure, and readiness is silently
// never observed — which is exactly how the server path came to have no
// readiness at all while the co-located test path worked.
func (e *Engine) WithProbers(probers ...Prober) *Engine {
	e.Probers = probers
	for _, prober := range probers {
		measured, ok := prober.(*MeasuredProber)
		if !ok {
			continue
		}
		if measured.Targets == nil {
			measured.Targets = map[string]ProbeTarget{}
		}
		for id, target := range e.probeTargets {
			if _, held := measured.Targets[id]; !held {
				measured.Targets[id] = target
			}
		}
		e.probeTargets = measured.Targets
	}
	return e
}

// Run drives a goal until it is achieved, blocked, or out of rounds.
//
// How the goal is afterwards is worked out at the end, once every agent was asked.
func (e *Engine) Run(goal Goal, maxRounds int) error {
	if e.Turn != nil {
		e.Turn.Lock()
		defer e.Turn.Unlock()
	}
	e.driving = goal.ID
	err := e.drive(goal, maxRounds)
	if statusErr := e.noteStatus(goal, err); statusErr != nil {
		return errors.Join(err, statusErr)
	}
	return err
}

func (e *Engine) drive(goal Goal, maxRounds int) error {
	if e.Runs == nil {
		return e.run(goal, maxRounds)
	}
	e.held, e.holding = nil, true
	err := e.run(goal, maxRounds)
	if e.holding && e.Runs.repeats(goal.ID, e.held) {
		e.held, e.holding = nil, false
		return err
	}
	if !e.holding {
		// This run did something, so what the goal says next is worth recording
		// even if it is what it said before.
		e.Runs.Forget(goal.ID)
	}
	if releaseErr := e.release(); releaseErr != nil {
		e.Runs.Forget(goal.ID)
		return errors.Join(err, releaseErr)
	}
	return err
}

func (e *Engine) run(goal Goal, maxRounds int) error {
	if err := e.record(Event{Type: EventGoalAccepted, Actor: "operator", GoalID: goal.ID, Message: goal.Objective}); err != nil {
		return err
	}
	for round := 0; round < maxRounds; round++ {
		if err := e.standing(); err != nil {
			return err
		}
		if err := e.interrupted(goal.ID); err != nil {
			return errors.Join(err, e.record(Event{Type: EventGoalBlocked, Actor: "coordinator", GoalID: goal.ID, Message: err.Error()}))
		}
		// An operator-approved rollback changes which image the goal means. It
		// is resolved once per round, before anything reads the goal, so every
		// agent and validator in the round works from the same version.
		observed := e.observedWorld()
		effective, rolledBackFrom, compensating := CompensatedGoal(goal, observed)
		if compensating {
			// A replacement must pass provenance before retiring any replica.
			if err := e.Kernel.verifyWorkloadImage(effective, observed); err != nil {
				if recordErr := e.record(Event{Type: EventGoalBlocked, Actor: "kernel", GoalID: goal.ID, Message: err.Error()}); recordErr != nil {
					return recordErr
				}
				return err
			}
			if err := e.record(Event{
				Type: EventGoalCompensating, Actor: "coordinator", GoalID: goal.ID,
				Kind: string(ActionCreateAllocation), Target: goal.Workload.Name,
				Message: fmt.Sprintf("operator approved rollback from %s to %s",
					rolledBackFrom, effective.Workload.Image),
			}); err != nil {
				return err
			}
		}

		// Re-measure before deciding anything. Readiness is perishable, and a
		// round that reasoned about a lapsed observation would either declare a
		// dead workload healthy or a healthy one unconvergeable.
		if err := e.refreshReadiness(effective); err != nil {
			return err
		}
		// A goal that is met still needs looking after: nothing about a node
		// being drained, one that came back with superseded copies, or one that
		// lost its service names makes any goal unmet. So the agents that do
		// upkeep are asked first, and the rest only once that has changed
		// something.
		achieved := goalAchieved(effective, e.observedWorld())
		if effective.leaving() {
			if err := checkMayLeave(effective, e.observedWorld()); err != nil {
				return errors.Join(err, e.record(Event{
					Type: EventGoalBlocked, Actor: "coordinator", GoalID: goal.ID,
					Target: goal.Workload.Name, Message: err.Error(),
				}))
			}
		}
		progress, stopped := false, false
		// The first thing that was refused is what the others wait for as a rule, and what whoever
		// asked for the goal has to know.
		var refused error
		for _, agent := range e.Agents {
			if achieved && !progress && !agent.Descriptor().Upkeep {
				continue
			}
			if agent.Descriptor().Shared {
				if err := e.refreshSharing(effective); err != nil {
					return err
				}
			}
			world := e.observedWorld()
			proposal, err := agent.Propose(effective, world)
			if err != nil {
				// A required rollback is an operator decision, not a denial to
				// retry. Blocking here surfaces the known-good digest rather
				// than looping against a version observed to be failing.
				var rollback *RollbackRequired
				if errors.As(err, &rollback) {
					if recordErr := e.record(Event{Type: EventGoalBlocked, Actor: agent.Descriptor().ID, GoalID: goal.ID, Message: err.Error()}); recordErr != nil {
						return recordErr
					}
					return err
				}
				refused = cmp.Or(refused, err)
				if recordErr := e.record(Event{Type: EventProposalDenied, Actor: agent.Descriptor().ID, GoalID: goal.ID, Message: err.Error()}); recordErr != nil {
					return recordErr
				}
				continue
			}
			if len(proposal.Actions) == 0 {
				continue
			}
			if err := e.Retries.held(goal.ID, world.Now(), proposal.Actions...); err != nil {
				if recordErr := e.record(Event{Type: EventProposalDenied, Actor: "coordinator", GoalID: goal.ID, Message: err.Error()}); recordErr != nil {
					return recordErr
				}
				continue
			}
			if err := e.record(Event{Type: EventProposalCreated, Actor: proposal.AgentID, GoalID: goal.ID, ProposalID: proposal.ID, Message: proposal.Reasoning}); err != nil {
				return err
			}
			if err := e.Kernel.Authorize(agent.Descriptor(), effective, world, proposal); err != nil {
				refused = cmp.Or(refused, err)
				if recordErr := e.record(Event{Type: EventProposalDenied, Actor: "policy-kernel", GoalID: goal.ID, ProposalID: proposal.ID, Message: err.Error()}); recordErr != nil {
					return recordErr
				}
				continue
			}
			if err := e.record(Event{Type: EventProposalApproved, Actor: "policy-kernel", GoalID: goal.ID, ProposalID: proposal.ID, Message: "all actions authorized against a simulated world"}); err != nil {
				return err
			}
			// Claim every target before the first mutation. Revision binding
			// alone would let two proposals built on the same revision both
			// proceed and interleave on the same allocation.
			leaseID, err := e.Leases.Acquire(goal.ID, proposal.ID, LeaseTargets(proposal))
			if err != nil {
				refused = cmp.Or(refused, err)
				if recordErr := e.record(Event{Type: EventProposalDenied, Actor: "policy-kernel", GoalID: goal.ID, ProposalID: proposal.ID, Message: err.Error()}); recordErr != nil {
					return recordErr
				}
				continue
			}
			// Bind the executor to this authorization so every capability it
			// issues names the proposal and lease that justified it.
			if bound, ok := e.Executor.(BoundExecutor); ok {
				bound.Bind(goal.ID, proposal.ID, proposal.BasedOnRevision, leaseID)
			}
			// From here on every action says which copy it is about.
			proposal = e.Kernel.Identify(effective, world, proposal)
			executed, err := e.executeProposal(goal, effective, proposal, leaseID)
			if executed {
				progress = true
			}
			// The world moved under the plan. What is left of it is dropped, and
			// the next round plans from the world as it is now.
			var overtaken *PlanStopped
			if stopped = errors.As(err, &overtaken); stopped {
				break
			}
			if err != nil {
				return err
			}
		}
		if stopped {
			continue
		}
		if !progress && achieved {
			return e.record(Event{Type: EventGoalAchieved, Actor: "verifier", GoalID: goal.ID, Message: "goal conditions verified from current world evidence"})
		}
		if !progress {
			// Nothing is held back about a run that failed: it is over, and what
			// went wrong matters more than what any safeguard is waiting for.
			if failed := failedRun(effective, e.observedWorld()); failed != nil {
				if err := e.record(Event{
					Type: EventGoalBlocked, Actor: "verifier", GoalID: goal.ID,
					Target: goal.Workload.Name, Message: failed.Error(),
				}); err != nil {
					return err
				}
				return failed
			}
			// Nor is one stuck whose copy is at one of its init steps.
			if waits := initObstacle(effective, e.observedWorld()); waits != nil {
				return errors.Join(waits, e.record(Event{
					Type: EventGoalBlocked, Actor: "coordinator", GoalID: goal.ID,
					Target: goal.Workload.Name, Message: waits.Error(),
				}))
			}
			// A safeguard that is merely waiting is reported as pacing rather
			// than as a blockage. Both stop the round; only one of them means
			// something is wrong, and a caller that cannot tell them apart
			// alerts on a governor doing its job.
			if pacing, held := e.Kernel.Paced(effective, e.observedWorld()); held {
				if err := e.record(Event{
					Type: EventGoalBlocked, Actor: "coordinator", GoalID: goal.ID,
					Message: pacing.Error(),
				}); err != nil {
					return err
				}
				return pacing
			}
			if effective.leaving() {
				if left := leavingObstacle(effective, e.observedWorld()); left != nil {
					return errors.Join(left, e.record(Event{
						Type: EventGoalBlocked, Actor: "coordinator", GoalID: goal.ID,
						Target: goal.Workload.Name, Message: left.Error(),
					}))
				}
			}
			if err := e.record(Event{Type: EventGoalBlocked, Actor: "coordinator", GoalID: goal.ID, Message: "no agent produced an authorized action"}); err != nil {
				return err
			}
			if refused != nil {
				// Only what it says: what kind of error it is means something to whoever gets it.
				return fmt.Errorf("goal %q is blocked: %v", goal.ID, refused)
			}
			return fmt.Errorf("goal %q is blocked", goal.ID)
		}
	}
	if err := e.record(Event{Type: EventGoalBlocked, Actor: "coordinator", GoalID: goal.ID, Message: "reconciliation round limit reached"}); err != nil {
		return err
	}
	return fmt.Errorf("goal %q did not converge after %d rounds", goal.ID, maxRounds)
}

// executeProposal runs an authorized plan and reports whether it mutated
// anything. The lease is released on every exit path, so a failed plan does not
// strand its targets until expiry. The accepted goal is given as well as the
// one the plan was made for, which an approved rollback can make differ.
func (e *Engine) executeProposal(accepted, goal Goal, proposal Proposal, leaseID string) (bool, error) {
	defer e.Leases.Release(leaseID)
	e.Leases.reserve(leaseID, goal.ID, proposal.Actions)

	progress := false
	for _, action := range proposal.Actions {
		if err := e.stillAuthorized(accepted, goal, proposal, action, leaseID); err != nil {
			if recordErr := e.record(Event{Type: EventProposalDenied, Actor: "policy-kernel", GoalID: goal.ID, ProposalID: proposal.ID, ActionID: action.ID, Target: action.Target, Kind: string(action.Kind), Message: err.Error()}); recordErr != nil {
				return progress, recordErr
			}
			return progress, err
		}
		// An action whose node is known to be out of contact is not dispatched.
		// Recording it as though it were would leave a dispatch with no
		// completion, which history reads as a node that may have acted without
		// the control plane learning the outcome.
		if checker, ok := e.Executor.(ReachabilityChecker); ok {
			if err := checker.Reachable(action); err != nil {
				if recordErr := e.record(Event{Type: EventGoalBlocked, Actor: "coordinator", GoalID: goal.ID, ProposalID: proposal.ID, ActionID: action.ID, Target: action.Target, Kind: string(action.Kind), Message: err.Error()}); recordErr != nil {
					return progress, recordErr
				}
				return progress, err
			}
		}
		// Persist intent before dispatch. If completion persistence fails,
		// recovery can query the node's idempotency ledger using this ID.
		if err := e.record(Event{Type: EventActionDispatched, Actor: "coordinator", GoalID: goal.ID, ProposalID: proposal.ID, ActionID: action.ID, Target: action.Target, Kind: string(action.Kind), Message: string(action.Kind)}); err != nil {
			return progress, err
		}
		evidence, err := e.execute(action)
		if err != nil {
			e.Retries.failed(goal.ID, action, e.now(), err)
			if recordErr := e.record(Event{Type: EventGoalBlocked, Actor: "node-executor", GoalID: goal.ID, ProposalID: proposal.ID, ActionID: action.ID, Target: action.Target, Kind: string(action.Kind), Message: err.Error()}); recordErr != nil {
				return progress, fmt.Errorf("execute action: %v; persist failure: %w", err, recordErr)
			}
			return progress, err
		}
		// The answer must be one this action can produce, about the target it
		// named. Checked before anything is projected: an executor that could
		// reply to a pull with an approval would be minting authority.
		if err := AdmitActionEvidence(action, evidence); err != nil {
			if recordErr := e.record(Event{Type: EventGoalBlocked, Actor: "policy-kernel", GoalID: goal.ID, ProposalID: proposal.ID, ActionID: action.ID, Target: action.Target, Kind: string(action.Kind), Message: err.Error()}); recordErr != nil {
				return progress, fmt.Errorf("refuse evidence: %v; persist failure: %w", err, recordErr)
			}
			return progress, fmt.Errorf("refuse evidence for action %q: %w", action.ID, err)
		}
		// A node stamps its own observation time onto everything it reports, and
		// that stamp is never overwritten here. An in-memory executor has no
		// node to do it, so the engine fills the gap: evidence with no time is
		// invisible to every rule measured against a window, which would leave
		// the disruption budget silently inert in simulation and let a dry run
		// predict work a real cluster would refuse.
		if evidence.ObservedAt.IsZero() {
			evidence.ObservedAt = e.now().UTC()
		}
		// Evidence, not the action, advances the world.
		projectErr, recordErr := e.accept(Event{Type: EventActionCompleted, Actor: "node-executor", GoalID: goal.ID, ProposalID: proposal.ID, ActionID: action.ID, Target: action.Target, Kind: string(action.Kind), Message: string(action.Kind), Evidence: &evidence})
		if recordErr != nil {
			return progress, recordErr
		}
		if projectErr != nil {
			if recordErr := e.record(Event{Type: EventGoalBlocked, Actor: "projection", GoalID: goal.ID, ProposalID: proposal.ID, ActionID: action.ID, Target: action.Target, Kind: string(action.Kind), Message: projectErr.Error()}); recordErr != nil {
				return progress, recordErr
			}
			return progress, fmt.Errorf("project evidence for action %q: %w", action.ID, projectErr)
		}
		if action.Kind == ActionCreateAllocation {
			e.Leases.taken(leaseID, action.Target)
		}
		// Declare what readiness means for a new allocation before any probe
		// runs, so readiness is measured rather than assumed. It has to follow
		// the projection: where to measure is read from the world, and until
		// then the world still names the node of the copy being replaced.
		e.registerProbeTarget(goal, action)
		e.Retries.succeeded(goal.ID, action)
		progress = true
	}
	// Independent probes supply the evidence the executor is not permitted to
	// assert, such as readiness.
	if err := e.observe(goal, proposal); err != nil {
		return progress, err
	}
	if err := verifyChecks(e.observedWorld(), proposal.ExpectedEvidence); err != nil {
		if recordErr := e.record(Event{Type: EventGoalBlocked, Actor: "verifier", GoalID: goal.ID, ProposalID: proposal.ID, Message: err.Error()}); recordErr != nil {
			return progress, recordErr
		}
		return progress, err
	}
	return progress, nil
}

// registerProbeTarget records how readiness should be measured for an
// allocation. The goal's declared port is what a TCP or HTTP probe connects to.
func (e *Engine) registerProbeTarget(goal Goal, action Action) {
	if action.Kind != ActionCreateAllocation {
		return
	}
	e.ensureProbeTarget(goal, action.Target)
}

// ensureProbeTarget records what readiness means for one allocation.
//
// A target already present is kept rather than replaced. What readiness means is
// a declaration, and one supplied by a caller is more specific than anything
// inferable from the goal: a workload with a port would otherwise have an
// explicitly declared process probe silently rewritten into a TCP one, changing
// the measurement without changing the intent. Only the node is refreshed, since
// that is placement, not meaning.
func (e *Engine) ensureProbeTarget(goal Goal, allocation string) {
	if e.probeTargets == nil || allocation == "" {
		return
	}
	goal = goal.Effective()
	existing, held := e.probeTargets[allocation]
	if held && (existing.Kind == ProbeJob) == (goal.Workload.Schedule != nil) {
		if placed, ok := e.World.World().Allocations[allocation]; ok {
			existing.Node, existing.Port = placed.Node, placed.servedPort(existing.Port)
			if goal.Workload.Grouped() && placed.runs(goal.Workload) {
				// The slot can have passed to another copy, which is asked what its own
				// version says.
				delete(e.probeTargets, allocation)
				held = false
			}
		}
	}
	if held && (existing.Kind == ProbeJob) == (goal.Workload.Schedule != nil) {
		e.probeTargets[allocation] = existing
		return
	}
	kind := ProbeProcess
	if goal.Workload.Port > 0 {
		kind = ProbeTCP
	}
	if goal.Workload.Schedule != nil {
		kind = ProbeJob
	}
	// A database is ready only when it accepts a connection, which a plain TCP
	// probe cannot distinguish from a port that is merely open.
	if goal.Workload.Engine != "" {
		kind = ProbeDatabase
	}
	// An agent is ready only when it can reach its provider with budget left. A
	// process probe would pass for one that can do no work at all.
	provider := ""
	if goal.Workload.Runtime != nil {
		kind = ProbeAgent
		provider = goal.Workload.Runtime.Provider
	}
	// The node is read from the world rather than from the action, because a
	// target registered once has to stay correct after the allocation is
	// replaced somewhere else.
	node, port, declares := "", goal.Workload.Port, true
	if held, ok := e.World.World().Allocations[allocation]; ok {
		node, port = held.Node, held.servedPort(port)
		// A copy of an earlier version is asked in the simplest way there is. How that
		// version wanted to be asked is not known any more.
		declares = held.runs(goal.Workload)
	}
	target := ProbeTarget{
		Allocation: allocation, Kind: kind, Port: port,
		Engine: goal.Workload.Engine, Provider: provider, Node: node,
	}
	if declares {
		target = goal.Workload.declaredProbe(target)
	}
	e.probeTargets[allocation] = target
}

// refreshReadiness re-measures the goal's running allocations.
//
// Readiness expires by design, so a goal that has converged still has to be
// re-observed or it stops being satisfied. Probing only after an action meant a
// cluster with nothing to change never re-measured anything: readiness lapsed,
// the goal stopped being achieved, and no agent had anything to propose about
// it. That is a deadlock presenting as a healthy cluster that refuses to admit
// it is healthy, and it was invisible for as long as the world's clock was
// frozen at the last thing that happened.
//
// Changes are recorded. A positive observation is renewed halfway through its
// TTL, before it lapses, and while one version is running the renewal only
// prolongs what the world already holds. During a rollout it is recorded:
// the length of an unbroken healthy run decides how far a canary may advance,
// and which version was last seen serving decides what a rollback returns to,
// so neither may be forgotten by a restart.
func (e *Engine) refreshReadiness(goal Goal) error {
	if len(e.Probers) == 0 {
		return nil
	}
	if err := e.refreshInit(goal); err != nil {
		return err
	}
	world := e.observedWorld()
	ids := make([]string, 0, len(world.Allocations))
	for id, allocation := range world.Allocations {
		// What a job and a service are asked differs, so a copy left from when the
		// workload was the other kind is not asked at all. It is about to go.
		if allocation.Workload == goal.Workload.Name && allocation.Phase == AllocationRunning &&
			allocation.Slot.IsZero() == (goal.Workload.Schedule == nil) {
			ids = append(ids, id)
		}
	}
	// Stable order so a round observes the same way every time and a replayed
	// log matches the run that produced it.
	sort.Strings(ids)

	check := Check{Kind: startCheck(goal), Want: "true"}
	for _, id := range ids {
		e.ensureProbeTarget(goal, id)
		for _, prober := range e.Probers {
			asked := e.observedWorld()
			probe := Check{Kind: check.Kind, Target: id, Want: check.Want}
			evidence, ok, before := e.probe(prober, asked, probe)
			if !ok || !sameCopy(asked.Allocations[id], before.Allocations[id]) {
				continue
			}
			if gone, err := e.dropReplaced(goal, before, probe, evidence); err != nil {
				return err
			} else if gone {
				break
			}
			if err := admitProbe(before, probe, evidence); err != nil {
				return fmt.Errorf("refuse readiness for %q: %w", id, err)
			}
			// Decided before touching anything, so an observation that changes
			// nothing leaves both the world and the log alone. A job that is
			// still running is one of those.
			if check.Kind == CheckJobStarted && evidence.Observed["finished"] != "true" {
				continue
			}
			current := before.Allocations[id]
			was := current.ReadyAt(before.Now())
			willBe := evidence.Observed["ready"] == "true" &&
				(evidence.ExpiresAt.IsZero() || before.Now().Before(evidence.ExpiresAt))
			ttl := evidence.ExpiresAt.Sub(evidence.ObservedAt)
			renew := was && willBe && ttl > 0 && !current.ReadyExpiresAt.IsZero() &&
				evidence.ExpiresAt.After(current.ReadyExpiresAt) &&
				current.ReadyExpiresAt.Sub(before.Now()) <= ttl/2
			// One that serves no longer is news also when what was known had run
			// out, or it would be waited for as one nobody has measured.
			lost := current.Ready && !willBe
			if willBe && !was {
				// It serves, however it came to that, so a restart may be tried again when
				// it hangs the next time.
				e.Retries.succeeded(goal.ID, restartOf(current))
			}
			// And that one still does not is news once something is done about it.
			confirm := !willBe && check.Kind == CheckAllocationReady && confirmRepair(goal, before, current)
			if was == willBe && !renew && !lost && !confirm && check.Kind != CheckJobStarted {
				continue
			}
			if renew && !rolling(goal, before) {
				if extender, ok := e.World.(ReadinessExtender); ok && extender.ExtendReadiness(evidence) {
					continue
				}
			}
			projectErr, recordErr := e.accept(Event{
				Type: EventObservationRecorded, Actor: "prober", GoalID: goal.ID,
				Target: id, Kind: evidence.Kind, Message: evidence.Kind,
				Evidence: &evidence,
			})
			if projectErr != nil {
				return fmt.Errorf("project readiness for %q: %w", id, projectErr)
			}
			if recordErr != nil {
				return recordErr
			}
		}
	}
	return e.refreshRoute(goal)
}

// refreshRoute makes another request through the gateway that serves a goal's
// route. Like readiness, the answer is only good for a while, and only a change
// of the verdict is worth recording.
func (e *Engine) refreshRoute(goal Goal) error {
	if goal.Route == nil {
		return nil
	}
	check := Check{Kind: CheckRouteReachable, Target: goal.Route.Key(), Want: "true"}
	for _, prober := range e.Probers {
		asked := e.observedWorld()
		route := asked.Routes[check.Target]
		if route == nil || route.Workload != goal.Workload.Name {
			return nil
		}
		evidence, ok, before := e.probe(prober, asked, check)
		if !ok {
			continue
		}
		given := route.Fingerprint
		// The route may have been given to its gateway anew while it was measured.
		if route = before.Routes[check.Target]; route == nil || route.Fingerprint != given {
			return nil
		}
		if err := admitProbe(before, check, evidence); err != nil {
			return fmt.Errorf("refuse measurement of route %q: %w", check.Target, err)
		}
		if extender, ok := e.World.(ReadinessExtender); ok && extender.ExtendReadiness(evidence) {
			continue
		}
		// What is known already is not written down again while it holds.
		now, ttl := before.Now(), evidence.ExpiresAt.Sub(evidence.ObservedAt)
		if evidence.Observed["reachable"] == "true" && route.ReachableAt(now) &&
			route.ReachableExpiresAt.Sub(now) > ttl/2 {
			continue
		}
		projectErr, recordErr := e.accept(Event{
			Type: EventObservationRecorded, Actor: "prober", GoalID: goal.ID,
			Target: check.Target, Kind: evidence.Kind, Message: evidence.Kind,
			Evidence: &evidence,
		})
		if projectErr != nil {
			return fmt.Errorf("project measurement of route %q: %w", check.Target, projectErr)
		}
		if recordErr != nil {
			return recordErr
		}
	}
	return nil
}

// MeasureReadiness re-measures a goal's running allocations and changes nothing
// else. A starting server uses it to learn what is serving before any goal acts
// on the difference between that and what it remembers.
func (e *Engine) MeasureReadiness(goal Goal) error {
	if e.Turn != nil {
		e.Turn.Lock()
		defer e.Turn.Unlock()
	}
	e.driving = goal.ID
	effective, _, _ := CompensatedGoal(goal, e.observedWorld())
	return e.refreshReadiness(effective)
}

// rolling reports whether a workload is running a version other than the goal's.
func rolling(goal Goal, world World) bool {
	for _, allocation := range world.Allocations {
		if allocation.Workload == goal.Workload.Name && allocation.Phase == AllocationRunning &&
			allocation.Image != goal.Workload.Image {
			return true
		}
	}
	return false
}

// observe collects fresh probe evidence for the proposal's declared checks and
// projects it. Probe failure is not fatal: the verifier decides whether the
// resulting world satisfies the checks.
func (e *Engine) observe(goal Goal, proposal Proposal) error {
	for _, check := range proposal.ExpectedEvidence {
		for _, prober := range e.Probers {
			evidence, ok, world := e.probe(prober, e.observedWorld(), check)
			if !ok {
				continue
			}
			if err := admitProbe(world, check, evidence); err != nil {
				return fmt.Errorf("refuse probe evidence for %q: %w", check.Target, err)
			}
			projectErr, recordErr := e.accept(Event{
				Type: EventObservationRecorded, Actor: "prober", GoalID: goal.ID,
				ProposalID: proposal.ID, Target: check.Target, Kind: evidence.Kind,
				Message: evidence.Kind, Evidence: &evidence,
			})
			if projectErr != nil {
				return fmt.Errorf("project probe evidence for %q: %w", check.Target, projectErr)
			}
			if recordErr != nil {
				return recordErr
			}
		}
	}
	return nil
}

func verifyChecks(world World, checks []Check) error {
	for _, check := range checks {
		switch check.Kind {
		case CheckAllocationReady:
			observed := world.Allocations[check.Target].ReadyAt(world.Now())
			if fmt.Sprint(observed) != check.Want {
				return fmt.Errorf("check %s for %s: observed %t, want %s", check.Kind, check.Target, observed, check.Want)
			}
		case CheckAgentReady:
			// An agent is ready only if it is serving: reachable and within
			// budget. A draining or exhausted instance is observably running and
			// unable to do work, so readiness alone would overstate it.
			allocation := world.Allocations[check.Target]
			observed := allocation.ReadyAt(world.Now()) &&
				!allocation.Draining && !allocation.Exhausted()
			if fmt.Sprint(observed) != check.Want {
				return fmt.Errorf("check %s for %s: observed %t, want %s", check.Kind, check.Target, observed, check.Want)
			}
		case CheckJobStarted:
			// Running, or finished already. How it ended is for the run to
			// judge, which may have a retry left.
			allocation := world.Allocations[check.Target]
			observed := allocation != nil && !allocation.Slot.IsZero() && allocation.Phase != AllocationCreated
			if fmt.Sprint(observed) != check.Want {
				return fmt.Errorf("check %s for %s: observed %t, want %s", check.Kind, check.Target, observed, check.Want)
			}
		case CheckInitStep:
			// That it was begun. How it ends decides what is planned next.
			allocation := world.Allocations[check.Target]
			observed := allocation != nil && len(allocation.Init) > 0
			if fmt.Sprint(observed) != check.Want {
				return fmt.Errorf("check %s for %s: observed %t, want %s", check.Kind, check.Target, observed, check.Want)
			}
		case CheckAllocationDrained:
			observed := world.Allocations[check.Target].Drained()
			if fmt.Sprint(observed) != check.Want {
				return fmt.Errorf("check %s for %s: observed %t, want %s", check.Kind, check.Target, observed, check.Want)
			}
		case CheckRouteReachable:
			route := world.Routes[check.Target]
			observed := route.ReachableAt(world.Now())
			if fmt.Sprint(observed) != check.Want {
				if route != nil && route.Problem != "" {
					return routeProblem(route)
				}
				return fmt.Errorf("check %s for %s: observed %t, want %s", check.Kind, check.Target, observed, check.Want)
			}
		default:
			return fmt.Errorf("unknown evidence check %q", check.Kind)
		}
	}
	return nil
}

// record adds an event to the goal's history.
//
// While a run has only explained itself, its events are held until the run ends
// or does something. An event that records an effect or an observation releases
// them first, so history keeps the order things happened in and never holds a
// dispatch without the authorization that led to it.
// accept advances the world by an event's evidence and records the event. The
// two results tell evidence the world refused from history that could not be
// written, because only the first can still be recorded.
func (e *Engine) accept(event Event) (projectErr, recordErr error) {
	recording, ok := e.World.(RecordingProjector)
	if !ok {
		if err := e.World.Project(*event.Evidence); err != nil {
			return err, nil
		}
		return nil, e.record(event)
	}
	err := recording.ProjectWithRecord(*event.Evidence, func(revision uint64) error {
		recordErr = e.recordAt(event, revision)
		return recordErr
	})
	if recordErr != nil {
		return nil, recordErr
	}
	return err, nil
}

func (e *Engine) record(event Event) error {
	return e.recordAt(event, e.World.World().Revision)
}

func (e *Engine) recordAt(event Event, revision uint64) error {
	event.At = e.now().UTC()
	event.WorldRevision = revision
	if e.holding && event.commentary() {
		e.held = append(e.held, event)
		return nil
	}
	if err := e.release(); err != nil {
		return err
	}
	return e.write(event)
}

// release writes the held events and lets later ones be written directly.
func (e *Engine) release() error {
	held := e.held
	e.held, e.holding = nil, false
	for _, event := range held {
		if err := e.write(event); err != nil {
			return err
		}
	}
	return nil
}

func (e *Engine) write(event Event) error {
	event.Sequence = uint64(len(e.Events) + 1)
	if e.Sink != nil {
		event.Sequence = e.Sink.NextSequence()
	}
	if sequencing, ok := e.Sink.(SequencingSink); ok {
		recorded, err := sequencing.AppendNext(event)
		if err != nil {
			return fmt.Errorf("persist %s event: %w", event.Type, err)
		}
		event = recorded
	} else if e.Sink != nil {
		if err := e.Sink.Append(event); err != nil {
			return fmt.Errorf("persist %s event: %w", event.Type, err)
		}
	}
	e.Events = append(e.Events, event)
	return nil
}

func goalAchieved(goal Goal, world World) bool {
	if goal.leaving() {
		return len(remains(goal, world)) == 0
	}
	if goal.Workload.Schedule != nil {
		return jobSettled(goal, world) && policyEnforced(goal, world)
	}
	if matchingReadyAllocations(goal, world) < desiredReplicas(goal, world) {
		return false
	}
	// One copy too many is not what the goal asks for either: it serves a version
	// that may be outdated, and takes room.
	for _, allocation := range world.Allocations {
		if allocation.Workload == goal.Workload.Name && !hasPlace(goal, world, allocation.Replica) {
			return false
		}
	}
	return policyEnforced(goal, world) && routeServed(goal, world)
}
