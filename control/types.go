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

// Goal declares one workload and, optionally, the route that publishes it.
type Goal struct {
	// Version of the goal format.
	APIVersion string `json:"api_version"`
	// Unique identifier of the goal. Lowercase letters, digits and dashes, at most 63
	// characters. Submitting a goal with an existing ID replaces that goal.
	ID string `json:"id"`
	// Purpose of the workload, in plain language. Recorded in the event log and not used for
	// authorization. Must not be empty.
	Objective string `json:"objective"`
	// The service, job or agent to run.
	Workload WorkloadSpec `json:"workload"`
	// Publishes the workload through a gateway. Default: the workload is reachable only from
	// other workloads and from its node. Rejected for a job.
	Route *RouteSpec `json:"route,omitempty"`
	// Nodes that may run the workload.
	Constraints Constraints `json:"constraints"`
	// Shifts traffic to a new image in steps. Default: each new replica receives an equal
	// share of traffic as soon as it is ready. Requires a route and at least two replicas.
	Canary *Canary `json:"canary,omitempty"`
	// Deploys new images from the registry automatically. Default: the goal runs the image
	// that it names. Rejected for jobs, agents, workloads with several images, attested
	// images, and on a server with `--require-signed-images`.
	Update *ImageUpdate `json:"update,omitempty"`
	// Result of following the registry. Written by the server and rejected in a submitted
	// goal.
	Updated *UpdateState `json:"updated,omitempty"`
	// Kubernetes objects that the goal was converted from. Does not affect any decision. See
	// KubernetesForm.
	Kubernetes *KubernetesForm `json:"kubernetes,omitempty"`
	// AcceptedAt is since when this goal's schedule applies. The server fills it
	// in from its history, and it is no part of the document: without it nothing
	// says which scheduled times were missed and which came before the goal.
	AcceptedAt time.Time `json:"-"`
	// Generation counts the versions of this goal, from 1. The server fills it in from its
	// history, and it is no part of the document either. See Succeeds.
	Generation uint64 `json:"-"`
}

// WorkloadSpec describes what to run, in one of two forms. The short form is a single
// container, declared with `image`, `port`, `resources`, `gpu`, `command`, `args`, `env`,
// `files` and `user`. The long form declares each container in `containers`, and rejects
// those fields.
type WorkloadSpec struct {
	// Unique name of the workload. Other workloads reach it as `NAME.a4s.internal`. Lowercase
	// letters, digits and dashes, at most 63 characters.
	Name string `json:"name"`
	// Container image pinned by digest, as in `registry.example/app:1.4@sha256:DIGEST`. The
	// tag is informational. Required unless `containers` is set.
	Image string `json:"image"`
	// Required. Number of replicas, at least 1. A workload with volumes has exactly 1.
	Replicas int `json:"replicas"`
	// TCP port that the process listens on, 1 to 65535. Required for a service in the short
	// form, optional for jobs and agents. With `containers`, set `ports` on each container
	// instead.
	Port int `json:"port"`
	// CPU and memory of each replica. a4s reserves them on the node and enforces them as
	// limits. Required unless `containers` is set.
	Resources Resources `json:"resources"`
	// GPUs of each replica. With `containers`, set it on the container that uses them.
	GPU *GPURequest `json:"gpu,omitempty"`
	// Must be `false`. a4s does not run privileged containers.
	Privileged bool `json:"privileged,omitempty"`
	// Marks a workload that keeps data. Requires `volumes` and exactly one replica. A
	// workload with volumes is treated as stateful even if this is `false`.
	Stateful bool `json:"stateful,omitempty"`
	// LaunchSpec is how the process starts. Its fields sit directly on the
	// workload: command, args, env, and files.
	LaunchSpec
	// Encrypted secrets that the workload uses. A goal contains references and never values.
	Secrets []SecretRef `json:"secrets,omitempty"`
	// Persistent directories on the node. Require exactly one replica, which runs on the node
	// that holds the data. Replacing the replica of a service needs the `destroy-stateful`
	// approval or a grant.
	Volumes []VolumeRef `json:"volumes,omitempty"`
	// Database engine that the workload runs. Only `postgres` is accepted. Not enabled in
	// `a4s node`: a goal that sets it never becomes ready. Omit it to run a database as a
	// service.
	//
	// The files of a running database are inconsistent when copied, and it is ready only when
	// it accepts connections. The engine tells the kernel and the planners so.
	Engine string `json:"engine,omitempty"`
	// Budget and tools of an AI agent. Not enabled in `a4s server` and `a4s node`: a goal
	// that sets it can be simulated but not run. Omit it to run an agent as a service or a
	// job.
	//
	// This is a kind of workload and not a planner. It holds tool grants, proposes no plans,
	// and shares no authority path with an AgentDescriptor.
	Runtime *AgentRuntime `json:"runtime,omitempty"`
	// Connections that the workload accepts and opens. An empty policy denies all of them,
	// except those that a4s requires. Default: traffic is not filtered. Required in
	// production.
	//
	// Filtering is opt-in, because a rule that nobody declared would look like an error of
	// the application.
	Policy *NetworkPolicy `json:"policy,omitempty"`
	// Runs the workload as a job instead of a service. A run succeeds when its container
	// exits with code 0.
	Schedule *Schedule `json:"schedule,omitempty"`
	// Action when the node of a replica is unreachable for 5 minutes: `replace` starts a
	// replacement on another node, `wait` keeps the replica assigned to its node. Default:
	// `replace`, or `wait` for a workload with volumes, which rejects `replace`. `wait` also
	// prevents two versions from running at once during an update.
	//
	// The time is NodeFailureGrace.
	NodeLoss string `json:"node_loss,omitempty"`
	// Distribution of the replicas across failure domains. Default: no restriction.
	Placement *Placement `json:"placement,omitempty"`
	// Signed statement of the builder that it produced the image, verified before the image
	// is pulled. Required on a server with `--require-signed-images`, the default in
	// production.
	//
	// It travels with the goal, so that verification does not depend on a service on the
	// network.
	Attestation *SignedAttestation `json:"attestation,omitempty"`
	// Signed statement for the image that an approved rollback returns to.
	RollbackAttestation *SignedAttestation `json:"rollback_attestation,omitempty"`
	// ContainerGroup is the long form of a workload, with several containers. A workload
	// that has any leaves Image, Port, Resources, and the launch settings empty, because
	// each container has its own. See Effective.
	ContainerGroup
	// Update order for a workload with one replica. `start_first` (default) starts the new
	// version before it stops the old one, if a node has room. `stop_first` never runs both
	// at once. Workloads with volumes always stop first and reject `start_first`.
	Replace string `json:"replace,omitempty"`
	// Order in which replicas start for the first time. `by_replica` starts a replica when all
	// replicas with a lower number are ready, as some databases need it to form a cluster. A
	// replica that already has a volume does not wait. Requires volumes with `each`. Default:
	// no order.
	StartOrder string `json:"start_order,omitempty"`
	// Additional names below `cluster.local` that other workloads can have too, at most 16. A
	// name leads to all ready replicas of these workloads on the node. Changing the names does
	// not restart the workload. Used by the Kubernetes add-on for Services that select pods.
	Names []string `json:"names,omitempty"`
	// Time limits after which a4s repairs a replica that runs but does not serve. Default: 3
	// minutes after a start and 1 minute later on, or 10 minutes for both with volumes.
	Health *Health `json:"health,omitempty"`
}

// Scheduled reports whether this workload runs on a schedule rather than being
// held up continuously.
func (w WorkloadSpec) Scheduled() bool { return w.Schedule != nil }

// AgentRuntime declares the budget and the tools of an AI agent. It is not enabled in `a4s
// server` and `a4s node`: a goal that uses it can be simulated but not run.
//
// Unlike Engine, which is a string, it is structured: the budget, the tools and the provider
// are inputs of the policy that the kernel enforces for each workload.
type AgentRuntime struct {
	// Required. Runtime contract that the image implements. Only `a4s.agent/v1` is accepted.
	Name string `json:"name"`
	// Required. Identifier of the model provider. The agent runs only on a node that can
	// reach it.
	Provider string `json:"provider"`
	// Required. Identifier of the model. Use an exact version: a4s cannot detect that a
	// provider has changed what an alias refers to.
	Model string `json:"model"`
	// Required. Maximum consumption of one replica. The agent is stopped when it reaches any
	// of the limits.
	Budget Budget `json:"budget"`
	// List of the tools that the agent may call, at most 32. All other calls are denied.
	Tools []ToolGrant `json:"tools,omitempty"`
	// Work queue that the agent takes tasks from. Default: none, and each replica runs a
	// single task.
	Queue string `json:"queue,omitempty"`
}

// Budget limits what one replica of an agent may consume. All fields are required and must be
// at least 1.
//
// It is separate from Resources: a CPU limit bounds how fast an agent spends money, and not
// how much. The kernel schedules against both.
type Budget struct {
	// Maximum number of model tokens.
	Tokens int `json:"tokens"`
	// Maximum cost, in thousandths of a currency unit.
	CostMillis int `json:"cost_millis"`
	// Maximum elapsed time, in seconds.
	WallSeconds int `json:"wall_seconds"`
	// Maximum number of tool calls.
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

// ToolGrant allows an agent to call one tool.
//
// It is deliberately not an ActionKind. Planners propose typed actions that the kernel
// executes, and agents call tools that act outside a4s. A shared vocabulary would make it
// possible to grant a workload a change of the infrastructure.
type ToolGrant struct {
	// Required. Tool name, unique within the agent.
	Name string `json:"name"`
	// Required. What the tool may access, such as a repository or a bucket prefix.
	Scope string `json:"scope"`
	// Marks a tool that changes state outside a4s. Granting it requires the
	// `agent-mutating-tools` approval. Default: `false`.
	Mutating bool `json:"mutating,omitempty"`
}

// VolumeRef declares a volume of the workload: a directory on one node that outlives the
// replicas. a4s never deletes a volume.
type VolumeRef struct {
	// Required. Unique name of the volume. It belongs to one goal. Lowercase letters, digits
	// and dashes, at most 63 characters.
	Name string `json:"name"`
	// Absolute path in the container. Required in the short form. With `containers`, set the
	// path in `mounts` instead.
	MountPath string `json:"mount_path"`
	// Mounts the volume without write access. Default: `false`.
	ReadOnly bool `json:"read_only,omitempty"`
	// Mounts a volume of another goal, which can keep writing to it. Requires ReadOnly, and a
	// workload with `schedule` or `containers`. The volume must exist.
	Shared bool `json:"shared,omitempty"`
	// Gives each replica a volume of its own. Replica 0 has the volume `NAME`, replica 1 the
	// volume `NAME-1`, and so on. Required for every volume of a workload with several
	// replicas or with `every_node`. Each replica can then be reached by its own name, such as
	// `db-1.db.a4s.internal`. Default: `false`.
	Each bool `json:"each,omitempty"`
	// Set by the control plane for a volume that Each made: the name in the goal. Rejected in
	// a submitted goal.
	As string `json:"as,omitempty"`
	// Set by the control plane when it restores a snapshot. Has no effect in a goal.
	Checksum string `json:"checksum,omitempty"`
	// User and group that own the volume. Applied only when the volume is created. Default:
	// the user of the first container that writes to it. Requires `containers`.
	Owner *VolumeOwner `json:"owner,omitempty"`
	// Other workloads that may mount this volume with Shared, at most 8. Default: any job,
	// and no service.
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
	// Held names the workloads that have written to it, in the order in which they came. A
	// volume outlives its goal, and what is in it is still theirs.
	Held []string `json:"held,omitempty"`
	// Backups records which snapshots have been shipped off-host, by id. A
	// snapshot that exists only on the volume's own node does not survive the
	// loss of that node, which is the failure backups exist for.
	Backups map[string]string `json:"backups,omitempty"`
}

// SecretRef refers to a secret. It never contains the value.
//
// A goal is part of proposals, events and the durable log. A type without a field for a value
// cannot leak one, however it is serialized or logged.
type SecretRef struct {
	// Required. Identifier of the secret, unique within the workload. For a secret from `a4s
	// seal`, the name that it was sealed under. Lowercase letters, digits, dots, dashes and
	// underscores, at most 63 characters.
	Name string `json:"name"`
	// Pinned version: `sha256:` and the digest of the encrypted file, or the version given to
	// `a4s seal`, at most 64 characters. Changing it replaces the replicas. Required unless
	// From is set.
	//
	// See IsSecretFile.
	Version string `json:"version"`
	// Encrypted file beside the goal document, as a path relative to the document. Replaces
	// Version. The file name must contain `.enc.`, as in `web.enc.yaml`.
	From string `json:"from,omitempty"`
	// Absolute path of the file in the container. Required in the short form unless Env is
	// set. With `containers`, set the path in `mounts` instead.
	MountPath string `json:"mount_path"`
	// Entry of the encrypted file to mount at MountPath. Required for an encrypted file
	// unless Env is set. With `containers`, set it in `mounts` or `env` instead.
	Key string `json:"key,omitempty"`
	// Entries of the encrypted file that become environment variables of the same name, at
	// most 128. Cannot be combined with Key and MountPath. With `containers`, use `env` of
	// the container instead.
	Env []string `json:"env,omitempty"`
	// Structure of the secret: `raw` is one value, `map` is a JSON object of values. Default:
	// `raw`. Encrypted files require `map`. Requires `containers`.
	Format string `json:"format,omitempty"`
}

// RouteRule selects requests that the gateway answers with status 404 and does not forward. A
// request is blocked if it matches everything that the rule sets. `path` or `header` is
// required.
type RouteRule struct {
	// Exact path, or a prefix if it ends in `*`. Matching ignores case.
	Path string `json:"path,omitempty"`
	// Request header that must be present, with any value.
	Header string `json:"header,omitempty"`
	// Regular expression for the value of Header. A request is forwarded if the whole value
	// matches.
	Unless string `json:"unless,omitempty"`
}

// RouteSpec publishes a workload under a host name.
type RouteSpec struct {
	// DNS name that clients request, such as `app.example.com`.
	Host string `json:"host"`
	// Additional DNS names for the same route, at most 16, in lowercase. Each has its own
	// certificate. `*.example.com` matches the names directly below `example.com`.
	Aliases []string `json:"aliases,omitempty"`
	// TCP port that the gateway listens on, usually 443. On 80 it serves plain HTTP without a
	// certificate.
	Port int `json:"port"`
	// Clients that may connect. `public`: any client, with a certificate from a public
	// authority. Requires the `public-route` approval. `tailnet`: only clients in the
	// tailnet, with a certificate that the gateway issues.
	Exposure string `json:"exposure"`
	// Identifier of the node whose gateway serves the route, which must be the one that DNS
	// points to. No other node takes over. Default: a4s chooses. Required with Path and in
	// production.
	Node string `json:"node,omitempty"`
	// Requests that the gateway answers with status 404 instead of forwarding them, at most
	// 32 rules.
	Block []RouteRule `json:"block,omitempty"`
	// Adds a `Strict-Transport-Security` header to every response and replaces that of the
	// workload. Rejected on port 80.
	HSTS *HSTS `json:"hsts,omitempty"`
	// Requires a user name and a password before a request reaches the workload. Rejected on
	// port 80.
	Login *RouteLogin `json:"login,omitempty"`
	// Limits the route to this path and everything below it, such as `/reports`. The workload
	// receives the full path. Goals with different paths can share a host if Node, Port and
	// Exposure are the same. At most 128 characters, without a slash at the end.
	Path string `json:"path,omitempty"`
	// Maximum size of a request body, in KiB. Default: 0, no limit.
	MaxBodyKB int `json:"max_body_kb,omitempty"`
	// Checks that the route must pass to count as reachable, at most 8. Default: any response
	// except status 502, 503 and 504.
	Expect []RouteCheck `json:"expect,omitempty"`
}

// Constraints restrict the nodes that may run a workload. A node must satisfy all of them.
type Constraints struct {
	// Labels that the node must have in the inventory of the server, with exactly these
	// values.
	RequiredLabels map[string]string `json:"required_labels,omitempty"`
	// Identifiers of the nodes that may run the workload. Default: any node. Required in
	// production.
	AllowedNodes []string `json:"allowed_nodes,omitempty"`
}

// Resources is an amount of CPU and memory.
type Resources struct {
	// CPU in thousandths of a core. 1000 is one core. At least 1.
	CPUMillis int `json:"cpu_millis"`
	// Memory in MiB. At least 1.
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
	for _, ref := range w.volumesOf(a.Replica) {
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
