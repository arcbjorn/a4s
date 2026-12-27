// Package control contains the agentic control-plane kernel.
//
// Agents reason and propose. The kernel authorizes. Executors mutate. Probes
// produce evidence. Keeping those roles separate is the primary safety
// boundary of a4s.
package control

import (
	"fmt"
	"math"
	"slices"
	"strings"
	"time"
)

const APIVersion = "a4s.io/v1alpha1"

type Goal struct {
	// APIVersion is the version of this format.
	APIVersion string `json:"api_version"`
	// ID is the name of the goal: small letters, digits and dashes, at most 63. Submitting
	// another goal with the same name replaces it.
	ID string `json:"id"`
	// Objective says in words what this is for. It goes into the event log and decides
	// nothing.
	Objective string `json:"objective"`
	// Workload is what runs.
	Workload WorkloadSpec `json:"workload"`
	// Route is where it is served over HTTPS. Without one it can only be reached by other
	// workloads and by its node.
	Route *RouteSpec `json:"route,omitempty"`
	// Constraints limits where it may run.
	Constraints Constraints `json:"constraints"`
	// Canary declares gradual traffic shifting when this goal's image changes.
	// Absent means a new replica takes an equal share as soon as it is ready,
	// which is the existing behaviour.
	Canary *Canary `json:"canary,omitempty"`
	// Update has the goal follow its image's registry. Absent means it runs the image
	// it names until somebody names another one.
	Update *ImageUpdate `json:"update,omitempty"`
	// Updated is what that has led to. The server keeps it.
	Updated *UpdateState `json:"updated,omitempty"`
	// Kubernetes is where this goal stands in Kubernetes, if it does, and what was said
	// there that it cannot say itself. Nothing is decided by it. See KubernetesForm.
	Kubernetes *KubernetesForm `json:"kubernetes,omitempty"`
	// AcceptedAt is since when this goal's schedule applies. The server fills it
	// in from its history, and it is no part of the document: without it nothing
	// says which scheduled times were missed and which came before the goal.
	AcceptedAt time.Time `json:"-"`
	// Generation counts the versions of this goal, from 1. The server fills it in from its
	// history, and it is no part of the document either. See Succeeds.
	Generation uint64 `json:"-"`
}

type WorkloadSpec struct {
	// Name is under which name others find it, as name.a4s.internal. It is that of the goal in
	// most cases.
	Name string `json:"name"`
	// Image is what runs, by its digest: a tag in front of that is for people and for updates.
	Image string `json:"image"`
	// Replicas is how many copies there are, 1 at least.
	Replicas int `json:"replicas"`
	// Port is the TCP port the process listens on. A job needs none.
	Port int `json:"port"`
	// Resources are what one copy gets. The memory is a limit, the processor a share.
	Resources Resources `json:"resources"`
	// GPU asks for graphics processors. With containers it belongs in the one that uses them.
	GPU *GPURequest `json:"gpu,omitempty"`
	// Privileged has to be false. Nothing in a4s runs a container with the rights of its host.
	Privileged bool `json:"privileged,omitempty"`
	// Stateful says that the workload keeps data. It has a volume then, and exactly one copy.
	Stateful bool `json:"stateful,omitempty"`
	// LaunchSpec is how the process starts. Its fields sit directly on the
	// workload: command, args, env, and files.
	LaunchSpec
	// Secrets names material this workload needs. Only references appear here.
	Secrets []SecretRef `json:"secrets,omitempty"`
	// Volumes names durable storage this workload needs. A workload declaring
	// volumes is stateful, which changes what the kernel will authorize.
	Volumes []VolumeRef `json:"volumes,omitempty"`
	// Engine names a database engine when this workload is one. A database is
	// not a generic container: its files are inconsistent when copied while it
	// runs, and it is ready only when it accepts connections. Declaring the
	// engine is what lets the kernel and agents treat it correctly.
	Engine string `json:"engine,omitempty"`
	// Runtime describes an agent workload when this workload is one. An agent is
	// not a generic container: its cost is tokens rather than cpu-seconds, it is
	// ready only when it can reach a model provider with budget remaining, and it
	// acts on the world through granted tools rather than through its network.
	// Declaring the runtime is what lets the kernel and agents treat it
	// correctly.
	//
	// This is a workload kind, not a control-plane Agent. A control agent
	// proposes plans and holds ActionKind grants; an agent workload is scheduled
	// cargo that holds tool grants and never proposes anything. The two never
	// share an authority path.
	Runtime *AgentRuntime `json:"runtime,omitempty"`
	// Policy declares who may reach this workload and where it may connect.
	//
	// Absent means a4s installs no rules for it, which leaves the host's
	// existing behaviour untouched. Declaring a policy is opt-in because
	// silently firewalling a workload nobody asked to filter would break it in
	// a way that looks like an application bug.
	Policy *NetworkPolicy `json:"policy,omitempty"`
	// Schedule declares this workload as scheduled or batch work rather than a
	// service. A scheduled workload runs when due and completes when its
	// container exits successfully, so an exit is a success rather than the
	// failure it would be for a service.
	Schedule *Schedule `json:"schedule,omitempty"`
	// NodeLoss decides what happens to a replica whose node stops answering for
	// longer than NodeFailureGrace. Empty means "replace" for a workload without
	// durable data. One with durable data always waits for its node.
	NodeLoss string `json:"node_loss,omitempty"`
	// Placement declares how replicas must spread across failure domains.
	// Absent means unconstrained, which is what every goal written before this
	// existed asked for.
	Placement *Placement `json:"placement,omitempty"`
	// Attestation is a build signer's signed statement that this image is one
	// they produced. It travels with the goal rather than being fetched,
	// because a control plane that resolved provenance over the network would
	// have made image trust depend on a service being reachable.
	Attestation *SignedAttestation `json:"attestation,omitempty"`
	// RollbackAttestation covers the approved recovery image independently.
	RollbackAttestation *SignedAttestation `json:"rollback_attestation,omitempty"`
	// ContainerGroup is the long form of a workload, with several containers. A workload
	// that has any leaves Image, Port, Resources, and the launch settings empty, because
	// each container has its own. See Effective.
	ContainerGroup
	// Replace is "stop_first" for a workload that must never run twice at once, not even
	// for an update. Otherwise the new version starts beside the old one where it can.
	Replace string `json:"replace,omitempty"`
	// Health says when a copy that runs and does not serve is repaired. Absent means
	// the defaults, see repair.go.
	Health *Health `json:"health,omitempty"`
}

// Scheduled reports whether this workload runs on a schedule rather than being
// held up continuously.
func (w WorkloadSpec) Scheduled() bool { return w.Schedule != nil }

// AgentRuntime declares how an agent workload runs and what it may spend.
//
// Unlike Engine, which is a bare string, this is structured: an engine's
// behavior is implied by its name, but an agent's budget ceiling, tool grants,
// and provider are per-workload policy inputs the kernel has to enforce. They
// have to be declared fields rather than implied by a runtime name.
type AgentRuntime struct {
	// Name identifies the agent runtime image contract the workload implements.
	// The runtime is responsible for the model loop; a4s is responsible for
	// bounding it.
	Name string `json:"name"`
	// Provider names the model provider this agent needs to reach. It is a
	// scheduling input: a node without egress to this provider cannot run this
	// workload, the same way a node without a pinned image cannot.
	Provider string `json:"provider"`
	// Model pins the model this agent runs. Like an image digest, an unpinned
	// model means the workload silently changes behavior when a provider moves
	// its alias, so it is required rather than defaulted.
	Model string `json:"model"`
	// Budget bounds what one agent instance may consume before it is stopped.
	// This is the agent equivalent of a resource limit: without it, a looping
	// agent's cost is unbounded in a way a cpu limit does not constrain.
	Budget Budget `json:"budget"`
	// Tools lists the capabilities this agent may invoke. This is the agent's
	// blast radius and the reason the kernel can authorize an agent workload up
	// front despite not knowing what it will decide to do: the grant envelope is
	// checked before the agent starts, and the agent cannot widen it at runtime.
	Tools []ToolGrant `json:"tools,omitempty"`
	// Queue names the work queue this agent pulls tasks from. Empty means the
	// agent runs a single task per allocation rather than serving a queue.
	Queue string `json:"queue,omitempty"`
}

// Budget bounds an agent workload's consumption.
//
// These are a resource dimension distinct from Resources. A cpu limit bounds how
// fast an agent burns money; it does not bound how much. An agent that spends
// its context on a provider call is idle by cgroup accounting and expensive in
// every way that matters, so the kernel schedules against both.
type Budget struct {
	// Tokens is the ceiling on total tokens one instance may consume.
	Tokens int `json:"tokens"`
	// CostMillis is the ceiling in thousandths of a currency unit. Tokens alone
	// do not bound cost when models differ in price by an order of magnitude.
	CostMillis int `json:"cost_millis"`
	// WallSeconds bounds how long one task may run. An agent blocked on a slow
	// tool consumes neither tokens nor cost while still holding its allocation.
	WallSeconds int `json:"wall_seconds"`
	// ToolCalls bounds how many tool invocations one task may make. This is the
	// loop breaker: an agent thrashing between two tools can stay under every
	// other ceiling indefinitely.
	ToolCalls int `json:"tool_calls"`
}

// Fits reports whether this budget is within the given ceiling.
//
// This is the reservation question: may a node commit this much. It is
// inclusive, because a reservation exactly equal to remaining capacity is
// legitimate. Consumption asks a different question; see Exhausts.
func (b Budget) Fits(ceiling Budget) bool {
	return b.Tokens <= ceiling.Tokens && b.CostMillis <= ceiling.CostMillis &&
		b.WallSeconds <= ceiling.WallSeconds && b.ToolCalls <= ceiling.ToolCalls
}

// Exhausts reports whether this much consumption uses up the given ceiling.
//
// This is the spending question, and it is deliberately not the negation of
// Fits. An instance that has consumed exactly its ceiling has nothing left: a
// budget of five tool calls permits five calls and refuses the sixth. Treating
// that as "still fits" would grant one more of everything than was authorized,
// on every dimension, for every agent.
func (b Budget) Exhausts(ceiling Budget) bool {
	return b.Tokens >= ceiling.Tokens || b.CostMillis >= ceiling.CostMillis ||
		b.WallSeconds >= ceiling.WallSeconds || b.ToolCalls >= ceiling.ToolCalls
}

// Add accumulates budget, which is how per-instance ceilings sum into what a
// node has committed and how a node meters what an agent has spent.
//
// Each dimension saturates rather than wrapping. Spend deltas come from an
// untrusted agent runtime, and a wrapped sum turns a huge reported spend into a
// negative one, which un-exhausts the agent it should have stopped.
func (b Budget) Add(other Budget) Budget {
	return Budget{
		Tokens:      saturatingAdd(b.Tokens, other.Tokens),
		CostMillis:  saturatingAdd(b.CostMillis, other.CostMillis),
		WallSeconds: saturatingAdd(b.WallSeconds, other.WallSeconds),
		ToolCalls:   saturatingAdd(b.ToolCalls, other.ToolCalls),
	}
}

// saturatingAdd adds two ints, clamping at the type's bounds instead of
// overflowing.
func saturatingAdd(a, b int) int {
	switch {
	case b > 0 && a > math.MaxInt-b:
		return math.MaxInt
	case b < 0 && a < math.MinInt-b:
		return math.MinInt
	default:
		return a + b
	}
}

// Subtract releases budget, clamping at zero. Like Resources.Subtract, this must
// never go negative even if evidence arrives out of order or is replayed.
func (b Budget) Subtract(other Budget) Budget {
	result := Budget{
		Tokens:      b.Tokens - other.Tokens,
		CostMillis:  b.CostMillis - other.CostMillis,
		WallSeconds: b.WallSeconds - other.WallSeconds,
		ToolCalls:   b.ToolCalls - other.ToolCalls,
	}
	if result.Tokens < 0 {
		result.Tokens = 0
	}
	if result.CostMillis < 0 {
		result.CostMillis = 0
	}
	if result.WallSeconds < 0 {
		result.WallSeconds = 0
	}
	if result.ToolCalls < 0 {
		result.ToolCalls = 0
	}
	return result
}

// IsZero reports whether no budget is declared at all.
func (b Budget) IsZero() bool {
	return b == Budget{}
}

// ToolGrant is one capability an agent workload may invoke.
//
// A tool grant is deliberately not an ActionKind. Control agents propose typed
// infrastructure actions the kernel executes; agent workloads call tools that
// act outside a4s entirely. Sharing one vocabulary would make it possible to
// grant a workload an infrastructure mutation, which is exactly the authority
// path that must not exist.
type ToolGrant struct {
	// Name identifies the tool to the runtime.
	Name string `json:"name"`
	// Scope narrows what the tool may touch, such as a repository, a bucket
	// prefix, or a read-only qualifier. A tool without a scope is granted
	// whatever the runtime's credential allows, so the kernel requires one.
	Scope string `json:"scope"`
	// Mutating marks a tool that changes state outside a4s. Mutating grants are
	// what make an agent's blast radius real, so they are approved separately
	// from read-only ones.
	Mutating bool `json:"mutating,omitempty"`
}

// VolumeRef names durable storage a workload requires.
type VolumeRef struct {
	// Name identifies the volume within the cluster.
	Name string `json:"name"`
	// MountPath is where the workload expects to find it.
	MountPath string `json:"mount_path"`
	// ReadOnly mounts without write access, which is safe to share.
	ReadOnly bool `json:"read_only,omitempty"`
	// Shared names a volume of another goal, which a job reads while its owner goes on
	// writing. It is never created, held or written through this reference.
	Shared bool `json:"shared,omitempty"`
	// Checksum is the recorded checksum a restore must verify against. The
	// controller supplies it from the world; the node refuses a mismatch rather
	// than writing unverified content over live data.
	Checksum string `json:"checksum,omitempty"`
	// Owner is who the volume belongs to when it is made. It changes nothing about one
	// that is there already.
	Owner *VolumeOwner `json:"owner,omitempty"`
	// Readers are the workloads that may read this volume while this one holds it.
	Readers []string `json:"readers,omitempty"`
}

// Volume is durable storage with an owner and a home.
//
// A volume is an explicit object rather than an implicit side effect of a
// container, because the thing that must not be lost has to be nameable
// independently of the process using it.
type Volume struct {
	Name string `json:"name"`
	// Node is where the data physically lives. Local storage stays local: a
	// volume does not follow a workload to another node without an explicit,
	// evidenced handoff.
	Node string `json:"node"`
	// Owner is the allocation currently permitted to write. Empty means the
	// volume is unattached and available.
	Owner string `json:"owner,omitempty"`
	// Generation increments on every ownership change. A node holding an older
	// generation is fenced: it may no longer write, even if it still believes
	// it owns the volume. This is what makes a partition safe.
	Generation uint64 `json:"generation"`
	// SizeMB is the provisioned size.
	SizeMB int `json:"size_mb,omitempty"`
	// LastSnapshot records the most recent verified snapshot, which is what
	// makes a destructive action recoverable.
	LastSnapshot string `json:"last_snapshot,omitempty"`
	// Snapshots records every verified snapshot by id, with its checksum. A
	// restore names one of these, so an operator cannot restore something this
	// cluster never took and verified.
	Snapshots map[string]string `json:"snapshots,omitempty"`
	// SnapshotOrder lists snapshot ids oldest first. Pruning needs an order,
	// and taking it from a map would be non-deterministic. The list is the
	// authority on which snapshots exist; a checksum in Snapshots without an
	// entry here is a bug.
	SnapshotOrder []string `json:"snapshot_order,omitempty"`
	// RestoredFrom records the snapshot this volume was last restored from,
	// which is what an operator needs to know after a recovery.
	RestoredFrom string `json:"restored_from,omitempty"`
	// VerifiedAt is when a backup of this volume was last proven recoverable.
	// A backup nobody has restored is a guess, so this is what an operator
	// consults to know whether recovery would actually work.
	VerifiedAt time.Time `json:"verified_at,omitempty"`
	// VerifiedSnapshot is the snapshot the last successful verification used.
	VerifiedSnapshot string `json:"verified_snapshot,omitempty"`
	// Handoff tracks a move in progress. Movement is a sequence of evidenced
	// steps rather than a single action, because each step must be proven
	// before the next is safe: quiesce, snapshot, transfer, verify, adopt.
	Handoff *VolumeHandoff `json:"handoff,omitempty"`
	// Backups records which snapshots have been shipped off-host, by id. A
	// snapshot that exists only on the volume's own node does not survive the
	// loss of that node, which is the failure backups exist for.
	Backups map[string]string `json:"backups,omitempty"`
}

// SecretRef names secret material without carrying it.
//
// There is deliberately no field capable of holding a value. A goal travels
// through agent context, proposals, events, and the durable log, and a struct
// with nowhere to put a secret cannot leak one no matter how it is serialized,
// logged, or handed to a model.
type SecretRef struct {
	// Name identifies the secret to the broker. It is an opaque handle, not a
	// path and not a value.
	Name string `json:"name"`
	// Version pins which revision to mount. Rotating a secret means changing
	// this, so a rollout is an ordinary goal change with an audit trail.
	//
	// The SHA-256 of an encrypted file, written "sha256:" and 64 digits, pins that very
	// file, like an image. See IsSecretFile. Anything else names a secret that was
	// sealed for the node.
	Version string `json:"version"`
	// From names an encrypted file beside the goal instead of its version, see
	// Goal.Inlined.
	From string `json:"from,omitempty"`
	// MountPath is where the node places the decrypted material inside the
	// container's filesystem.
	MountPath string `json:"mount_path"`
	// Key is the entry of an encrypted file whose value is mounted.
	Key string `json:"key,omitempty"`
	// Env names entries of an encrypted file that the process gets as environment
	// variables, instead of a file at MountPath.
	Env []string `json:"env,omitempty"`
	// Format says what is in the secret, for a workload with containers. Those pick
	// what they need from it, so such a reference has no path, key, or variables itself.
	Format string `json:"format,omitempty"`
}

// RouteRule describes requests that a gateway answers with 404 and does not pass on:
// those that have everything the rule names.
type RouteRule struct {
	// Path is an exact path, or everything that begins like it if it ends in "*".
	Path string `json:"path,omitempty"`
	// Header is one that the request has.
	Header string `json:"header,omitempty"`
	// Unless is a regular expression. A request whose header matches it as a whole is
	// passed on.
	Unless string `json:"unless,omitempty"`
}

type RouteSpec struct {
	// Host is the name visitors ask for.
	Host string `json:"host"`
	// Aliases are more names for the same route, each with its own certificate.
	Aliases []string `json:"aliases,omitempty"`
	// Port is the one the gateway listens on, 443 as a rule.
	Port int `json:"port"`
	// Exposure is "public" for everybody, with a certificate from a public authority and an
	// approval by an operator, or "tailnet" for a private network, with a certificate that the
	// gateway issues itself.
	Exposure string `json:"exposure"`
	// Node is the one whose gateway serves the route, for a name in public DNS that
	// leads there. No other takes over from it. Empty leaves the choice to a4s.
	Node string `json:"node,omitempty"`
	// Block lists requests that never reach the workload.
	Block []RouteRule `json:"block,omitempty"`
	// HSTS is sent with every answer, in place of what the workload says about it.
	HSTS *HSTS `json:"hsts,omitempty"`
	// Login is asked for before a request reaches the workload.
	Login *RouteLogin `json:"login,omitempty"`
	// Path leaves the rest of the host to other goals. The workload gets it as a part of
	// every request.
	Path string `json:"path,omitempty"`
	// MaxBodyKB is the most a request may send, in KiB. Zero is no limit.
	MaxBodyKB int `json:"max_body_kb,omitempty"`
	// Expect is what the route has to answer to count as one that does.
	Expect []RouteCheck `json:"expect,omitempty"`
}

type Constraints struct {
	// RequiredLabels are what a node has to have, by the inventory of the server.
	RequiredLabels map[string]string `json:"required_labels,omitempty"`
	// AllowedNodes are the only nodes that may run it.
	AllowedNodes []string `json:"allowed_nodes,omitempty"`
}

type Resources struct {
	// CPUMillis are thousandths of a processor.
	CPUMillis int `json:"cpu_millis"`
	// MemoryMB is memory in megabytes.
	MemoryMB int `json:"memory_mb"`
}

func (r Resources) Add(other Resources) Resources {
	return Resources{CPUMillis: r.CPUMillis + other.CPUMillis, MemoryMB: r.MemoryMB + other.MemoryMB}
}

// Subtract releases resources, clamping at zero. Capacity accounting must never
// go negative even if evidence arrives out of order or is replayed.
func (r Resources) Subtract(other Resources) Resources {
	result := Resources{CPUMillis: r.CPUMillis - other.CPUMillis, MemoryMB: r.MemoryMB - other.MemoryMB}
	if result.CPUMillis < 0 {
		result.CPUMillis = 0
	}
	if result.MemoryMB < 0 {
		result.MemoryMB = 0
	}
	return result
}

func (r Resources) Fits(capacity Resources) bool {
	return r.CPUMillis <= capacity.CPUMillis && r.MemoryMB <= capacity.MemoryMB
}

type World struct {
	Revision uint64 `json:"revision"`
	// retries is what an engine lets its agents see of the actions that keep
	// failing. It is not an observation and is never part of a projection.
	retries *Retries
	// goals are the accepted goals that share this world's nodes. See WithGoals.
	goals []Goal
	// limits is the policy plans will be judged by, for a choice that depends on
	// whether something would be allowed at all. Not an observation either.
	limits *Policy
	// promised is what other goals are about to place, see LeaseManager.reserve.
	promised ClusterCommitment
	// gpuClaims are the GPUs that are about to be taken, see claimingGPUs.
	gpuClaims []gpuClaim
	// ObservedAt is the time this snapshot represents. Freshness checks compare
	// perishable observations against it, so evaluation is deterministic and
	// does not depend on a hidden call to the system clock.
	ObservedAt  time.Time              `json:"observed_at,omitempty"`
	Nodes       map[string]*Node       `json:"nodes"`
	Allocations map[string]*Allocation `json:"allocations,omitempty"`
	// Abandoned are copies of replaced allocations that a lost node may still be
	// running, by CopyKey. They serve nothing as far as the control plane is
	// concerned, and are kept so a returning node is not left running them.
	Abandoned map[string]*Allocation `json:"abandoned,omitempty"`
	Routes    map[string]*Route      `json:"routes,omitempty"`
	Volumes   map[string]*Volume     `json:"volumes,omitempty"`
	Queues    map[string]*Queue      `json:"queues,omitempty"`
	Approvals map[string]*Approval   `json:"approvals,omitempty"`
	// KnownGood records, per workload, the last image digest observed serving.
	// A rollout can only roll back to a version this cluster actually saw
	// working, never to one that merely looks older.
	KnownGood map[string]string `json:"known_good,omitempty"`
	// Jobs is the latest run of each scheduled workload. It decides whether a run
	// is due, so it outlives the copies that did the work.
	Jobs map[string]*JobRun `json:"jobs,omitempty"`
	// Disruptions is the recent history of disruptive change, oldest first. It
	// is what the kernel's disruption budget is measured against, and it is
	// derived from evidence like everything else here: no agent writes it.
	Disruptions []Disruption `json:"disruptions,omitempty"`
	// Backoff records consecutive failures per target, so a goal that cannot
	// converge stops re-proposing the same placement every round.
	Backoff map[string]*Backoff `json:"backoff,omitempty"`
	// Goals is how each goal was found at the end of its last run. It is there to be
	// read by people and programs, and nothing is authorized by it.
	Goals map[string]*GoalStatus `json:"goals,omitempty"`
	// InitDone says which init steps were done once for the version of them that is
	// current, by workload. It outlives the copies that ran them.
	InitDone map[string][]*InitProgress `json:"init_done,omitempty"`
	// Epoch names the history this world was built from. A restored or taken over history
	// is another one, although its revisions go on from the same number.
	Epoch string `json:"epoch,omitempty"`
	// Repairs is what was done about copies that ran and did not serve, by allocation.
	// It outlives a copy, so that a replacement does not start the count over.
	Repairs map[string]*Repair `json:"repairs,omitempty"`
}

// Now returns the snapshot's evaluation time, falling back to the wall clock
// for worlds built before observation time was recorded.
func (w World) Now() time.Time {
	if w.ObservedAt.IsZero() {
		return time.Now()
	}
	return w.ObservedAt
}

// Approval is materialized from a separately authenticated operator event. It
// is never accepted from an agent proposal or self-asserted by a Goal.
type Approval struct {
	ID       string `json:"id"`
	GoalID   string `json:"goal_id"`
	Scope    string `json:"scope"`
	IssuedBy string `json:"issued_by"`
	Granted  bool   `json:"granted"`
	// IssuedAt and ExpiresAt bound how long a decision stands. An approval is a
	// human judgement about a situation, and situations change: a grant to move
	// a volume made last month should not still authorize the move today.
	IssuedAt  time.Time `json:"issued_at,omitempty"`
	ExpiresAt time.Time `json:"expires_at,omitempty"`
	// Revision is the world revision the operator saw when deciding. It is
	// advisory rather than enforced: refusing an approval because the world
	// moved would make approvals unusable on a live cluster, but recording what
	// was on screen is what makes an after-the-fact review meaningful.
	Revision uint64 `json:"revision,omitempty"`
	// Subject narrows what a grant authorizes within its scope. A rollback
	// approval names the image being rolled back from, so the decision is bound
	// to one specific bad version: once the goal asks for something else, the
	// grant no longer applies and the workload is not pinned to an old image.
	Subject string `json:"subject,omitempty"`
	// Rollback names the version a rollback approval returns to.
	//
	// It is recorded on the approval rather than recomputed from the world
	// because the known-good image moves as the restored version is observed
	// serving. Deriving the target live would make a rollback switch itself off
	// halfway through and rebuild the version that failed.
	Rollback string `json:"rollback,omitempty"`
	// Only projection can certify a target against the known-good image at
	// grant time. JSON input must prove it against the current observation.
	rollbackWorkload string
	// Reason is the operator's own words. It is the only field here a human
	// writes freely, and it is what a later reviewer actually wants to read.
	Reason string `json:"reason,omitempty"`
	// RevokedAt is when the grant was withdrawn, zero while it stands. It is
	// what lets a re-grant under the same id be told apart from a replay of an
	// older signed grant; see CheckRegrant.
	RevokedAt time.Time `json:"revoked_at,omitempty"`
	// Generation is the version of the goal this was decided for. See covers.
	Generation uint64 `json:"generation,omitempty"`
	// unbound marks a grant in history that names no generation.
	unbound bool
	// Decision is what was decided where a scope leaves a choice, see DecideInitStep.
	Decision string `json:"decision,omitempty"`
}

// Valid reports whether an approval authorizes anything at the given time.
//
// A revoked or expired grant is not an approval. Checking this at read time
// rather than pruning expired records keeps the decision auditable: the log
// still shows that someone approved, and that the authorization has lapsed.
func (a *Approval) Valid(now time.Time) bool {
	if a == nil || !a.Granted {
		return false
	}
	return a.ExpiresAt.IsZero() || now.Before(a.ExpiresAt)
}

type Node struct {
	ID       string            `json:"id"`
	Labels   map[string]string `json:"labels,omitempty"`
	Capacity Resources         `json:"capacity"`
	Used     Resources         `json:"used"`
	Images   map[string]bool   `json:"images,omitempty"`
	Healthy  bool              `json:"healthy"`
	// UnhealthySince is when the control plane observed this node stop
	// answering. It is zero for a healthy node, and for one that was declared
	// unhealthy rather than observed to become so.
	UnhealthySince time.Time `json:"unhealthy_since,omitzero"`
	// Domain names the failure domain this node shares with others: a rack, a
	// hypervisor, an availability zone, whatever fails together in this
	// deployment. Empty means the node is its own domain, so spreading works
	// before any topology has been described. It is deliberately one opaque
	// string rather than a label hierarchy: a4s needs to know what fails
	// together, not how the operator names their datacentre.
	Domain string `json:"domain,omitempty"`
	// Cordoned stops this node attracting new allocations. It is separate from
	// Healthy because the two mean different things and are reversed by
	// different parties: health is measured and clears itself when the node
	// recovers, while a cordon is a decision that stands until something
	// decides otherwise. Draining a node that healed would otherwise restart
	// the moment a heartbeat arrived mid-evacuation.
	Cordoned bool `json:"cordoned,omitempty"`
	// CordonReason records why, so an operator finding a node out of service
	// can tell a deliberate maintenance cordon from an automatic one.
	CordonReason string `json:"cordon_reason,omitempty"`
	// CordonAutomatic marks a cordon the control plane placed because the node
	// stopped answering. It is lifted once the node is back and clean. One an
	// operator placed stands until an operator lifts it.
	CordonAutomatic bool `json:"cordon_automatic,omitempty"`
	// Absent marks a node that history mentions and the inventory does not. It
	// is stood in for on replay so that what it held is not forgotten.
	Absent bool `json:"absent,omitempty"`
	// Address is where other nodes reach this one, conventionally its tailnet
	// address. Allocation addresses are node-local: an allocation IP on one
	// node means nothing on another, so a cross-node service name leads to the
	// owning node rather than to the allocation directly.
	Address string `json:"address,omitempty"`
	// GatewayPort is where this node's service gateway takes connections of other
	// nodes for its workloads. Zero means it takes none, which makes its
	// allocations reachable by name only from the node itself. It has nothing to
	// do with the gateway that serves routes.
	GatewayPort int `json:"gateway_port,omitempty"`
	// Identity is the public key this node proved to hold when it enrolled. Other
	// nodes are given it, so that they can tell this one from anything else that
	// can reach them. It is recorded when the node connects.
	Identity string `json:"identity,omitempty"`
	// ZoneFingerprint is the digest of the service zone this node's resolver
	// last accepted. Comparing it against the zone the world currently implies
	// is what stops the network agent from republishing an unchanged zone every
	// round. It is Unverified once the node has connected again, because a
	// resolver starts empty.
	ZoneFingerprint string `json:"zone_fingerprint,omitempty"`
	// PolicyFingerprint is the digest of the network policy this node last
	// reported enforcing, used the same way as ZoneFingerprint.
	PolicyFingerprint string `json:"policy_fingerprint,omitempty"`
	// ResolverMissing records that the node was sent a zone and serves no names.
	// FirewallMissing records why it does not enforce a policy it was sent.
	// Both are asked again after the node has connected again.
	ResolverMissing bool   `json:"resolver_missing,omitempty"`
	FirewallMissing string `json:"firewall_missing,omitempty"`
	// Providers records which model providers this node can currently reach, as
	// an observed fact rather than a configured intent. Provider egress is a
	// scheduling constraint for agent workloads in the same way a pinned image
	// is: an agent placed where its provider is unreachable cannot become ready.
	Providers map[string]ProviderReach `json:"providers,omitempty"`
	// BudgetCapacity is the total agent budget this node may have committed at
	// once, and BudgetUsed is what running agent allocations already hold.
	// Bounding this per node keeps one node's agents from consuming a whole
	// cluster's spend before any other node schedules one.
	BudgetCapacity Budget `json:"budget_capacity,omitempty"`
	BudgetUsed     Budget `json:"budget_used,omitempty"`
	// GPUs are the ones this node may hand out. They are not in Capacity because a copy
	// gets one of them by name, and who has which is in the copies.
	GPUs []GPU `json:"gpus,omitempty"`
}

// ProviderReach is one measured answer to whether a node can reach a provider.
//
// Unlike an image, which stays present once pulled, egress is perishable: a
// route, a credential, or a provider outage can remove it between one placement
// and the next. So reachability carries an expiry and is never simply
// remembered.
type ProviderReach struct {
	// Reachable is what the last measurement found.
	Reachable bool `json:"reachable"`
	// ObservedAt and ExpiresAt bound how long the measurement may be trusted.
	ObservedAt time.Time `json:"observed_at,omitempty"`
	ExpiresAt  time.Time `json:"expires_at,omitempty"`
	// Detail describes a failure, so an operator can tell a DNS problem from a
	// revoked credential without reading node logs.
	Detail string `json:"detail,omitempty"`
}

// CanReach reports whether the node can reach a provider at the given time.
//
// An expired observation is not reachability. Treating a remembered measurement
// as current would place agents onto a node that has since lost its egress,
// which is exactly the failure the expiry exists to prevent. An unmeasured
// provider is likewise not reachable: the scheduler must have positive evidence,
// not an absence of bad news.
func (n *Node) CanReach(provider string, now time.Time) bool {
	if n == nil {
		return false
	}
	reach, measured := n.Providers[provider]
	if !measured || !reach.Reachable {
		return false
	}
	return reach.ExpiresAt.IsZero() || now.Before(reach.ExpiresAt)
}

type Allocation struct {
	ID        string    `json:"id"`
	Workload  string    `json:"workload"`
	Replica   int       `json:"replica"`
	Node      string    `json:"node"`
	Image     string    `json:"image"`
	Resources Resources `json:"resources"`
	// Devices are the GPUs this copy was given, and GPU what it had asked for.
	Devices []string    `json:"devices,omitempty"`
	GPU     *GPURequest `json:"gpu,omitempty"`
	// Port is the port the node was told this allocation serves. Zero means it
	// serves none, or was recorded before nodes reported it.
	Port int `json:"port,omitempty"`
	// Launch is the fingerprint of the launch settings this allocation was
	// created with. Empty means the image's own.
	Launch string          `json:"launch,omitempty"`
	Phase  AllocationPhase `json:"phase"`
	Ready  bool            `json:"ready"`
	// CreatedAt is when the copy was created, which tells the version that was
	// there first from the one that is being rolled out.
	CreatedAt time.Time `json:"created_at,omitzero"`
	// Slot is the scheduled time of the run this copy was created for. It is
	// zero for a copy of a service, and what tells the two apart.
	Slot     time.Time `json:"slot,omitzero"`
	Stateful bool      `json:"stateful,omitempty"`
	// Volumes records the volumes attached to this allocation, with the
	// generation each was attached at. A generation mismatch means this
	// allocation has been fenced and must not write.
	Volumes map[string]uint64 `json:"volumes,omitempty"`
	// Secrets records the secret versions mounted for this allocation. Versions
	// only: the world projection never holds secret material.
	Secrets map[string]string `json:"secrets,omitempty"`
	// Mounts records where each secret and volume sits inside the container, by
	// secretKey or volumeKey. An attachment has no entry if it was reported
	// before nodes said so, and is then taken to be where the goal wants it.
	Mounts map[string]string `json:"mounts,omitempty"`
	// Address is the allocation's own IP, assigned by CNI. Each allocation has
	// its own network namespace, so replicas of one workload can run on the
	// same node without contending for a host port.
	Address  string `json:"address,omitempty"`
	ExitCode int    `json:"exit_code,omitempty"`
	Restarts int    `json:"restarts,omitempty"`
	// ReadyExpiresAt is when the readiness observation stops being trustworthy.
	// Zero means readiness was never observed with an expiry.
	ReadyExpiresAt time.Time `json:"ready_expires_at,omitempty"`
	// ReadySince is when the current unbroken run of readiness began. It is
	// cleared when the copy is found not to serve, so it measures the length of
	// the current healthy run rather than the total time ever spent ready. A canary
	// hold is derived from it, which is why it has to reset: a version that
	// flapped and recovered has not been healthy for the whole interval. A gap in
	// the measurements moves it on by as much, see applyReadiness.
	ReadySince time.Time `json:"ready_since,omitempty"`
	// Budget is the ceiling this agent allocation holds against its node, and
	// Spent is what it has consumed so far. Both are empty for ordinary
	// workloads. Spent comes from runtime evidence, never from the agent.
	Budget Budget `json:"budget,omitempty"`
	Spent  Budget `json:"spent,omitempty"`
	// Draining marks an agent allocation that has been told to stop accepting
	// work and finish what it holds. An agent instance accumulates task context
	// that a stateless replica does not, so stopping it mid-task destroys work
	// rather than merely shifting load.
	Draining bool `json:"draining,omitempty"`
	// Task names the queue task this agent instance currently holds, which is
	// what makes a drain observable: the instance is drained when this is empty.
	Task string `json:"task,omitempty"`
	// Tools records the envelope granted to this agent allocation. The world
	// projection holds capability names and scopes, never the credentials the
	// node resolves them to.
	Tools []ToolGrant `json:"tools,omitempty"`
	// Envelope is the fingerprint of that grant, empty if the node did not
	// report one.
	Envelope string `json:"envelope,omitempty"`
	// UID names this copy and no other. The ID is that of its slot and passes to the
	// copy that replaces it. It is empty for a copy from before copies had one.
	UID string `json:"uid,omitempty"`
	// Digest identifies what a workload with containers was when this copy was made, and
	// Images lists what they run besides Image.
	Digest string   `json:"digest,omitempty"`
	Images []string `json:"images,omitempty"`
	// Init is how far the init steps of this copy have come, by name.
	Init map[string]*InitRun `json:"init,omitempty"`
	// StartedAt is when the process was last started by the control plane.
	StartedAt time.Time `json:"started_at,omitzero"`
	// Served says that this process was measured to serve, at any time.
	Served bool `json:"served,omitempty"`
	// Process is what the node calls the process that was measured last. Another one
	// means that the node has started the copy again by itself.
	Process string `json:"process,omitempty"`
	// UnreadySince is when it was first measured not to serve, in the present run of
	// such measurements, UnreadySeen when that was measured last, and Problem what
	// the measurement said.
	UnreadySince time.Time `json:"unready_since,omitzero"`
	UnreadySeen  time.Time `json:"unready_seen,omitzero"`
	Problem      string    `json:"problem,omitempty"`
}

// runs reports whether this allocation is what the workload asks for now.
// Every decision about whether a copy counts, has drifted, or may be finished
// goes through here, so a new part of a workload cannot be forgotten in one of
// them. TestEveryWorkloadChangeIsNoticed goes through the fields one by one.
func (a *Allocation) runs(w WorkloadSpec) bool {
	if a.Workload != w.Name {
		return false
	}
	w = w.effective()
	return a.Slot.IsZero() == (w.Schedule == nil) && a.Image == w.Image && a.Resources == w.Resources &&
		a.Launch == w.LaunchSpec.Fingerprint() && (a.Port == 0 || a.Port == w.Port) &&
		a.holds(w) && a.bounded(w.Runtime) && sameGPUs(a.GPU, w.GPU) && a.Digest == w.Digest()
}

// holds reports whether the allocation has the secrets and volumes the workload
// asks for, where it asks for them, and no others.
//
// One that has not started can still be given what is missing or outdated, so
// for it only what nobody asks for any more is a difference: nothing takes an
// attachment away from a copy that stays.
func (a *Allocation) holds(w WorkloadSpec) bool {
	secrets, volumes := make(map[string]bool), make(map[string]bool)
	for _, ref := range w.Secrets {
		secrets[ref.Name] = true
		if a.Phase != AllocationCreated && !a.hasSecret(ref) {
			return false
		}
	}
	for _, ref := range w.Volumes {
		volumes[ref.Name] = !ref.Shared
		if a.Phase != AllocationCreated && !a.hasVolume(ref) {
			return false
		}
	}
	for name := range a.Secrets {
		if !secrets[name] {
			return false
		}
	}
	for name := range a.Volumes {
		if !volumes[name] {
			return false
		}
	}
	// What it only reads is no more than a mount.
	for key := range a.Mounts {
		name, isVolume := strings.CutPrefix(key, volumeKey(""))
		if _, asked := volumes[name]; isVolume && !asked {
			return false
		}
	}
	return true
}

// hasSecret and hasVolume report whether one attachment is there as declared.
// Neither looks at who may write a volume now, which the volume itself says.
func (a *Allocation) hasSecret(ref SecretRef) bool {
	return a.Secrets[ref.Name] == ref.Version && a.mountedAt(secretKey(ref.Name), secretMount(ref))
}

func (a *Allocation) hasVolume(ref VolumeRef) bool {
	if ref.Shared {
		return a.Mounts[volumeKey(ref.Name)] == volumeMount(ref)
	}
	_, held := a.Volumes[ref.Name]
	return held && a.mountedAt(volumeKey(ref.Name), volumeMount(ref))
}

func (a *Allocation) mountedAt(key, want string) bool {
	at, known := a.Mounts[key]
	return !known || at == want
}

// bounded reports whether an agent allocation holds the ceiling and the tools
// its runtime declares now. Lowering either one has to reach the copies that
// already run, or it limits nothing.
func (a *Allocation) bounded(runtime *AgentRuntime) bool {
	if runtime == nil {
		return true
	}
	return (a.Budget.IsZero() || a.Budget == runtime.Budget) &&
		(a.Envelope == "" || a.Envelope == ToolFingerprint(runtime.Tools))
}

func secretKey(name string) string { return "secret:" + name }
func volumeKey(name string) string { return "volume:" + name }

func secretMount(ref SecretRef) string {
	switch {
	case len(ref.Env) > 0:
		return "env " + strings.Join(ref.Env, ",")
	case ref.Key != "":
		return ref.MountPath + " (" + ref.Key + ")"
	}
	return ref.MountPath
}

func volumeMount(ref VolumeRef) string {
	if ref.Shared {
		return ref.MountPath + " (shared)"
	}
	if ref.ReadOnly {
		return ref.MountPath + " (read-only)"
	}
	return ref.MountPath
}

// ObserveSecret and ObserveVolume add to evidence where an attachment sits in
// the container, so that a goal moving it can be told from one that does not.
func ObserveSecret(observed map[string]string, ref SecretRef) {
	observed["mounted_at"] = secretMount(ref)
}

func ObserveVolume(observed map[string]string, ref VolumeRef) {
	observed["mounted_at"] = volumeMount(ref)
	if ref.Shared {
		observed["shared"] = "true"
	}
}

// mounted records where evidence says an attachment sits.
func (a *Allocation) mounted(key, at string) {
	if at == "" {
		delete(a.Mounts, key)
		return
	}
	if a.Mounts == nil {
		a.Mounts = make(map[string]string)
	}
	a.Mounts[key] = at
}

// ToolFingerprint identifies a tool envelope, whatever order it is written in.
func ToolFingerprint(tools []ToolGrant) string {
	lines := make([]string, 0, len(tools))
	for _, tool := range tools {
		lines = append(lines, fmt.Sprintf("%q %q %t", tool.Name, tool.Scope, tool.Mutating))
	}
	slices.Sort(lines)
	return digestOf(strings.Join(lines, "\n"))
}

// Exhausted reports whether this allocation has consumed its budget.
//
// An exhausted agent is not failed: it stopped because it hit a ceiling that was
// declared for it. Distinguishing the two matters, because restarting an
// exhausted agent just burns the same budget again.
func (a *Allocation) Exhausted() bool {
	if a == nil || a.Budget.IsZero() {
		return false
	}
	return a.Spent.Exhausts(a.Budget)
}

// Drained reports whether a draining allocation has finished its work and is
// safe to stop without destroying task context.
func (a *Allocation) Drained() bool {
	return a != nil && a.Draining && a.Task == ""
}

// mayRun reports whether an allocation runs, as far as anybody knows. One that has its
// network is started next. If the server ended before it was told how that went, the
// copy may run without anybody having said so, and it has to be stopped like any other.
func (a *Allocation) mayRun() bool {
	return a.Phase == AllocationRunning || a.Phase == AllocationCreated && a.Address != ""
}

// ReadyAt reports whether the allocation is ready and that readiness has not
// expired. Goal satisfaction must use this rather than the raw Ready flag, so a
// stale observation cannot keep a dead workload looking healthy.
func (a *Allocation) ReadyAt(now time.Time) bool {
	if a == nil || !a.Ready {
		return false
	}
	return a.ReadyExpiresAt.IsZero() || now.Before(a.ReadyExpiresAt)
}

// ReadyFor reports how long the allocation has been continuously ready.
//
// It is zero unless readiness is currently held and unexpired, so an allocation
// that has stopped being measured contributes nothing to a hold rather than
// carrying its last known duration forward.
func (a *Allocation) ReadyFor(now time.Time) time.Duration {
	if !a.ReadyAt(now) || a.ReadySince.IsZero() || now.Before(a.ReadySince) {
		return 0
	}
	return now.Sub(a.ReadySince)
}

// servedPort is the port this allocation listens on. The goal's may already be
// another one, for the copy that is to replace it.
func (a *Allocation) servedPort(declared int) int {
	if a.Port > 0 {
		return a.Port
	}
	return declared
}

type AllocationPhase string

const (
	AllocationCreated AllocationPhase = "created"
	AllocationRunning AllocationPhase = "running"
	AllocationStopped AllocationPhase = "stopped"
)

type Route struct {
	Host     string `json:"host"`
	Path     string `json:"path,omitempty"`
	Workload string `json:"workload"`
	Port     int    `json:"port"`
	Exposure string `json:"exposure"`
	// Node is where the gateway serving this route runs. Empty means that was
	// never recorded.
	Node string `json:"node,omitempty"`
	// Aliases are the names it is served under besides the host.
	Aliases []string `json:"aliases,omitempty"`
	// Fingerprint identifies the snapshot the gateway was given. Empty means
	// that is not known, so it has to be given the current one.
	Fingerprint string `json:"fingerprint,omitempty"`
	// Rules identifies what the gateway was told to block, see RulesFingerprint.
	Rules string `json:"rules,omitempty"`
	// Login identifies who the gateway was told to let in, see LoginFingerprint.
	Login string `json:"login,omitempty"`
	// Reachable is what the last request through the gateway found, and
	// ReachableExpiresAt is how long that holds.
	Reachable          bool      `json:"reachable,omitempty"`
	ReachableExpiresAt time.Time `json:"reachable_expires_at,omitempty"`
	// Problem says why the last request was not answered.
	Problem string `json:"problem,omitempty"`
	// Leftover lists nodes the route moved away from, whose gateways may still
	// serve it.
	Leftover []string `json:"leftover,omitempty"`
	// Handover says that the leftovers answered when the route was moved, and serve
	// the same as the gateway that takes over. They go on until that one answers, see
	// handingOver.
	Handover bool `json:"handover,omitempty"`
	// AnsweredAt is when the gateway on this node first answered for the route.
	AnsweredAt time.Time `json:"answered_at,omitempty"`
}

// Queue is pending work agent instances pull from.
//
// A queue exists so that agent replicas can be scaled against observed demand
// rather than a fixed count. It is an explicit object for the same reason a
// Volume is: the thing that determines how many workers are needed has to be
// nameable independently of the workers themselves.
type Queue struct {
	// Name identifies the queue within the cluster.
	Name string `json:"name"`
	// Workload is the agent workload authorized to pull from it. A queue serves
	// one workload, so a scaling decision has an unambiguous subject.
	Workload string `json:"workload"`
	// Depth is the number of tasks waiting, from queue evidence rather than from
	// any agent's report of its own backlog.
	Depth int `json:"depth"`
	// InFlight is the number of tasks currently held by agent instances.
	InFlight int `json:"in_flight"`
	// MaxWorkers caps how far queue depth may scale this workload. Demand-driven
	// scaling without a ceiling is how a queue spike becomes a spend incident.
	MaxWorkers int `json:"max_workers"`
	// ObservedAt is when depth was last measured. Scaling on a stale depth would
	// keep adding workers for work that has already drained.
	ObservedAt time.Time `json:"observed_at,omitempty"`
}

// DesiredWorkers is how many agent instances the observed depth justifies,
// bounded by MaxWorkers.
//
// running counts workers holding a task. Only waiting depth calls for
// another one. Counting both would double-count every task at the moment it is
// picked up and oscillate the replica count.
func (q *Queue) DesiredWorkers(running int) int {
	if q == nil {
		return running
	}
	if q.MaxWorkers <= 0 {
		return 0
	}
	running = max(0, running)
	if q.Depth >= q.MaxWorkers-running {
		return q.MaxWorkers
	}
	return running + max(0, q.Depth)
}

// HandoffPhase is how far a volume move has progressed.
//
// The phases are ordered and each is entered only on evidence from the last.
// A move that stalls stays in its phase rather than advancing on assumption.
type HandoffPhase string

const (
	// HandoffQuiesced means the writer has stopped and the data is at rest.
	HandoffQuiesced HandoffPhase = "quiesced"
	// HandoffSnapshotted means a verified snapshot exists to move.
	HandoffSnapshotted HandoffPhase = "snapshotted"
	// HandoffTransferred means the target node holds a verified copy. The
	// origin is still authoritative at this point.
	HandoffTransferred HandoffPhase = "transferred"
	// HandoffAdopted means ownership moved. This is the only irreversible step.
	HandoffAdopted HandoffPhase = "adopted"
)

// VolumeHandoff records an in-progress move between nodes.
type VolumeHandoff struct {
	// From and To are the origin and target nodes.
	From string `json:"from"`
	To   string `json:"to"`
	// Phase is how far the move has progressed.
	Phase HandoffPhase `json:"phase"`
	// Snapshot is the verified snapshot being moved.
	Snapshot string `json:"snapshot,omitempty"`
	// Checksum is what the target must reproduce to prove it holds the data.
	Checksum string `json:"checksum,omitempty"`
}

type AgentDescriptor struct {
	ID           string       `json:"id"`
	Role         string       `json:"role"`
	Capabilities []ActionKind `json:"capabilities"`
	// Upkeep marks an agent that is asked even when the goal is met. What it
	// looks after is not part of any goal: a node being drained, or the copies a
	// returned node still runs, leave every goal satisfied.
	Upkeep bool `json:"upkeep,omitempty"`
	// Shared marks an agent whose proposals are computed from the workloads of
	// every goal, so all of them have to be freshly measured before it is asked.
	Shared bool `json:"shared,omitempty"`
}

type Agent interface {
	Descriptor() AgentDescriptor
	Propose(Goal, World) (Proposal, error)
}

type Proposal struct {
	ID               string   `json:"id"`
	AgentID          string   `json:"agent_id"`
	GoalID           string   `json:"goal_id"`
	BasedOnRevision  uint64   `json:"based_on_revision"`
	Reasoning        string   `json:"reasoning"`
	Actions          []Action `json:"actions"`
	ExpectedEvidence []Check  `json:"expected_evidence,omitempty"`
}

type ActionKind string

const (
	ActionPullImage        ActionKind = "pull_image"
	ActionCreateAllocation ActionKind = "create_allocation"
	ActionAttachNetwork    ActionKind = "attach_network"
	ActionMountSecret      ActionKind = "mount_secret"
	ActionCreateVolume     ActionKind = "create_volume"
	ActionAttachVolume     ActionKind = "attach_volume"
	ActionDetachVolume     ActionKind = "detach_volume"
	ActionSnapshotVolume   ActionKind = "snapshot_volume"
	ActionRestoreSnapshot  ActionKind = "restore_snapshot"
	ActionBackupSnapshot   ActionKind = "backup_snapshot"
	ActionQuiesceVolume    ActionKind = "quiesce_volume"
	ActionTransferVolume   ActionKind = "transfer_volume"
	ActionAdoptVolume      ActionKind = "adopt_volume"
	ActionPruneSnapshots   ActionKind = "prune_snapshots"
	// ActionCollectImages reclaims image and snapshot storage no allocation
	// references. It is separate from prune_snapshots, which retains volume
	// recovery points; this reclaims the content-addressed layers underneath.
	ActionCollectImages   ActionKind = "collect_images"
	ActionVerifyBackup    ActionKind = "verify_backup"
	ActionDatabaseBackup  ActionKind = "database_backup"
	ActionStartAllocation ActionKind = "start_allocation"
	ActionStopAllocation  ActionKind = "stop_allocation"
	// ActionRestartAllocation stops the process of a copy that runs and does not serve
	// and starts it again in the same place, with the same data and address.
	ActionRestartAllocation ActionKind = "restart_allocation"
	ActionDeleteAllocation  ActionKind = "delete_allocation"
	ActionPublishRoute      ActionKind = "publish_route"
	// ActionRemoveRoute makes a gateway stop serving a host.
	ActionRemoveRoute ActionKind = "remove_route"
	// ActionApplyPolicy tells a node what its workloads may connect to and who
	// may connect to them. The kernel compiles it from typed intent, and the
	// node makes the rules, so no script ever travels from one to the other.
	ActionApplyPolicy ActionKind = "apply_policy"
	// ActionPublishZone installs the service names a node's resolver answers.
	// Like a route snapshot it carries the complete set, so a name the control
	// plane withdrew cannot survive through incremental drift.
	ActionPublishZone ActionKind = "publish_zone"
	// ActionGrantTools installs an agent allocation's tool envelope before it
	// starts. Granting is a separate authorized step rather than a field read at
	// start time, so the blast radius appears in the event log as its own
	// decision.
	ActionGrantTools ActionKind = "grant_tools"
	// ActionDrainAllocation tells an agent instance to stop accepting work and
	// finish what it holds. It is the agent equivalent of quiescing a volume:
	// the step that makes the following stop non-destructive.
	ActionDrainAllocation ActionKind = "drain_allocation"
	// ActionCordonNode stops a node attracting new allocations without touching
	// what already runs on it.
	//
	// Draining deliberately has no action of its own. A drain is a cordon
	// followed by ordinary stop and delete actions on that node's allocations,
	// which means evacuation passes through the same authorization, disruption
	// budget, and stateful-data gates as any other removal. A dedicated
	// drain_node action would be a second path to the same destruction with its
	// own policy to keep in step, and the two would eventually disagree.
	ActionCordonNode ActionKind = "cordon_node"
	// ActionUncordonNode returns a node to service.
	ActionUncordonNode ActionKind = "uncordon_node"
	// ActionAbandonAllocation stops counting on a replica whose node is lost, so
	// that a replacement can be placed. The copy is remembered
	// and no node is reached.
	ActionAbandonAllocation ActionKind = "abandon_allocation"
	// ActionReclaimAllocation takes the copy of a node that returned back into
	// service, when nothing replaced it. It reaches no node either.
	ActionReclaimAllocation ActionKind = "reclaim_allocation"
	// ActionRemoveAbandoned stops and deletes an abandoned copy on the node that
	// still holds it.
	ActionRemoveAbandoned ActionKind = "remove_abandoned"
	// ActionProbeReadiness asks a node to measure whether an allocation is
	// serving, and is the only action here that changes nothing.
	//
	// Readiness has to be measured where the workload runs, and the control
	// plane is a separate process from every node. It travels as an action so it
	// inherits the trust boundary the protocol already has: a signed envelope
	// bound to one node with a short expiry, answered with evidence the node
	// signs with its own identity. Inventing a second message type for it would
	// mean a second path with its own authentication to keep correct.
	//
	// No agent is granted it. The engine issues it directly, because a
	// measurement an agent could request on its own schedule is a measurement an
	// agent could time to its advantage.
	ActionProbeReadiness ActionKind = "probe_readiness"
	// ActionLookupImage asks a node what a registry has under the rule a goal follows it
	// by. Like a probe it changes nothing, and no agent is granted it.
	ActionLookupImage ActionKind = "lookup_image"
	// ActionBeginInit writes down that an init step is about to run, before anybody is
	// told to run it. It reaches no node.
	ActionBeginInit ActionKind = "begin_init_step"
	// ActionStartInit runs that step on the node.
	ActionStartInit ActionKind = "start_init_step"
)

type Action struct {
	ID        string     `json:"id"`
	Kind      ActionKind `json:"kind"`
	Target    string     `json:"target"`
	Workload  string     `json:"workload,omitempty"`
	Node      string     `json:"node,omitempty"`
	Image     string     `json:"image,omitempty"`
	Replica   int        `json:"replica,omitempty"`
	Resources Resources  `json:"resources,omitempty"`
	// GPU is what a create_allocation action asks for in GPUs, and Devices the ones that
	// the copy gets.
	GPU      *GPURequest `json:"gpu,omitempty"`
	Devices  []string    `json:"devices,omitempty"`
	Port     int         `json:"port,omitempty"`
	Exposure string      `json:"exposure,omitempty"`
	// Launch is how a create_allocation action starts the workload's process.
	// It travels with the reservation so the node holds everything it needs to
	// start the container again without the server.
	Launch *LaunchSpec `json:"launch,omitempty"`
	// Job marks a create_allocation action as a copy of a job, and says for which
	// run. The node starts such a copy once and never again.
	Job *JobTerms `json:"job,omitempty"`
	// Volume names the volume this action operates on.
	Volume *VolumeRef `json:"volume,omitempty"`
	// Snapshot names the snapshot to restore from.
	Snapshot string `json:"snapshot,omitempty"`
	// Engine names the database engine for a database_backup action.
	Engine string `json:"engine,omitempty"`
	// Retain is how many recent snapshots a prune keeps.
	Retain int `json:"retain,omitempty"`
	// DryRun asks a prune or collection to report what it would remove without
	// removing it.
	DryRun bool `json:"dry_run,omitempty"`
	// Zone carries the complete set of service names a publish_zone action
	// installs on a node's resolver.
	Zone *ServiceZone `json:"zone,omitempty"`
	// Route carries everything a publish_route action gives the gateway for its
	// host, the addresses to forward to included.
	Route *RouteSnapshot `json:"route,omitempty"`
	// Policy is what an apply_policy action has the node enforce.
	Policy *CompiledPolicy `json:"policy,omitempty"`
	// Protected lists the images a collect_images action must not reclaim. The
	// set is computed by the kernel from the world and travels inside the
	// signed action, so a node never decides for itself what is unreferenced.
	Protected []string `json:"protected,omitempty"`
	// Secret names the reference to mount. An action carries the reference, not
	// the material, so a proposal remains safe to log in full.
	Secret *SecretRef `json:"secret,omitempty"`
	// Tools is the grant envelope a grant_tools action installs. Like a secret
	// reference, these are capability names and scopes, never credentials.
	Tools []ToolGrant `json:"tools,omitempty"`
	// Budget is the ceiling a create_allocation action reserves for an agent
	// instance. It is empty for ordinary workloads.
	Budget Budget `json:"budget,omitempty"`
	// Reason records why a node was taken out of service. It is carried on the
	// action so the explanation lands in durable history beside the decision
	// rather than only in whatever log the proposer happened to write.
	Reason string `json:"reason,omitempty"`
	// Probe carries what a readiness measurement should look at. It travels in
	// the signed envelope so the node measures what was authorized rather than
	// deciding for itself what readiness means for a workload.
	Probe *ProbeTarget `json:"probe,omitempty"`
	// Update is the rule a lookup_image action follows the registry by.
	Update    *ImageUpdate `json:"update,omitempty"`
	DependsOn []string     `json:"depends_on,omitempty"`
	// UID names the copy that is meant. The control plane fills it in once a plan is
	// authorized, see Identify. The node refuses to touch another one.
	UID string `json:"uid,omitempty"`
	// Group and Digest are what a create_allocation action makes a copy from for a
	// workload with containers.
	Group  *ContainerGroup `json:"group,omitempty"`
	Digest string          `json:"digest,omitempty"`
	// Init names the attempt at an init step that an action is about.
	Init *InitAttempt `json:"init,omitempty"`
}

// Check declares evidence a proposal must produce before it is considered
// complete. The kernel requires these declarations up front so that an agent
// states its success criteria before acting.
const (
	CheckAllocationReady = "allocation_ready"
	CheckRouteReachable  = "route_reachable"
	// CheckAgentReady is readiness for an agent workload. An agent is ready when
	// it has reached its provider with budget remaining, which a TCP accept does
	// not establish: an agent runtime can be listening and unable to work.
	CheckAgentReady = "agent_ready"
	// CheckJobStarted is what a started copy of a job is held to. A job is never
	// ready: by the time anybody asks, it may have finished.
	CheckJobStarted = "job_started"
	// CheckAllocationDrained is proof an agent instance finished its task and
	// holds no work, which is what makes stopping it safe.
	CheckAllocationDrained = "allocation_drained"
	// CheckInitStep is what a started init step is held to: that there is an answer about
	// it. It may be running, and it may be over already.
	CheckInitStep = "init_step"
)

type Check struct {
	Kind   string `json:"kind"`
	Target string `json:"target"`
	Want   string `json:"want"`
}

type Evidence struct {
	Kind   string `json:"kind"`
	Target string `json:"target"`
	// Source names what produced the evidence. Executor-produced and
	// probe-produced evidence are deliberately distinguishable.
	Source string `json:"source,omitempty"`
	// ObservedAt and ExpiresAt bound how long an observation may be trusted. A
	// readiness observation is a perishable fact, not a permanent one: the
	// service can stop serving at any time after it was measured.
	ObservedAt time.Time         `json:"observed_at,omitempty"`
	ExpiresAt  time.Time         `json:"expires_at,omitempty"`
	Observed   map[string]string `json:"observed"`
}

// Fresh reports whether the observation can still be trusted at the given time.
// Evidence without an expiry is treated as fresh, because state-change evidence
// such as allocation.created does not decay.
func (e Evidence) Fresh(now time.Time) bool {
	return e.ExpiresAt.IsZero() || now.Before(e.ExpiresAt)
}

type EventType string

// GoalRemoved tells the withdrawal of a goal that has left nothing behind from that of
// one whose workload keeps running.
const GoalRemoved = "removed"

const (
	// EventGoalSubmitted carries the goal document an operator, a repository, or
	// the server's own scenario file asked for. The latest one for a goal is what
	// the server drives, so a restart rebuilds its goals from history.
	EventGoalSubmitted EventType = "goal.submitted"
	// EventGoalWithdrawn ends that. Nothing the goal created is removed.
	EventGoalWithdrawn EventType = "goal.withdrawn"
	// EventGoalLeaving says that a goal is over and that what it created is to go: its
	// route and its copies, and no volume. Once nothing is left the goal is withdrawn,
	// with GoalRemoved as the kind of that event.
	EventGoalLeaving EventType = "goal.leaving"
	// EventGoalAccepted marks the start of a run toward a goal.
	EventGoalAccepted     EventType = "goal.accepted"
	EventProposalCreated  EventType = "proposal.created"
	EventProposalApproved EventType = "proposal.approved"
	EventProposalDenied   EventType = "proposal.denied"
	EventActionDispatched EventType = "action.dispatched"
	EventActionCompleted  EventType = "action.completed"
	// EventObservationRecorded carries probe evidence produced independently
	// of the executor that performed the mutation.
	EventObservationRecorded EventType = "observation.recorded"
	EventGoalAchieved        EventType = "goal.achieved"
	EventGoalBlocked         EventType = "goal.blocked"
	// EventGoalCompensating records that an operator-approved rollback changed
	// which version the goal effectively names. It is part of every run the
	// compensation is in force for, so history shows a workload was deliberately
	// running something other than what its goal document says.
	EventGoalCompensating EventType = "goal.compensating"
	// EventEpochStarted says that another controller goes on with this history, see
	// NextEpoch.
	EventEpochStarted EventType = "epoch.started"
	// EventSourceApplied says which commit of the repository the goals are from, and
	// EventSourceAccepted that an operator agreed to one that does not follow the last.
	EventSourceApplied  EventType = "source.applied"
	EventSourceAccepted EventType = "source.accepted"
)

type Event struct {
	Sequence   uint64    `json:"sequence"`
	At         time.Time `json:"at"`
	Type       EventType `json:"type"`
	Actor      string    `json:"actor"`
	GoalID     string    `json:"goal_id"`
	ProposalID string    `json:"proposal_id,omitempty"`
	ActionID   string    `json:"action_id,omitempty"`
	// Target names what the event acted on. It is recorded at dispatch, before
	// any evidence exists, so an action that never completed can still be
	// attributed to the allocation or route it was about.
	Target        string    `json:"target,omitempty"`
	Kind          string    `json:"kind,omitempty"`
	WorldRevision uint64    `json:"world_revision"`
	Message       string    `json:"message"`
	Evidence      *Evidence `json:"evidence,omitempty"`
	// Goal is the document a goal.submitted event records.
	Goal *Goal `json:"goal,omitempty"`
	// Generation is the version of the goal that event made the current one. Events from
	// before it was recorded have none, and it is counted again from the documents.
	Generation uint64 `json:"generation,omitempty"`
	// Epoch is the one an epoch.started event begins.
	Epoch string `json:"epoch,omitempty"`
}

type Scenario struct {
	Goal  Goal  `json:"goal"`
	World World `json:"world"`
}
