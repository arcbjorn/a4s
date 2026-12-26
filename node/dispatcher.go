package node

import (
	"context"
	"crypto/ed25519"
	"fmt"
	"sync"
	"time"

	"github.com/arcbjorn/a4s/control"
	"github.com/arcbjorn/a4s/internal/secretfile"
)

type Runtime interface {
	Execute(context.Context, control.Action) (control.Evidence, error)
	Close() error
}

// Launcher is a runtime that starts an allocation from the node's own record
// of it, rather than from what this process happens to remember. A node that is
// restarted between two of the server's actions still starts what was
// authorized.
type Launcher interface {
	Launch(context.Context, DesiredAllocation) (control.Evidence, error)
}

// InitLauncher is a runtime that can run the steps before a start. Like a start, that goes
// by the node's own record.
type InitLauncher interface {
	LaunchInit(context.Context, DesiredAllocation, control.InitAttempt) (control.Evidence, error)
}

// Restarter is a runtime that can start the process of an allocation again from the
// node's record of it.
type Restarter interface {
	Restart(context.Context, DesiredAllocation) (control.Evidence, error)
}

type DispatchResult struct {
	EnvelopeDigest string           `json:"envelope_digest"`
	Evidence       control.Evidence `json:"evidence"`
	// Attested carries the same evidence signed by this node's identity key. The
	// plain Evidence field remains for callers that already hold the node's
	// result locally; anything crossing to the control plane is trusted only
	// after the attestation verifies, so the two must agree.
	Attested *control.AttestedEvidence `json:"attested,omitempty"`
}

// DispatchResponse is the per-message reply. A rejected or failed action
// produces an error response rather than terminating the node, so one bad
// envelope cannot take the daemon down.
type DispatchResponse struct {
	EnvelopeID string          `json:"envelope_id"`
	Result     *DispatchResult `json:"result,omitempty"`
	Error      string          `json:"error,omitempty"`
}

type Ledger interface {
	Get(string) (DispatchResult, bool)
	Put(string, DispatchResult) error
}

type MemoryLedger struct {
	mu      sync.Mutex
	results map[string]DispatchResult
}

func NewMemoryLedger() *MemoryLedger {
	return &MemoryLedger{results: make(map[string]DispatchResult)}
}

func (l *MemoryLedger) Get(key string) (DispatchResult, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	result, ok := l.results[key]
	return result, ok
}

func (l *MemoryLedger) Put(key string, result DispatchResult) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if _, exists := l.results[key]; exists {
		return fmt.Errorf("idempotency key %q already stored", key)
	}
	l.results[key] = result
	return nil
}

type Dispatcher struct {
	NodeID  string
	Keys    map[string]ed25519.PublicKey
	Runtime Runtime
	Ledger  Ledger
	Now     func() time.Time
	// IdentityKey signs the evidence this node reports. It is the same key the
	// node proves possession of when it enrolls, so the server already trusts its
	// public half. Without it the node still executes, but its evidence carries
	// no attestation and a server requiring one will refuse it.
	IdentityKey ed25519.PrivateKey
	// Desired records server-authorized intent so the node can keep workloads
	// running while the server is unreachable. Optional: without it the node
	// stays purely reactive.
	Desired *DesiredState
	// Observer measures readiness where the workload runs. Optional: a node
	// without one refuses probes rather than answering them wrongly, which is
	// the difference between a control plane that knows it cannot measure and
	// one that believes nothing is ready.
	Observer control.ReadinessObserver
	// Images asks the registries. Optional, like the observer.
	Images ImageLookup
	// Jobs starts the copies that run once. A node without it refuses them,
	// because it would restart a job that has finished.
	Jobs *Jobs
	// Files keeps the encrypted files that come along with actions, so that the node can
	// open them again without the server. Nil means this node takes none.
	Files *secretfile.Store
	// turn admits one change at a time.
	turn sync.Mutex
	mu   sync.Mutex
	// leases records the last accepted lease per target so the node can refuse
	// an envelope that contradicts a live claim. Guarded by mu.
	leases map[string]heldLease
	// working holds the idempotency keys of what is under way. Guarded by mu.
	working map[string]chan struct{}
}

type heldLease struct {
	leaseID   string
	goalID    string
	revision  uint64
	expiresAt time.Time
}

// apart lists what is carried out beside everything else. An image is pulled into the
// content store, which takes several at a time, and changes no copy. The rest are changes
// to copies, their networks and their data, and those go one after another.
var apart = map[control.ActionKind]bool{
	control.ActionPullImage: true,
}

// begin waits until nobody else works under the same key, so that a repeated action
// finds the result of the first one in the ledger and does not run beside it.
func (d *Dispatcher) begin(ctx context.Context, key string) (end func(), err error) {
	for {
		d.mu.Lock()
		under, busy := d.working[key]
		if !busy {
			if d.working == nil {
				d.working = make(map[string]chan struct{})
			}
			done := make(chan struct{})
			d.working[key] = done
			d.mu.Unlock()
			return func() {
				d.mu.Lock()
				defer d.mu.Unlock()
				delete(d.working, key)
				close(done)
			}, nil
		}
		d.mu.Unlock()
		select {
		case <-under:
		case <-ctx.Done():
			return nil, fmt.Errorf("the same action is under way: %w", context.Cause(ctx))
		}
	}
}

// Dispatch carries out one signed action. It may be called for several at a time:
// measurements and image pulls run beside a change, and changes wait for each other.
func (d *Dispatcher) Dispatch(ctx context.Context, signed SignedAction) (DispatchResult, error) {
	if d.Runtime == nil || d.Ledger == nil || d.Now == nil {
		return DispatchResult{}, fmt.Errorf("dispatcher is not initialized")
	}
	envelope, _, err := Verify(signed, d.Keys, d.NodeID, d.Now().UTC())
	if err != nil {
		return DispatchResult{}, err
	}
	// A readiness probe is answered before the ledger is consulted, and never
	// written to it.
	//
	// The ledger exists to return the stored result of work already performed,
	// which is right for a mutation and exactly wrong for a measurement: a
	// cached readiness is a stale readiness, and the whole reason readiness
	// expires is that a remembered one must not satisfy a goal. It takes no
	// lease either, because measuring conflicts with nothing.
	if envelope.Action.Kind == control.ActionProbeReadiness {
		return d.probe(envelope)
	}
	// What a registry has is a measurement as well.
	if envelope.Action.Kind == control.ActionLookupImage {
		return d.lookupImage(ctx, envelope.Action)
	}
	// Deduplicate on the work being authorized rather than on the exact
	// envelope, so a legitimate retry is recognized while a key reused for
	// different work is still refused.
	digest, err := WorkDigest(envelope)
	if err != nil {
		return DispatchResult{}, err
	}
	key := envelope.IdempotencyKey
	end, err := d.begin(ctx, key)
	if err != nil {
		return DispatchResult{}, err
	}
	defer end()
	if !apart[envelope.Action.Kind] {
		d.turn.Lock()
		defer d.turn.Unlock()
	}
	if previous, ok := d.Ledger.Get(key); ok {
		if previous.EnvelopeDigest != digest {
			return DispatchResult{}, fmt.Errorf("idempotency key %q was reused for a different envelope", key)
		}
		return previous, nil
	}
	// The action before this one may have been sent over a session that has ended since, so
	// it was not waited for there. Whoever sent this one has given it up by now.
	if now := d.Now().UTC(); !now.Before(envelope.ExpiresAt) {
		return DispatchResult{}, fmt.Errorf("envelope expired at %s, while it waited for another action", envelope.ExpiresAt.UTC().Format(time.RFC3339))
	}
	// A node cannot see the controller's lease table, but it can refuse an
	// envelope that contradicts one it already accepted for the same target.
	// This is a local backstop against a controller that lost track of its own
	// leases, not a replacement for kernel-side exclusion.
	if err := d.checkLease(envelope); err != nil {
		return DispatchResult{}, err
	}
	// The id in an action is that of a slot. Whatever is in that slot now has to be the
	// copy that was meant.
	if evidence, gone := d.gone(envelope.Action); gone {
		attested, err := d.attest(evidence)
		if err != nil {
			return DispatchResult{}, err
		}
		result := DispatchResult{EnvelopeDigest: digest, Evidence: evidence, Attested: attested}
		return result, d.Ledger.Put(key, result)
	}
	if err := d.checkCopy(ctx, envelope.Action); err != nil {
		return DispatchResult{}, err
	}
	// Intent that removes or stops a workload is narrowed before the mutation
	// runs. The supervisor reconciles concurrently and without this lock, so
	// recording a stop only after it completed left a window in which a
	// supervision pass saw the task exit, still found it desired running, and
	// restarted it: the server got stopped evidence for a container that kept
	// running and that nothing would stop again.
	if err := d.narrowDesired(envelope.Action); err != nil {
		return DispatchResult{}, err
	}
	if err := d.keepFile(envelope.Action, signed.File); err != nil {
		return DispatchResult{}, err
	}
	evidence, err := d.execute(ctx, envelope.Action)
	if err != nil {
		return DispatchResult{}, err
	}
	// The node stamps its own identity and observation time. A runtime adapter
	// reports what it did; only the node knows where it happened.
	evidence = d.attribute(evidence, envelope.Action)
	// Attest after attribution, never before: the signature has to cover the
	// node id and observation time the projection will act on, or those fields
	// could be edited in transit while the signature still verified.
	attested, err := d.attest(evidence)
	if err != nil {
		return DispatchResult{}, err
	}
	// Intent that adds or starts a workload is widened only after the mutation
	// succeeded, so the node never supervises a workload the runtime failed to
	// create.
	if err := d.widenDesired(envelope.Action, evidence); err != nil {
		return DispatchResult{}, err
	}
	d.noteLease(envelope)
	result := DispatchResult{EnvelopeDigest: digest, Evidence: evidence, Attested: attested}
	if err := d.Ledger.Put(key, result); err != nil {
		return DispatchResult{}, err
	}
	return result, nil
}

// keepFile stores the encrypted file that came along with an action, if it is the one the
// action names.
func (d *Dispatcher) keepFile(action control.Action, file []byte) error {
	if len(file) == 0 {
		return nil
	}
	if control.SecretFileVersion(file) != action.SecretFile() {
		return fmt.Errorf("action %q came with another file than it names", action.ID)
	}
	if d.Files == nil {
		return fmt.Errorf("this node takes no secret files")
	}
	_, err := d.Files.Put(file)
	return err
}

// execute runs one authorized action. A start goes by the node's record.
func (d *Dispatcher) execute(ctx context.Context, action control.Action) (control.Evidence, error) {
	launcher, ok := d.Runtime.(Launcher)
	if action.Job != nil && (d.Jobs == nil || d.Desired == nil || !ok) {
		return control.Evidence{}, fmt.Errorf("this node cannot run jobs")
	}
	if action.Kind == control.ActionStartInit {
		steps, able := d.Runtime.(InitLauncher)
		if !able || d.Desired == nil || action.Init == nil {
			return control.Evidence{}, fmt.Errorf("this node cannot run init steps")
		}
		entry, known := d.Desired.Get(action.Target)
		if !known {
			return control.Evidence{}, fmt.Errorf("allocation %q was never created on this node", action.Target)
		}
		return steps.LaunchInit(ctx, entry, *action.Init)
	}
	if action.Group != nil && d.Desired == nil {
		return control.Evidence{}, fmt.Errorf("this node keeps no record that several containers could be started from")
	}
	if action.Kind == control.ActionRestartAllocation {
		return d.restart(ctx, action)
	}
	if action.Kind != control.ActionStartAllocation || d.Desired == nil || !ok {
		return d.Runtime.Execute(ctx, action)
	}
	entry, known := d.Desired.Get(action.Target)
	if !known {
		return control.Evidence{}, fmt.Errorf("allocation %q was never created on this node", action.Target)
	}
	if entry.Job {
		if d.Jobs == nil {
			return control.Evidence{}, fmt.Errorf("this node cannot run jobs")
		}
		return d.Jobs.Start(ctx, launcher, entry.ID)
	}
	return launcher.Launch(ctx, entry)
}

// gone answers what takes away a copy that is not here any more, because another one is in
// its slot. That is done already, and the one that is there is left alone.
//
// Refusing it instead would leave a server without a way to be rid of the copy: every step of
// its removal would fail.
func (d *Dispatcher) gone(action control.Action) (control.Evidence, bool) {
	if d.Desired == nil || action.UID == "" {
		return control.Evidence{}, false
	}
	entry, known := d.Desired.Get(action.Target)
	if !known || entry.UID == "" || entry.UID == action.UID {
		return control.Evidence{}, false
	}
	evidence := control.Evidence{Target: action.Target, Observed: map[string]string{"uid": action.UID, "in_its_place": entry.UID}}
	switch action.Kind {
	case control.ActionStopAllocation:
		evidence.Kind, evidence.Observed["already_gone"] = control.EvidenceAllocationStopped, "true"
	case control.ActionDeleteAllocation:
		evidence.Kind, evidence.Observed["deleted"] = control.EvidenceAllocationDeleted, "false"
	case control.ActionDetachVolume:
		if action.Volume == nil {
			return control.Evidence{}, false
		}
		// The volume stays with the copy that is there, which holds it under the same id.
		evidence.Kind, evidence.Target = control.EvidenceVolumeDetached, action.Volume.Name
		evidence.Observed["allocation"], evidence.Observed["released"] = action.Target, "false"
	default:
		return control.Evidence{}, false
	}
	return d.attribute(evidence, action), true
}

// checkCopy compares the copy an action names with the one this node has under that id.
//
// A copy from before copies had a uid is taken for the one that is meant, and so is any
// copy for an action that names none.
//
// A create for a slot in which another copy runs is what a server asks for whose history was
// lost and restored from a backup: it does not know that copy. If it asks for the same thing
// that runs, the copy is taken over as it is. Otherwise it makes room, unless it holds data:
// then somebody has to look first, because nobody can say what it has written. The copy of a
// job is taken over only for the run that it was made for, which it must not do twice. For
// any other it makes room once it has ended.
func (d *Dispatcher) checkCopy(ctx context.Context, action control.Action) error {
	if d.Desired == nil || action.UID == "" {
		return nil
	}
	entry, known := d.Desired.Get(action.Target)
	if !known || entry.UID == "" || entry.UID == action.UID {
		return nil
	}
	if action.Kind != control.ActionCreateAllocation {
		return fmt.Errorf("%s is about copy %s of %q, and this node has copy %s", action.Kind, action.UID, action.Target, entry.UID)
	}
	switch {
	case entry.ranFor(action):
		return nil
	case entry.Job && entry.Launched && entry.Exit == nil:
		return fmt.Errorf("copy %s of job %q may still be running here, and the server does not know it; it is left to end", entry.UID, action.Target)
	case entry.Job:
		// It has ended, or never began. What it did belongs to another run than the one that
		// is asked for, so it is no copy to take over.
	case !entry.Running, entry.asksFor(action):
		return nil
	case len(entry.Volumes) > 0:
		return fmt.Errorf("copy %s of %q runs here, and the server does not know it; it holds data, so it is not replaced; "+
			"submit the goal that it was made from, and it is taken over", entry.UID, action.Target)
	}
	if err := d.Desired.SetRunning(action.Target, false); err != nil {
		return err
	}
	for _, kind := range []control.ActionKind{control.ActionStopAllocation, control.ActionDeleteAllocation} {
		if _, err := d.Runtime.Execute(ctx, control.Action{Kind: kind, Target: action.Target, Workload: entry.Workload}); err != nil {
			return fmt.Errorf("make room for %q: %w", action.Target, err)
		}
	}
	return d.Desired.Forget(action.Target)
}

// ranFor reports whether this copy of a job was started already for the run that a create
// action is about.
func (d DesiredAllocation) ranFor(action control.Action) bool {
	return d.Job && d.Launched && action.Job != nil && d.Generation != "" &&
		d.Generation == action.Job.Generation() && d.asksFor(action)
}

// asksFor reports whether a create action describes what this record already is.
func (d DesiredAllocation) asksFor(action control.Action) bool {
	wanted := reservation(action)
	launch, other := control.LaunchSpec{}, control.LaunchSpec{}
	if d.Launch != nil {
		launch = *d.Launch
	}
	if wanted.Launch != nil {
		other = *wanted.Launch
	}
	return d.Workload == wanted.Workload && d.Image == wanted.Image && d.Resources == wanted.Resources &&
		d.Digest == wanted.Digest && launch.Equal(other) && d.Probe.Port == wanted.Probe.Port
}

// restart starts an allocation again that the server wants to run and that does not serve.
// The node's record stays as it is, so if this node goes down halfway, it is started like
// everything else once the node is back.
func (d *Dispatcher) restart(ctx context.Context, action control.Action) (control.Evidence, error) {
	restarter, ok := d.Runtime.(Restarter)
	if !ok || d.Desired == nil {
		return control.Evidence{}, fmt.Errorf("this node cannot restart an allocation")
	}
	entry, known := d.Desired.Get(action.Target)
	if !known || !entry.Running || entry.Job {
		return control.Evidence{}, fmt.Errorf("allocation %q is no service that is meant to run here", action.Target)
	}
	return restarter.Restart(ctx, entry)
}

// probe measures readiness for one allocation and returns attested evidence.
//
// The measurement is attributed and attested exactly like the result of a
// mutation. That matters more here than anywhere else: readiness is the fact
// that decides whether a goal is satisfied and whether a route carries traffic,
// so a node that could report it unsigned would be the cheapest way to lie about
// the state of the cluster.
func (d *Dispatcher) probe(envelope ActionEnvelope) (DispatchResult, error) {
	if d.Observer == nil {
		return DispatchResult{}, fmt.Errorf("node has no readiness observer")
	}
	if envelope.Action.Probe == nil {
		return DispatchResult{}, fmt.Errorf("probe action carries no target")
	}
	target := *envelope.Action.Probe
	if target.Subject() == "" {
		return DispatchResult{}, fmt.Errorf("probe target names nothing to measure")
	}

	ready, observed, err := d.Observer.ObserveReadiness(target)
	if err != nil {
		// A probe that could not be taken is reported as a failure rather than
		// as a not-ready answer. They mean different things: one is a broken
		// measurement, the other is a working measurement of a broken workload,
		// and collapsing them would make a misconfigured node look like an
		// outage.
		return DispatchResult{}, fmt.Errorf("probe %q: %w", target.Subject(), err)
	}
	if observed == nil {
		observed = map[string]string{}
	}
	observed[target.Verdict()] = fmt.Sprint(ready)

	kind := control.EvidenceAllocationReady
	switch target.Kind {
	case control.ProbeAgent:
		kind = control.EvidenceAgentReady
	case control.ProbeJob:
		kind = control.EvidenceJobObserved
	case control.ProbeInit:
		kind = control.EvidenceInitObserved
	case control.ProbeRoute:
		kind = control.EvidenceRouteReachable
	}
	evidence := d.attribute(control.Evidence{
		Kind: kind, Target: target.Subject(), Observed: observed,
		// The expiry travels with the measurement, so a readiness the control
		// plane keeps is one it knows the age of.
		ExpiresAt: d.Now().UTC().Add(control.DefaultReadinessTTL),
	}, envelope.Action)
	attested, err := d.attest(evidence)
	if err != nil {
		return DispatchResult{}, err
	}
	return DispatchResult{Evidence: evidence, Attested: attested}, nil
}

func (d *Dispatcher) lookupImage(ctx context.Context, action control.Action) (DispatchResult, error) {
	if d.Images == nil {
		return DispatchResult{}, fmt.Errorf("node asks no registries")
	}
	if action.Update == nil || action.Image == "" {
		return DispatchResult{}, fmt.Errorf("a lookup names an image and a rule to follow it by")
	}
	if err := action.Update.Validate(); err != nil {
		return DispatchResult{}, err
	}
	found, err := d.Images.Lookup(ctx, action.Image, *action.Update)
	if err != nil {
		return DispatchResult{}, err
	}
	evidence := d.attribute(control.Evidence{
		Kind: control.EvidenceImageFound, Target: action.Image,
		Observed: map[string]string{"digest": found.Digest, "tag": found.Tag},
	}, action)
	attested, err := d.attest(evidence)
	if err != nil {
		return DispatchResult{}, err
	}
	return DispatchResult{Evidence: evidence, Attested: attested}, nil
}

// attest signs evidence with this node's identity key.
//
// A node without an identity key reports unattested evidence rather than
// failing, so the stdin harness and existing tests keep working. The server
// decides whether that is acceptable: with --require-attestation it is not.
func (d *Dispatcher) attest(evidence control.Evidence) (*control.AttestedEvidence, error) {
	if len(d.IdentityKey) == 0 {
		return nil, nil
	}
	attested, err := control.SignEvidence(evidence, d.NodeID, d.IdentityKey)
	if err != nil {
		return nil, fmt.Errorf("attest evidence: %w", err)
	}
	return &attested, nil
}

// checkLease refuses an envelope whose target is already claimed by a different
// live lease. The node trusts the controller to allocate leases, so this only
// catches a controller that contradicts itself within a lease's lifetime.
//
// The next plan of the same goal is not a contradiction. The controller drives
// each goal by one plan at a time, so one built on a newer revision was made after the
// one before it had ended, with its results in view. Without this exception
// every update of a single replica stood still between its delete and its
// create until the first plan's envelope expired.
//
// Nor is the next set of names or rules, whichever goal it came with. Those
// belong to the node and are computed from every goal, so the newer one is the
// one to have. Any other plan of another goal, and every plan built on the same
// or an older revision, is still refused.
func (d *Dispatcher) checkLease(envelope ActionEnvelope) error {
	target := envelope.Action.Target
	// An image is nobody's: two goals may want the same one at the same time.
	if target == "" || envelope.LeaseID == "" || apart[envelope.Action.Kind] {
		return nil
	}
	d.mu.Lock()
	held, ok := d.leases[target]
	d.mu.Unlock()
	if !ok || !d.Now().UTC().Before(held.expiresAt) {
		return nil
	}
	if held.leaseID == envelope.LeaseID {
		return nil
	}
	shared := envelope.Action.Kind == control.ActionPublishZone ||
		envelope.Action.Kind == control.ActionApplyPolicy
	if (shared || held.goalID == envelope.GoalID) && envelope.WorldRevision > held.revision {
		return nil
	}
	return fmt.Errorf("target %q is held by lease %q until %s",
		target, held.leaseID, held.expiresAt.UTC().Format(time.RFC3339))
}

// noteLease records the accepted lease for a target. It expires with the
// envelope, so a stale claim cannot block a target indefinitely.
func (d *Dispatcher) noteLease(envelope ActionEnvelope) {
	target := envelope.Action.Target
	if target == "" || envelope.LeaseID == "" || apart[envelope.Action.Kind] {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.leases == nil {
		d.leases = make(map[string]heldLease)
	}
	d.leases[target] = heldLease{
		leaseID: envelope.LeaseID, goalID: envelope.GoalID,
		revision: envelope.WorldRevision, expiresAt: envelope.ExpiresAt,
	}
}

// attribute completes evidence with facts only the node can supply: which node
// observed it, when, and the allocation details the world projection needs to
// account for capacity.
func (d *Dispatcher) attribute(evidence control.Evidence, action control.Action) control.Evidence {
	if evidence.Observed == nil {
		evidence.Observed = map[string]string{}
	}
	evidence.Source = "node:" + d.NodeID
	if evidence.ObservedAt.IsZero() {
		evidence.ObservedAt = d.Now().UTC()
	}
	evidence.Observed["node"] = d.NodeID
	// Which copy this is about, from this node's own record. After a delete there is none.
	if d.Desired != nil && evidence.Observed["uid"] == "" {
		if entry, known := d.Desired.Get(action.Target); known && entry.UID != "" && action.Kind != control.ActionCreateAllocation {
			evidence.Observed["uid"] = entry.UID
		}
	}
	if action.Kind == control.ActionPullImage {
		evidence.Observed["image"] = action.Image
	}
	if action.Kind == control.ActionCreateAllocation {
		evidence.Observed["workload"] = action.Workload
		evidence.Observed["image"] = action.Image
		evidence.Observed["replica"] = fmt.Sprint(action.Replica)
		evidence.Observed["cpu_millis"] = fmt.Sprint(action.Resources.CPUMillis)
		evidence.Observed["memory_mb"] = fmt.Sprint(action.Resources.MemoryMB)
		control.ObserveLaunch(evidence.Observed, action)
		// Without these the reservation is recorded as nothing, and no spend
		// ceiling above this node can see it.
		if budget := action.Budget; !budget.IsZero() {
			evidence.Observed["tokens"] = fmt.Sprint(budget.Tokens)
			evidence.Observed["cost_millis"] = fmt.Sprint(budget.CostMillis)
			evidence.Observed["wall_seconds"] = fmt.Sprint(budget.WallSeconds)
			evidence.Observed["tool_calls"] = fmt.Sprint(budget.ToolCalls)
		}
	}
	return evidence
}

// narrowDesired and widenDesired translate an authorized action into local
// supervision intent. The node only ever mirrors what the server authorized; it
// never adds a workload of its own.

// narrowDesired records intent that withdraws supervision, ahead of the
// mutation that carries it out. If the mutation then fails, the controller
// retries it; the workload is simply not restarted on the node's own
// initiative in the meantime, which is the direction an authorized stop asked
// for.
func (d *Dispatcher) narrowDesired(action control.Action) error {
	if d.Desired == nil {
		return nil
	}
	switch action.Kind {
	case control.ActionStopAllocation:
		return d.Desired.SetRunning(action.Target, false)
	case control.ActionDeleteAllocation, control.ActionRemoveAbandoned:
		return d.Desired.Forget(action.Target)
	default:
		return nil
	}
}

// widenDesired records intent that adds supervision, after the mutation it
// describes has succeeded.
func (d *Dispatcher) widenDesired(action control.Action, evidence control.Evidence) error {
	if d.Desired == nil {
		return nil
	}
	switch action.Kind {
	case control.ActionCreateAllocation:
		entry := reservation(action)
		entry.UpdatedAt = d.Now().UTC()
		if held, known := d.Desired.Get(action.Target); known && (held.Running && !held.Job && held.asksFor(action) || held.ranFor(action)) {
			// The copy that runs was taken over, with everything it has, or the one of a
			// job with how it ended.
			held.UID, held.UpdatedAt = action.UID, entry.UpdatedAt
			entry = held
		}
		return d.Desired.Record(entry)
	case control.ActionAttachNetwork:
		return d.Desired.SetAddress(action.Target, evidence.Observed["address"])
	case control.ActionMountSecret:
		if action.Secret == nil {
			return nil
		}
		return d.Desired.AddSecret(action.Target, *action.Secret)
	case control.ActionAttachVolume:
		if action.Volume == nil {
			return nil
		}
		return d.Desired.AddVolume(action.Target, *action.Volume)
	case control.ActionStartAllocation:
		return d.Desired.SetRunning(action.Target, true)
	default:
		return nil
	}
}

func probeKindFor(port int) string {
	if port > 0 {
		return control.ProbeTCP
	}
	return control.ProbeProcess
}
