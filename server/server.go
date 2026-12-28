// Package server hosts the long-running a4s control plane: durable history, a
// world projection rebuilt from that history, and reconciliation of submitted
// goals against connected nodes.
package server

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"errors"
	"fmt"
	"maps"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/arcbjorn/a4s/control"
	"github.com/arcbjorn/a4s/eventlog"
	"github.com/arcbjorn/a4s/internal/secretfile"
	"github.com/arcbjorn/a4s/operatorapi"
)

// Config describes one server instance.
type Config struct {
	// EventLog is the absolute path to the durable, hash-chained history. It is
	// the only authoritative state; everything else is derived from it.
	EventLog string
	// Base holds facts not derived from evidence: node inventory, capacity, and
	// operator approvals.
	Base control.World
	// MaxRounds bounds a single reconciliation so a goal that cannot converge
	// fails loudly instead of looping.
	MaxRounds int
	// OperatorKeys are the public keys permitted to sign approvals, by key id.
	// An empty map means no approval can be accepted, which is the correct
	// default: a server that has not been told who its operators are must not
	// authorize public exposure or destroying data.
	OperatorKeys map[string]ed25519.PublicKey
	// NodeKeys are the public keys the nodes enroll with. A node that connects has
	// proved to hold its own, and the others are told which one that is.
	NodeKeys map[string]ed25519.PublicKey
	// Anchor is an absolute path to the external witness of the chain head. The
	// hash chain catches an edit; only an outside record catches replacement of
	// the whole store. Empty disables it, which leaves that gap open.
	Anchor string
	// ImageSigners are the build signers whose provenance attestations this
	// cluster accepts, by key id. Public keys only: the server verifies that
	// something trusted built an image and can never attest to one itself.
	ImageSigners map[string]ed25519.PublicKey
	// RequireSignedImages refuses to run any image without a valid attestation.
	// A production deployment should set it; see docs/security.md.
	RequireSignedImages bool
	// ClusterCeiling, MaxAllocations, and ClusterBudget bound what the whole
	// cluster may commit at once. Zero in any dimension means no ceiling there,
	// which is the behaviour of a server configured before these existed.
	ClusterCeiling control.Resources
	MaxAllocations int
	ClusterBudget  control.Budget
	// Workloads says which workloads may have what others are refused, and which may start
	// as root in production. Nil grants nothing.
	Workloads *control.WorkloadPolicy
	// Environment is what this control plane is for. Production admits only goals that
	// leave nothing open, see control.CheckProduction, and takes nothing away because a
	// file is gone from the repository. Empty is the same as control.Test.
	Environment control.Environment
	// SecretFiles is the directory for the encrypted files that goals name. The server
	// passes them on and cannot open them. Empty means it takes none.
	SecretFiles string
}

// Server owns durable history and the projection derived from it.
//
// It deliberately does not own the data plane. Reconciliation issues signed
// capabilities to nodes through an executor; the server never touches
// containerd, and losing the server does not stop running workloads.
type Server struct {
	mu        sync.Mutex
	log       *eventlog.File
	projector *control.DurableProjector
	agents    []control.Agent
	leases    *control.LeaseManager
	maxRounds int
	goals     map[string]control.Goal
	// changed announces changes to whoever drives the goals, see wake.go.
	changed chan string
	// suspended holds goals recorded in history that cannot be driven, with the
	// reason. They are reported rather than driven, and still own what they
	// name: only withdrawing a goal gives that up.
	suspended map[string]suspendedGoal
	// retired holds, by workload, the last goal of what was withdrawn. The
	// workload may still be running, and its names and firewall rules stay as
	// they were for as long as it does.
	retired map[string]control.Goal
	// shared is what sharing found, until one of the three above changes. It is given to many
	// at a time and never written to.
	shared []control.Goal
	// last is the last version of every goal there ever was, withdrawn ones included. The
	// generation of the next one goes on from it.
	last map[string]control.Goal
	// held are the goals that the repository has no more and that go on until an
	// operator approves their end.
	held map[string]bool
	// commit is the last one of the repository whose goals were applied, and accepted
	// are those that an operator agreed to although they do not follow it.
	commit   string
	accepted map[string]bool
	// leaving holds the goals whose route and copies are being taken away. They are
	// among the goals that are driven until nothing is left.
	leaving map[string]bool
	// fromGit holds the goals the repository has asked for, and which end when it does
	// not any more.
	fromGit map[string]bool
	// images is what is remembered about the goals that follow an image registry, and
	// following guards what it says. It is taken before mu.
	following sync.Mutex
	images    map[string]*followed
	// clock is what goals and trials are timed by, and only a test sets another one.
	clock func() time.Time
	// sessions is the last session seen from each node; see ObserveSessions.
	sessions map[string]uint64
	nodeKeys map[string]ed25519.PublicKey
	// fileGoals is what the scenario file last said about each goal, so that
	// reading the same file at every start does not undo later decisions.
	fileGoals map[string][]byte
	// operatorKeys authenticate approvals. The server holds public keys only:
	// it verifies operator decisions and can never make one.
	operatorKeys map[string]ed25519.PublicKey
	// anchor witnesses the chain head outside the store. Nil when disabled.
	anchor *eventlog.Anchor
	// policy is the kernel policy every reconciliation and plan runs under, so
	// a dry run cannot be authorized under different rules than the execution
	// it is supposed to predict.
	policy control.Policy
	// runs keeps a goal at rest from filling the log with identical runs.
	runs *control.RunHistory
	// retries keeps an action that fails from being tried at every tick.
	retries *control.Retries
	// files holds the encrypted files that goals name. Nil when there is no place for them.
	files *secretfile.Store
	// turn is held by the goal that decides and acts, see control/turn.go.
	turn control.PlanTurn
	// epoch says which controller of this history the server is, see control.NextEpoch.
	epoch string
	// superseded is set once a node has said that it serves a later one.
	superseded atomic.Pointer[SupersededError]
	// viewed is the end of the history of every goal, for the view.
	viewed *viewHistory
}

// SupersededError says that another controller took over from this one.
type SupersededError struct{ Reason error }

func (e *SupersededError) Error() string {
	return fmt.Sprintf("this controller acts no more: %v", e.Reason)
}

func (e *SupersededError) Unwrap() error { return e.Reason }

// Epoch returns which controller of its history this server is.
func (s *Server) Epoch() string { return s.epoch }

// StandDown makes the server refuse to act and to record anything from now on. It is
// told when a node has served a later controller. One node is enough: the others may
// not have met that one yet, and what this server asks of them would be asked by both.
func (s *Server) StandDown(reason error) {
	s.superseded.CompareAndSwap(nil, &SupersededError{Reason: reason})
}

// takeOver starts a new epoch in this server's own history.
func (s *Server) takeOver(actor, reason string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	epoch, err := s.log.TakeOver(actor, reason, time.Now())
	if err != nil {
		return err
	}
	s.epoch = epoch
	return s.witness()
}

// Deciding returns for how long one goal has kept the others from deciding anything.
func (s *Server) Deciding() time.Duration { return s.turn.Held(time.Now()) }

// Superseded returns why the server stood down, or nil.
func (s *Server) Superseded() error {
	if superseded := s.superseded.Load(); superseded != nil {
		return superseded
	}
	return nil
}

// Open starts a server, rebuilding its world from durable history.
//
// Recovery is the default path, not a special case: a server that has just
// crashed and a server starting fresh run exactly the same code, so the
// recovery path cannot rot from disuse.
func Open(config Config, agents ...control.Agent) (*Server, error) {
	if config.EventLog == "" {
		return nil, fmt.Errorf("server requires an event log path")
	}
	log, err := eventlog.Open(config.EventLog)
	if err != nil {
		return nil, err
	}
	// The anchor is checked before the projection is built. Rebuilding a world
	// from a substituted log and only then noticing would mean the server had
	// already acted on forged history.
	var anchor *eventlog.Anchor
	if config.Anchor != "" {
		anchor, err = eventlog.OpenAnchor(config.Anchor)
		if err != nil {
			log.Close()
			return nil, err
		}
		if err := anchor.Check(log); err != nil {
			log.Close()
			return nil, fmt.Errorf("event log failed its anchor check: %w", err)
		}
	}
	projector, err := control.NewDurableProjector(config.Base, log)
	if err != nil {
		log.Close()
		return nil, fmt.Errorf("rebuild world projection: %w", err)
	}
	if anchor != nil {
		// Witness the recovered head so a later replacement is detectable even if
		// nothing is appended this run.
		head := log.Head()
		if head.Hash != "" {
			if err := anchor.Witness(head.Sequence, head.Hash); err != nil {
				log.Close()
				return nil, fmt.Errorf("witness recovered chain head: %w", err)
			}
		}
	}
	rounds := config.MaxRounds
	if rounds <= 0 {
		rounds = 12
	}
	keys := make(map[string]ed25519.PublicKey, len(config.OperatorKeys))
	for id, key := range config.OperatorKeys {
		keys[id] = key
	}
	policy := control.DefaultPolicy()
	policy.RequireSignedImages = config.RequireSignedImages
	policy.ClusterCeiling = config.ClusterCeiling
	policy.MaxAllocations = config.MaxAllocations
	policy.ClusterBudget = config.ClusterBudget
	if err := config.Workloads.Validate(); err != nil {
		log.Close()
		return nil, fmt.Errorf("workload policy: %w", err)
	}
	policy.Workloads = config.Workloads
	policy.Environment = config.Environment
	policy.ImageSigners = make(map[string]ed25519.PublicKey, len(config.ImageSigners))
	for id, key := range config.ImageSigners {
		policy.ImageSigners[id] = key
	}
	server := &Server{
		log: log, projector: projector, agents: agents,
		leases: control.NewLeaseManager(), maxRounds: rounds,
		goals: make(map[string]control.Goal), suspended: make(map[string]suspendedGoal),
		retired: make(map[string]control.Goal), last: make(map[string]control.Goal), sessions: make(map[string]uint64),
		leaving: make(map[string]bool), fromGit: make(map[string]bool), images: make(map[string]*followed),
		held: make(map[string]bool), accepted: make(map[string]bool),
		clock:     time.Now,
		nodeKeys:  maps.Clone(config.NodeKeys),
		fileGoals: make(map[string][]byte), operatorKeys: keys,
		anchor: anchor, policy: policy, runs: control.NewRunHistory(),
		retries: &control.Retries{}, changed: make(chan string, wakes),
		viewed: newViewHistory(),
	}
	if config.SecretFiles != "" {
		server.files = &secretfile.Store{Dir: config.SecretFiles}
	}
	records, err := log.ReadBatch(0, 0, 0)
	if err != nil {
		log.Close()
		return nil, fmt.Errorf("recover goals: %w", err)
	}
	events := make([]control.Event, 0, len(records))
	for _, record := range records {
		events = append(events, record.Event)
	}
	server.epoch = control.CurrentEpoch(events)
	server.recoverGoals(events)
	server.viewed.take(events)
	return server, nil
}

func (s *Server) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.log == nil {
		return nil
	}
	err := s.log.Close()
	s.log = nil
	return err
}

// World returns the current projection, as of the last recorded observation.
func (s *Server) World() control.World { return s.projector.World() }

// View returns the world as it is judged now, with every goal that shapes it.
//
// Readiness runs out by itself, and the projection only moves when something is
// recorded. An answer to "what is serving" read from it directly would go on
// naming an instance for as long as nothing else happened.
func (s *Server) View() control.World {
	world := s.projector.World().At(time.Now()).WithGoals(s.sharing()).WithPolicy(s.policy).WithRetries(s.retries)
	world.Epoch = s.epoch
	return world
}

// Goals returns the accepted goals, ordered by id. They are copies, so what a
// caller does with them cannot change what is being driven.
func (s *Server) Goals() []control.Goal {
	s.mu.Lock()
	defer s.mu.Unlock()
	goals := make([]control.Goal, 0, len(s.goals))
	for _, goal := range s.goals {
		goals = append(goals, goal.Clone())
	}
	sort.Slice(goals, func(i, j int) bool { return goals[i].ID < goals[j].ID })
	return goals
}

// Reconcile drives one accepted goal toward convergence using the supplied
// executor and probers.
//
// The lease manager is shared across reconciliations, so two goals that touch
// the same allocation cannot interleave even when driven concurrently.
func (s *Server) Reconcile(goalID string, executor control.Executor, probers ...control.Prober) error {
	return s.ReconcileContext(context.Background(), goalID, executor, probers...)
}

// ReconcileContext is Reconcile for a goal that may be driven only until the context
// ends. It may be called for several goals at the same time, each with an executor of
// its own, and not twice for one.
func (s *Server) ReconcileContext(ctx context.Context, goalID string, executor control.Executor, probers ...control.Prober) error {
	s.mu.Lock()
	goal, ok := s.goals[goalID]
	leaving := s.leaving[goalID]
	s.mu.Unlock()
	if !ok {
		return fmt.Errorf("goal %q was never accepted", goalID)
	}
	if err := s.sole(); err != nil {
		return err
	}

	engine := s.engine(executor, probers)
	engine.Context = ctx
	engine.Standing = func() error {
		if err := s.Superseded(); err != nil {
			return err
		}
		return s.stands(goal, leaving)
	}
	driven := goal.Clone()
	if leaving {
		driven = driven.Leaving()
	}
	err := engine.Run(driven, s.maxRounds)
	if err == nil && leaving {
		err = s.gone(goal)
	}
	// Witness whatever history now exists, including when the run failed: the
	// events recorded before the failure are still history worth anchoring.
	if anchorErr := s.witnessHead(); anchorErr != nil && err == nil {
		err = anchorErr
	}
	return err
}

// stands reports how a goal changed since it was picked up to be driven. One
// that was submitted again as it was, has not.
func (s *Server) stands(goal control.Goal, leaving bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.unchanged(goal, leaving)
}

// unchanged is stands for a caller that holds the mutex.
func (s *Server) unchanged(goal control.Goal, leaving bool) error {
	current, driven := s.goals[goal.ID]
	if !driven {
		return &control.GoalChanged{GoalID: goal.ID, How: "withdrawn"}
	}
	if !current.Equal(goal) || s.leaving[goal.ID] && !leaving {
		return &control.GoalChanged{GoalID: goal.ID, How: "replaced"}
	}
	if leaving && !s.leaving[goal.ID] {
		return &control.GoalChanged{GoalID: goal.ID, How: "brought back"}
	}
	return nil
}

func (s *Server) engine(executor control.Executor, probers []control.Prober) *control.Engine {
	engine := control.NewEngineWith(executor, s.projector, s.agents...).WithClock(s.clock)
	engine.Kernel = control.Kernel{Policy: s.policy}
	engine.Leases = s.leases
	engine.Runs = s.runs
	engine.Retries = s.retries
	engine.Turn = &s.turn
	engine.Goals = s.sharing
	engine.RecordStatus, engine.Epoch = true, s.epoch
	engine.WithEventSink(s.log)
	if len(probers) > 0 {
		engine.WithProbers(probers...)
	}
	return engine
}

// Measure re-measures the readiness of every accepted goal's workloads without
// acting on it.
//
// Readiness is perishable, so a server that has been down remembers workloads
// as lapsed that are in fact serving. Service endpoints are built from what is
// ready across all goals, and reconciling the first goal before the others had
// been measured would withdraw their endpoints until their turn came.
func (s *Server) Measure(probers func() control.Prober) error {
	var failures []error
	for _, goal := range s.Goals() {
		if err := s.engine(nil, []control.Prober{probers()}).MeasureReadiness(goal); err != nil {
			failures = append(failures, fmt.Errorf("measure goal %q: %w", goal.ID, err))
		}
	}
	if err := s.witnessHead(); err != nil {
		failures = append(failures, err)
	}
	return errors.Join(failures...)
}

// sole reports an error if another server is in charge: a node said so, or somebody
// else is witnessing the same anchor.
//
// Checked before acting rather than only when recording. Two servers that both
// believe they are in charge will issue different instructions to the same
// nodes, and finding that out after the instructions have been carried out is
// too late.
func (s *Server) sole() error {
	if err := s.Superseded(); err != nil {
		return err
	}
	if s.anchor == nil {
		return nil
	}
	return s.anchor.Contended()
}

// witnessHead records the current chain head in the external anchor.
func (s *Server) witnessHead() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.witness()
}

// witness is witnessHead for a caller that holds the mutex. Goals are driven side by
// side, and an anchor does not go backwards: reading the head and witnessing it is one
// step, or a slower goal would come with the head from before a faster one's.
func (s *Server) witness() error {
	if s.anchor == nil || s.log == nil {
		return nil
	}
	head := s.log.Head()
	if head.Hash == "" {
		return nil
	}
	return s.anchor.Witness(head.Sequence, head.Hash)
}

// Rebuild recomputes the world from durable history. It proves the projection
// really is a function of the log rather than of accumulated in-memory state.
func (s *Server) Rebuild() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.log == nil {
		return fmt.Errorf("event log is closed")
	}
	return s.projector.Rebuild(s.log)
}

// History returns the durable event records.
func (s *Server) History() []eventlog.Record {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.log == nil {
		return nil
	}
	return s.log.Records()
}

// MaxRecordBatch bounds how many records one replication request returns.
//
// The follower's response reader is bounded, so an unbounded batch would be
// truncated mid-record and the chain would fail to derive rather than fail to
// arrive — a confusing way to report "the log is long". Batching makes catching
// up a loop instead of one large transfer.
const MaxRecordBatch = 500

// Records returns hashed records after a sequence, for a follower catching up.
//
// Hashes travel with the events on purpose. A follower re-derives every hash
// against its own chain and compares, which is what makes agreement mean it
// computed the same history rather than that it faithfully copied whatever it
// was sent. Sending bare events would make that check impossible.
//
// The read is bounded at the store: a caught-up follower's poll costs one
// indexed query, not a decode of the whole log every few seconds forever.
func (s *Server) Records(after uint64, limit int) []eventlog.Record {
	records, _ := s.readBatch(after, limit)
	return records
}

func (s *Server) readBatch(after uint64, limit int) ([]eventlog.Record, error) {
	if limit <= 0 || limit > MaxRecordBatch {
		limit = MaxRecordBatch
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.log == nil {
		return nil, fmt.Errorf("event log is closed")
	}
	return s.log.ReadBatch(after, limit, operatorapi.MaxRequestBody)
}

// Events returns the recorded control events in order.
func (s *Server) Events() []control.Event {
	records := s.History()
	events := make([]control.Event, 0, len(records))
	for _, record := range records {
		events = append(events, record.Event)
	}
	return events
}

// Approve records a signed operator decision.
//
// The signature is verified before anything is written, so an unauthenticated
// grant never reaches the log or the world. This is the only path by which
// authority enters the system from outside: every other input is either an
// observation of a fact or an agent proposal, and neither can authorize
// public exposure, data destruction, or a mutating tool grant.
func (s *Server) Approve(signed control.SignedApproval) (control.ApprovalGrant, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	grant, err := control.VerifyApproval(signed, s.operatorKeys, time.Now())
	if err != nil {
		return control.ApprovalGrant{}, err
	}
	// The goal must already exist. Approving something not yet submitted would
	// let an operator pre-authorize a goal whose contents they have not seen.
	goal, known := s.goals[grant.GoalID]
	if held, suspended := s.suspended[grant.GoalID]; suspended && !known && grant.Scope == control.ScopeRemoveGoal {
		// One that cannot be driven can still be ended.
		goal, known = held.goal, true
	}
	if !known {
		return control.ApprovalGrant{}, fmt.Errorf(
			"goal %q has not been submitted; approve it after submitting", grant.GoalID)
	}
	// What was approved is one version of the goal. Whoever signed this has not seen
	// what the goal says since.
	if grant.Generation != goal.Generation {
		return control.ApprovalGrant{}, fmt.Errorf(
			"the approval is for generation %d of goal %q, which is at generation %d now; look at it and approve it again",
			grant.Generation, grant.GoalID, goal.Generation)
	}
	if err := control.CheckRegrant(s.projector.World().Approvals[grant.ID], grant); err != nil {
		return control.ApprovalGrant{}, err
	}
	evidence := grant.Evidence()
	if grant.Scope == "rollback" {
		if grant.Subject != goal.Effective().Workload.Image {
			return control.ApprovalGrant{}, fmt.Errorf("rollback subject must match the submitted image")
		}
		evidence.Observed["rollback_workload"] = goal.Workload.Name
	}
	if grant.Scope == control.ScopeInitStep {
		evidence.Observed["init_workload"] = goal.Workload.Name
	}
	if err := s.recordDecision(grant, evidence, "approval granted"); err != nil {
		return control.ApprovalGrant{}, err
	}
	return grant, nil
}

// recordDecision appends an operator decision to durable history, then applies
// it to the projection.
//
// Order matters: a projection updated without a durable record would vanish on
// restart, silently withdrawing an authorization the operator was told had been
// granted.
func (s *Server) recordDecision(grant control.ApprovalGrant, evidence control.Evidence,
	message string) error {

	defer s.announce(grant.GoalID)
	return s.appendObservation("operator:"+grant.IssuedBy, grant.GoalID, grant.ID,
		message+": "+grant.Scope, evidence)
}

// appendObservation validates a control-plane observation against the
// projection before making the decision durable or visible.
//
// Order matters: a projection updated without a durable record would vanish on
// restart, silently withdrawing a decision the operator was told had taken
// effect. Every such change goes through here so none of them can acquire a
// different durability story by accident.
//
// The actor is passed whole rather than assembled here, because these are not
// all operators: a reachability observation is the controller reporting on its
// own transport, and attributing it to a person would put a decision nobody
// made into the audit trail.
func (s *Server) appendObservation(actor, goalID, target, message string,
	evidence control.Evidence) error {

	if s.log == nil {
		return fmt.Errorf("event log is closed")
	}
	if err := s.sole(); err != nil {
		return err
	}
	return s.projector.ProjectWithRecord(evidence, func(uint64) error {
		// AppendNext rather than NextSequence and Append: reconciliation writes to
		// the same log without holding s.mu, and the two-step form let an operator
		// write and an engine write claim one sequence between them.
		if _, err := s.log.AppendNext(control.Event{
			At:   evidence.ObservedAt,
			Type: control.EventObservationRecorded, Actor: actor,
			GoalID: goalID, Target: target, Kind: evidence.Kind,
			Message: message, Evidence: &evidence,
		}); err != nil {
			return fmt.Errorf("record observation: %w", err)
		}
		// Witnessed inline rather than through witnessHead, because callers already
		// hold the mutex. An operator decision is exactly the kind of history worth
		// anchoring: it is what authorizes public exposure and destroying data.
		if err := s.witness(); err != nil {
			return fmt.Errorf("witness operator decision: %w", err)
		}
		return nil
	})
}

// Revoke withdraws a grant before it expires.
//
// Revocation is authenticated the same way granting is: withdrawing another
// operator's approval is as consequential as issuing one, and an unauthenticated
// revoke would be a denial-of-service on every gated action.
func (s *Server) Revoke(signed control.SignedApproval) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	grant, err := control.VerifyApproval(signed, s.operatorKeys, time.Now())
	if err != nil {
		return err
	}
	if _, known := s.projector.World().Approvals[grant.ID]; !known {
		return fmt.Errorf("approval %q was never granted", grant.ID)
	}
	return s.recordDecision(grant, control.Evidence{
		Kind: control.EvidenceApprovalRevoked, Target: grant.ID,
		Source:     "operator:" + grant.IssuedBy,
		ObservedAt: control.RevocationTime(grant, time.Now()),
		Observed: map[string]string{
			"goal": grant.GoalID, "scope": grant.Scope,
			"revoked_by": grant.IssuedBy, "reason": grant.Reason,
		},
	}, "approval revoked")
}

// Cordon takes a node out of service on an operator's instruction.
//
// The remediation agent already cordons a node it has observed to be failing,
// which covers the unplanned case. This covers the other one: a machine an
// operator is about to open up, where nothing is wrong yet and nothing will
// observe a reason to stop scheduling onto it until something goes wrong.
//
// Authority comes from the request signature the API already verified, the same
// way a submitted goal's does. A separate signature over the cordon itself would
// only matter if the kernel re-checked it later, and it does not: the durable
// artifact is the evidence, and the hash chain is what protects that.
func (s *Server) Cordon(nodeID, reason, operator string) error {
	return s.setCordon(nodeID, reason, operator, true)
}

// Uncordon returns a node to service.
func (s *Server) Uncordon(nodeID, operator string) error {
	return s.setCordon(nodeID, "", operator, false)
}

// maxReason bounds an operator's free-text reason. A cordon's is stored
// twice in one record, as the message and as evidence, and a single record
// larger than a follower's read limit would stall replication permanently: the
// follower can neither read past it nor skip it.
const maxReason = 512

func (s *Server) setCordon(nodeID, reason, operator string, cordoned bool) error {
	if nodeID == "" {
		return fmt.Errorf("a node is required")
	}
	if len(reason) > maxReason {
		return fmt.Errorf("cordon reason is %d bytes; keep it under %d", len(reason), maxReason)
	}
	if operator == "" {
		return fmt.Errorf("an operator is required")
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	// Checked against the projection rather than accepted blindly, so a typo
	// becomes a refusal instead of a cordon on a node that does not exist and
	// an operator who believes a machine is out of service when it is not.
	if _, known := s.projector.World().Nodes[nodeID]; !known {
		return fmt.Errorf("node %q is not in the observed world", nodeID)
	}

	kind, message := control.EvidenceNodeCordoned, "node cordoned"
	if !cordoned {
		kind, message = control.EvidenceNodeUncordoned, "node returned to service"
	}
	evidence := control.Evidence{
		Kind: kind, Target: nodeID, Source: "operator:" + operator,
		ObservedAt: time.Now().UTC(),
		Observed:   map[string]string{"node": nodeID, "reason": reason},
	}
	if reason != "" {
		message += ": " + reason
	}
	return s.appendObservation("operator:"+operator, "", nodeID, message, evidence)
}

// ObserveNodes records which nodes the control plane can currently reach.
//
// Node health was previously a fact nobody ever updated: it came from the
// scenario file and stayed there, so a node that died kept attracting
// placements and the remediation agent's first rung could never fire. The
// server already knows which nodes hold a connection; this is what turns that
// into evidence the world is built from.
//
// Evidence is recorded only when reachability changes. A tick that observes the
// same thing as the last one has learned nothing, and appending it every few
// seconds would grow the log with the age of the cluster rather than with its
// activity.
//
// Unreachable stops new placement and nothing more. It is not read as the
// workloads there having stopped: a partitioned node keeps running what it was
// told to run, and relocating on silence is how one workload becomes two.
// Moving anything off it still requires reaching it, or an operator.
func (s *Server) ObserveNodes(connected []string) error {
	sessions := make(map[string]uint64, len(connected))
	s.mu.Lock()
	for _, id := range connected {
		sessions[id] = s.sessions[id]
	}
	s.mu.Unlock()
	return s.ObserveSessions(sessions)
}

// ObserveSessions is ObserveNodes for a caller that can tell one connection
// from the next.
//
// A node can restart between two looks and be connected at both. It then no
// longer has the service names and firewall rules it reported, so a new session
// is recorded even if the node was never seen to be away.
func (s *Server) ObserveSessions(sessions map[string]uint64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	world := s.projector.World()

	ids := make([]string, 0, len(world.Nodes))
	for id := range world.Nodes {
		ids = append(ids, id)
	}
	// Sorted so a tick that changes several nodes records them in a stable
	// order, and a rebuilt projection matches the live one exactly.
	sort.Strings(ids)

	for _, id := range ids {
		healthy := world.Nodes[id].Healthy
		session, connected := sessions[id]
		if healthy == connected && (!connected || session == s.sessions[id]) {
			continue
		}
		kind, message := control.EvidenceNodeUnreachable, "node stopped answering"
		if connected {
			kind, message = control.EvidenceNodeReachable, "node is answering again"
			if healthy {
				message = "node opened a new session"
			}
		}
		evidence := control.Evidence{
			Kind: kind, Target: id, Source: "controller",
			ObservedAt: time.Now().UTC(),
			Observed:   map[string]string{"node": id},
		}
		if key := s.nodeKeys[id]; connected && len(key) == ed25519.PublicKeySize {
			evidence.Observed["identity"] = base64.StdEncoding.EncodeToString(key)
		}
		if err := s.appendObservation("controller", "", id, message, evidence); err != nil {
			return err
		}
		if connected {
			s.sessions[id] = session
		}
	}
	return nil
}

// Evacuation reports what draining a node would cost an operator, without
// changing anything. Cordoning stops new work arriving; this says what is still
// there and which of it holds data that cannot simply be recreated elsewhere.
func (s *Server) Evacuation(nodeID string) control.NodeEvacuation {
	return control.PlanEvacuation(s.View(), nodeID)
}

// OperatorKeys returns the public keys permitted to sign operator statements.
//
// A copy is returned so a caller cannot widen the server's trust by mutating
// the map it was handed. The server holds public keys only and can never sign
// an operator decision itself.
func (s *Server) OperatorKeys() map[string]ed25519.PublicKey {
	s.mu.Lock()
	defer s.mu.Unlock()
	keys := make(map[string]ed25519.PublicKey, len(s.operatorKeys))
	for id, key := range s.operatorKeys {
		keys[id] = key
	}
	return keys
}

// Approvals reports operator decisions, live ones first.
//
// Expired and revoked grants are included rather than hidden. An operator
// asking "is this approved" is often really asking "was it, and what happened",
// and an empty answer cannot distinguish never-granted from lapsed.
func (s *Server) Approvals() []control.Approval {
	s.mu.Lock()
	defer s.mu.Unlock()

	world := s.projector.World()
	now := world.Now()
	approvals := make([]control.Approval, 0, len(world.Approvals))
	for _, approval := range world.Approvals {
		approvals = append(approvals, *approval)
	}
	sort.Slice(approvals, func(i, j int) bool {
		live, other := approvals[i].Valid(now), approvals[j].Valid(now)
		if live != other {
			return live
		}
		if !approvals[i].IssuedAt.Equal(approvals[j].IssuedAt) {
			return approvals[i].IssuedAt.After(approvals[j].IssuedAt)
		}
		return approvals[i].ID < approvals[j].ID
	})
	return approvals
}

// HistoryQuery narrows recorded history to what an operator asked about.
//
// Every field is an optional filter, and an empty query returns everything.
// The zero value therefore behaves exactly as the unfiltered History call it
// generalizes.
type HistoryQuery struct {
	GoalID string
	Target string
	// Kind matches either an event type or an evidence kind, because an
	// operator asking about "approval.granted" should not have to know which of
	// the two it is.
	Kind string
	// Since and Until bound the window.
	Since time.Time
	Until time.Time
	// Limit caps the result, keeping the most recent entries. Zero means all.
	Limit int
}

// Query returns recorded events matching a query, oldest first.
//
// This exists because History returns the entire log, which stops being usable
// on the first day a cluster is busy. It scans rather than indexes: the log is
// the authority, and an index that could disagree with it would be worse than a
// scan that cannot.
func (s *Server) Query(query HistoryQuery) []control.Event {
	events, _ := s.query(query)
	return events
}

func (s *Server) query(query HistoryQuery) ([]control.Event, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.log == nil {
		return nil, fmt.Errorf("event log is closed")
	}
	events, err := s.log.ReplayEvents()
	if err != nil {
		return nil, err
	}
	return query.Apply(events), nil
}

// Apply filters events to those matching the query, oldest first, and caps the
// result at the query's limit.
//
// It is exported because the CLI answers `a4s history` straight from an event
// log file rather than through a running server. Both paths run this function,
// which is what keeps them from drifting into answering the same question
// differently.
func (q HistoryQuery) Apply(events []control.Event) []control.Event {
	var matched []control.Event
	for _, event := range events {
		if q.Matches(event) {
			matched = append(matched, event)
		}
	}
	if q.Limit > 0 && len(matched) > q.Limit {
		matched = matched[len(matched)-q.Limit:]
	}
	return matched
}

// Matches reports whether one event satisfies every filter in the query.
func (q HistoryQuery) Matches(event control.Event) bool {
	if q.GoalID != "" && event.GoalID != q.GoalID {
		return false
	}
	if q.Target != "" && event.Target != q.Target {
		// Evidence often names the target the event itself does not, so an
		// operator searching for an allocation finds its observations too.
		if event.Evidence == nil || event.Evidence.Target != q.Target {
			return false
		}
	}
	if q.Kind != "" && string(event.Type) != q.Kind && event.Kind != q.Kind {
		return false
	}
	if !q.Since.IsZero() && event.At.Before(q.Since) {
		return false
	}
	if !q.Until.IsZero() && event.At.After(q.Until) {
		return false
	}
	return true
}

// Explain reconstructs why a target is in its current state from durable
// history. It reads the log and mutates nothing.
func (s *Server) Explain(target string) control.Explanation {
	return control.Explain(s.Events(), target)
}

// Diagnose explains why a goal is not converging. The diagnoser holds no
// capability grants, so this is safe to run at any time.
func (s *Server) Diagnose(goalID string, diagnoser control.Diagnoser) control.Diagnosis {
	if diagnoser == nil {
		diagnoser = control.LogDiagnoser{}
	}
	return diagnoser.Diagnose(goalID, s.Events(), s.View())
}

// Plan reports what reconciliation would do to the current world without
// touching anything.
func (s *Server) Plan(goalID string) (control.Plan, error) {
	s.mu.Lock()
	goal, ok := s.goals[goalID]
	if s.leaving[goalID] {
		goal = goal.Leaving()
	}
	s.mu.Unlock()
	if !ok {
		return control.Plan{}, fmt.Errorf("goal %q was never accepted", goalID)
	}
	// The same policy reconciliation runs under. A plan authorized under looser
	// rules than execution would predict work the kernel then refuses, which is
	// the one thing a dry run must never do.
	return control.DryRun(control.Kernel{Policy: s.policy},
		s.View(), goal.Clone(), s.agents...), nil
}

// Directory reports which endpoints are currently serving each workload. It is
// derived from verified evidence, so a service resolves only to instances that
// were actually observed serving.
func (s *Server) Directory() map[string]control.Service {
	return control.BuildDirectory(s.View(), s.workloadPorts())
}

// RouteSnapshots resolves every published route to its serving endpoints. This
// is the complete, atomic input a gateway consumes.
// ServiceZone renders the names one node's resolver should answer.
//
// It is built from the same directory the gateway consumes, so a name resolves
// exactly when the route layer would route it. Deriving the two independently
// would let them disagree, and a name resolving to an instance the gateway
// will not serve is worse than one that does not resolve.
func (s *Server) ServiceZone(nodeID string) control.ServiceZone {
	return s.View().ServiceZone(nodeID)
}

// RouteSnapshots resolves every route to its serving endpoints, weighted by any
// canary the owning goal declares.
//
// The goals are passed in so a canary's traffic share is computed from the same
// accepted goal the rollout is working toward. Weights are the kernel's
// arithmetic over observed readiness; no agent supplies them.
func (s *Server) RouteSnapshots() []control.RouteSnapshot {
	return control.BuildWeightedRouteSnapshots(
		s.View(), s.workloadPorts(), s.sharing())
}

// StaleRoutes reports routes with no healthy endpoint, which is what an
// operator needs when a hostname stops resolving.
func (s *Server) StaleRoutes() []string {
	world := s.View()
	return control.StaleAfter(world, s.workloadPorts(), world.Now())
}

// workloadPorts derives dialable ports from the goals behind what is running.
func (s *Server) workloadPorts() map[string]int {
	return control.WorkloadPorts(s.sharing())
}

// Status summarizes the server for an operator.
type Status struct {
	Revision uint64 `json:"revision"`
	// ObservedAt is when the last observation was recorded, not the time this
	// status was asked for.
	ObservedAt time.Time `json:"observed_at"`
	Goals      int       `json:"goals"`
	// Suspended counts goals that are recorded but no longer valid to drive.
	Suspended   int    `json:"suspended,omitempty"`
	Nodes       int    `json:"nodes"`
	Allocations int    `json:"allocations"`
	Routes      int    `json:"routes"`
	Events      uint64 `json:"events"`
	// The autonomy safeguards, counted so an operator can see them working.
	// Each of these makes a cluster deliberately slower or smaller, and a brake
	// nobody can see is indistinguishable from a fault: without these numbers,
	// "why is nothing happening" has no answer short of reading the log.
	//
	// Schedulable is reported alongside Nodes rather than instead of it,
	// because the gap between the two is the whole point.
	Schedulable int `json:"schedulable"`
	// Connected counts the nodes that are connected now, which history does not say.
	Connected int `json:"connected"`
	Cordoned  int `json:"cordoned"`
	// Disruptions counts disruptive actions inside the governor's window.
	Disruptions int `json:"disruptions"`
	// BackingOff counts targets that may not be recreated yet.
	BackingOff int `json:"backing_off"`
	// Abandoned counts copies that were given up on and that a lost node may
	// still be running.
	Abandoned int `json:"abandoned,omitempty"`
}

func (s *Server) Status() Status {
	world := s.View()
	observed := s.projector.World().ObservedAt
	s.mu.Lock()
	goals, suspended := len(s.goals), len(s.suspended)
	events := uint64(0)
	if s.log != nil {
		events = s.log.NextSequence() - 1
	}
	s.mu.Unlock()

	now := world.Now()
	schedulable, cordoned := 0, 0
	for _, node := range world.Nodes {
		if node.Schedulable() {
			schedulable++
		}
		if node.Cordoned {
			cordoned++
		}
	}
	backingOff := 0
	for _, state := range world.Backoff {
		if state.Active(now) {
			backingOff++
		}
	}
	return Status{
		Revision: world.Revision, ObservedAt: observed, Goals: goals, Suspended: suspended,
		Nodes: len(world.Nodes), Allocations: len(world.Allocations),
		Routes: len(world.Routes), Events: events,
		Schedulable: schedulable, Cordoned: cordoned,
		Disruptions: len(control.RecentDisruptions(world, now, control.DefaultDisruptionWindow)),
		BackingOff:  backingOff,
		Abandoned:   control.AbandonedCopies(world),
	}
}
