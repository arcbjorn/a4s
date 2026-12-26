# Project status

Status date: 2026-12-24

Version: `0.2.0-dev`

The standard suite and cross-builds pass. A real service was started, broken and
brought back on a Linux machine. The migration checks pass. See
[verification results](#verification-results) for coverage of this build
and [security](security.md) for production blockers.

## Executive status

**Keep migration on hold.** The [architecture verification](architecture-verification.md)
traces the ten design invariants, the production agent roster and the launch
path. Start with one service on disposable Linux hosts. Neither an accepted
proposal nor a simulated `goal.achieved` establishes that the service is
serving the requested configuration.

The standard tests exercise two boundaries.

1. A deterministic agentic control loop can turn an outcome-oriented goal into
   bounded proposals, authorize the complete proposal against observed state,
   execute typed actions in a simulated world and evaluate readiness.
2. A Linux node can accept a short-lived signed action envelope, deduplicate it
   durably, and translate the container actions into containerd API calls
   through a narrow runtime contract.

Those boundaries are connected. A `RemoteExecutor` issues signed capabilities for
an authorized proposal, a node dispatches them, and the returned evidence
advances a world projection rebuilt from the durable event log. The end-to-end
acceptance suite drives a real control engine against a real node dispatcher over
the real protocol with test doubles for containerd, networking and the gateway.

Operator observations are projected on a copy before being written. The
server publishes that copy after recording and witnessing the observation.
An exclusive local writer lock protects each event log. CLI readers use a
verified snapshot and online backups describe the archived chain head.
Standby batches respect both record count and encoded response bytes. API
read errors are distinct from an empty history.

The server reconstructs the world from the base inventory and durable
history. Submitted goals and withdrawals survive restart and replicate
with history. Preserve the trusted base inventory and keys separately.
A goal that no longer validates against the inventory can be suspended.

Nodes prove possession of their enrolled key and can negotiate encrypted
sessions. The server does not prove its identity during enrollment and
replication responses are unsigned. Use a protected network or authenticated
tunnel. See [security](security.md) for the remaining production blockers.

## Implemented

This inventory includes library capabilities. The running server omits
the storage agent, and the node command leaves the database and agent
workload managers, specialized observers, queues and runtime API unset.
See [production wiring](architecture-verification.md#5-separate-available-actions-from-working-control-loops).

### Control kernel

- `a4s.io/v1alpha1` goal and observed-world types.
- Scenario normalization and strict JSON decoding.
- Deterministic placement and network agents.
- Agent identity checked against the authenticated descriptor supplied to the
  kernel.
- Per-agent action capability grants.
- Proposal action-count limit.
- World-revision binding and stale-proposal rejection. Every further action of an
  authorized plan is authorized again before it is sent, so a cordon, a revoked
  approval or a changed goal stops the rest.
- Ordered action dependencies.
- Whole-proposal simulation against a cloned world before mutation.
  Unknown or malformed checks and a stop following a drain of the same
  allocation in one proposal are refused before dispatch.
- Node health, placement-label, allowed-node, resource-capacity, replica-index,
  and image policy.
- Digest-pinned image requirement.
- Volume attachment marks the owner stateful through detach and replay.
  Recovery actions and successful evidence are bound to a recorded snapshot
  and checksum. Transfer and adoption recheck the move approval.
- Privileged workload rejection in v1alpha1.
- Database workloads with engine-consistent backup, connection-based readiness,
  and a raw snapshot of a running database refused.
- Agent workloads as a workload kind: pinned model and runtime, mandatory
  positive budget ceilings, scoped tool envelopes granted before start, mutating
  grants behind a separate approval, provider reachability and budget capacity
  as placement constraints, provider-and-budget readiness, monotonic spend
  evidence, drain-before-stop retirement, and queue-depth scaling capped by a
  worker ceiling the kernel recomputes. Convergence uses waiting and held
  tasks from the same observation so repeated rounds cannot count work twice.
- Node-side budget enforcement: a per-allocation meter reserved from the
  authorized action, a tool-call gate that refuses ungranted capabilities and
  charges the tool-call ceiling, supervisor-reported spend, and refusal to
  restart an exhausted agent. The kernel authorizes a ceiling; only the node is
  close enough to enforce it.
- A composite readiness observer routing each probe kind to the capability that
  owns it, and an agent probe measuring provider reachability, remaining budget,
  and container liveness.
- An operator surface: `a4s approve` issues and revokes Ed25519-signed grants
  for the six gated decisions, and `a4s history` narrows recorded history by
  goal, target, kind, or a window bounded at both ends. The filter itself is one
  implementation shared by the CLI and the operator API, so reading a log file
  and querying a running server cannot answer the same question differently.
  Approvals carry a mandatory expiry, are checked against the world's
  observation time, and survive restart because they are appended to durable
  history before the projection is updated.
- The first model-backed control agent: a diagnoser that explains a
  non-converging goal. It lives in `reason`, outside the stdlib-only `control`
  package, and falls back to the deterministic `LogDiagnoser` on every failure of
  the model path, so model availability is not a dependency. Input is a redacted,
  bounded context that excludes event messages and node error text. Output
  is strictly decoded and cannot express an action; every
  explanation records its model, template version, and observed revision.
- The `a4s.agent/v1` workload-facing runtime API on a Unix socket: claim, ack,
  requeue, spend, tool authorization, and identity. Allocation identity comes
  from a node-issued token resolved before any handler runs, so no endpoint
  accepts an allocation id and one instance cannot act as another.
- The node publishes desired intent, queue changes and volume generations
  only after persisting them. Retrying a failed write exercises storage again.
  Duplicate detach preserves the released generation.
- A durable node work queue with leased claims serialized against drains,
  bounded redelivery, stalled-task reporting and measured depth. Claims are gated on the instance being metered,
  funded, not draining, and not already holding work, which is what makes a drain
  observe real held tasks rather than an empty slot.
- Measured provider reachability: a node-side monitor that checks egress on a
  timer, fails closed, and reports `provider.reachable` with an expiry. Node
  provider facts are measurements rather than flags, and unmeasured, unreachable,
  and expired all read alike, so a node that loses egress stops attracting agent
  placements.
- Failure domains and replica spread. A node declares the domain it fails with;
  a node that declares none is its own, so spreading works before any topology
  is described. A workload declares at most how many replicas may share a
  domain, the placement agent selects against it, and the kernel enforces it
  independently. Without it the availability floor, the canary ladder, and
  rolling replacement are all satisfied by replicas a single reboot ends.
- A cluster-wide disruption governor. A budget bounds how many disruptive
  actions the whole cluster may take in a window, and only one failure domain
  may be under disruption at a time. Both are derived from recorded evidence
  rather than counted in memory, so they survive restart. A failure is not
  charged, and neither is clearing an allocation that already stopped: the
  budget paces change the control plane causes, not damage it repairs.
- Per-target failure backoff. Consecutive failures escalate the delay before a
  target may be created or started again, and observed readiness resets it.
  Removal is never blocked, so backoff paces repair instead of preventing it.
  This is what stops a goal re-proposing the same failing placement every round.
- Readiness measured across the process boundary. Readiness has to be observed
  where the workload runs, and the control plane is a different process from
  every node. Until this existed the only wiring that worked was the acceptance
  test's, which builds the engine and the node runtime together and hands the
  observer straight to the prober: a real deployment passed no probers at all,
  so readiness was asserted once at creation and then left to expire with
  nothing to refresh it. A probe now travels as a signed action to the node
  holding the allocation, is answered from the capability that owns that probe
  kind, and comes back as evidence the node signs with its own identity. It is
  never served from the idempotency ledger, because a remembered readiness is
  precisely what an expiring observation must not be, and it never reaches the
  runtime, because measuring is not mutating.
- Node reachability as evidence. Node health was previously a fact nobody ever
  updated: it came from the scenario file and stayed there, so a node that died
  kept attracting placements and the remediation agent's first rung could never
  fire. The server records reachability from the connections it holds, only when
  it changes. Unreachable stops new placement at once. The projection dates the
  outage from its first observation, and a node out of contact for five minutes
  counts as failed. A
  starting server waits up to 45 seconds for the nodes it knows before judging
  any of them.
- Placement that survives interruption. A replica that was created and never
  started, because its node dropped out or a step failed, is finished where it is.
  An action that keeps failing is tried less and less often instead of at every
  tick.
- Pacing distinguished from failure. A goal held back by a safeguard returns a
  typed result naming the constraint and when it lifts, counted and logged
  separately from a reconciliation that actually failed. Without it a working
  governor is indistinguishable from a broken cluster on every dashboard.
- Positive probes renew readiness before expiry, preserving continuous canary
  holds. A gap in the measurements lengthens a hold and does not start it again. Relative integer weights preserve small shares across many endpoints.
- Readiness re-measured every round rather than only after an action, and the
  world's snapshot time taken from the control plane's clock rather than from
  the last thing that happened. Both were deadlocks found by driving the
  safeguards against each other: a quiet cluster froze its own clock so nothing
  perishable expired, and a converged cluster never re-probed, so readiness
  lapsed and no agent had anything to propose about it.
- Diagnosis of the safeguards themselves. Each of the controls above stops work
  on purpose, and a goal stopped on purpose looks exactly like a broken one. The
  deterministic diagnoser reports which targets are waiting out a backoff, which
  nodes are cordoned, when nothing is schedulable at all, and when the cluster is
  pacing disruption, with a named next step for every refusal they produce. The
  redacted model context carries the same facts, so a model-backed explanation
  is not blind to them.
- `a4s status` reports schedulable nodes against total, targets in backoff, and
  recent disruptions, and the same counts are exposed as metrics. A brake nobody
  can see is indistinguishable from a fault.
- Node cordon and evacuation, for both the unplanned and the planned case. The
  remediation agent cordons a node it has measured as failing; `a4s cordon`
  covers maintenance, where nothing is wrong yet and nothing will observe a
  reason to stop scheduling. An operator cordon is authenticated by the request
  signature, recorded in durable history against whoever issued it, and survives
  restart. Cordoning is separate from health, because health
  is measured and clears itself while a cordon is a decision that stands.
  Draining has no action of its own: it is a cordon plus ordinary stop and
  delete, so evacuation passes through the same authorization, disruption
  budget, and stateful-data approval as any other removal. Cordon settles in
  the control plane rather than on the node, since the usual reason to cordon
  is that the node has stopped answering.
- Replacement of the stateless work of a lost node, following
  [ADR 0006](decisions/0006-replace-stateless-work-of-a-lost-node.md). After five
  minutes out of contact the replicas start elsewhere, and the originals are
  remembered as abandoned copies. When the node returns, a copy that was replaced
  is removed once its replacement is ready, one that was not is counted again,
  and the automatic cordon is lifted. The kernel refuses this for a workload with
  durable data, one that sets `node_loss` to `wait`, and while most of the
  cluster is out of contact.
- A remediation agent that closes the loop diagnosis opened. It walks a fixed
  ladder cheapest-first: cordon a failed node, give up on a replica it held, take
  back one that returned unreplaced, return a recovered node to service, retire an
  allocation that stopped and is holding its replica slot, then evacuate a node an
  operator cordoned one allocation at a time. It is asked even when a goal is met,
  so a healthy node drains. It may subtract but never add, so a remediation loop
  that went wrong cannot conjure capacity, and it stops after a bounded number
  of attempts so a goal that cannot be repaired stays visibly unconverged.
- Image provenance as kernel policy. A build signer's attestation names the
  digest it covers, and the kernel verifies it against trusted signers before
  authorizing a pull. An attestation that is supplied is always verified, so
  attaching a forged one is never better than attaching none. `a4s attest`
  produces them. Requiring one is off by default for compatibility with goals
  written before it existed; see "required before production".
- Cluster-wide ceilings on compute, allocation count, and agent spend. Node
  capacity bounds one machine and per-node budget capacity bounds one node's
  agents; these bound the total, so a runaway control loop has a maximum cost.
- Stateful workloads limited to one replica, pinned to the node holding their
  data, and never relocated on a missing heartbeat.
- Separate authenticated approval record for public routes.
- Required evidence declarations for allocation start and route publication.
- Bounded reconciliation rounds and blocked-goal events.
- Executor and world projection separated: evidence is the only input that
  advances the world, and executors cannot assert state directly.
- Pure, idempotent world projection that never mutates its input and does not
  double-count capacity when an action is replayed.
- Prober interface separating readiness observation from the executor that
  performed the mutation.
- Observation freshness: readiness evidence expires, and expired readiness stops
  satisfying a goal.
- Stop and delete actions, with deletion refused while an allocation is running.
- Durable world projection rebuilt from recorded evidence, so a restarted server
  recovers authoritative state instead of losing it.
- Remote executor that binds every issued capability to the proposal that
  authorized it.
- Per-allocation network addressing, with the kernel refusing to start a
  networked workload that has no address.
- Multi-replica placement batched to bound blast radius.
- Service discovery derived from verified evidence, and route snapshots
  resolving each route to the endpoints observed serving it.
- Opaque secret references with node-sealed material, version-only evidence, and
  redaction proven by scanning every serialized artifact.
- Volumes with generation-fenced single-writer ownership, durable on the node so
  a restart cannot produce a second writer.
- Checksummed snapshots and restore that verifies before overwriting, so a
  corrupt backup is refused rather than written over the data it should
  recover.
- Off-host backup with fallback restore, so a volume survives the loss of the
  node holding it.
- Snapshot retention with dry-run pruning that protects the last-known-good and
  backed-up snapshots and never removes the last recovery point.
- Restore verification that proves a backup recoverable without touching the live
  volume, and a storage agent that proposes re-checking stale backups. The server
  does not run that agent yet; see the open defects.
- Cross-node handoff gated step by step on evidence, with the origin remaining
  authoritative until the target proves it holds the data, and the node actually
  moving the bytes through the shared store.
- Target leases acquired before the first mutation and released on every exit
  path, so two proposals cannot interleave on one allocation. Leases expire so
  an abandoned holder cannot block a target indefinitely.
- Rollout agent retiring drifted allocations one at a time, with the kernel
  independently enforcing the availability floor.
- Operator-approved rollback execution. A failed rollout still blocks the goal
  and names the known-good digest; once an operator approves, the approval
  records both versions and the effective goal resolves to the known-good
  image for every agent in the round. Binding the decision to specific versions
  is what stops the rollback oscillating as observations arrive. Approval checks the recorded
  known-good target. Plans and execution verify the rollback image's own
  attestation before retirement.
- Evidence-backed garbage collection of unreferenced images, with the protected
  set computed by the kernel from the world and checked against it, and a
  dry-run mode that reports exactly what a real run would reclaim.
- Service directory and zone compilation for local allocation addresses
  and the nodes that hold remote copies. A zone holds the services of every goal and is
  sent to each node that serves names, again after every new session. The node
  keeps it across a restart.
- A node-local DNS resolver that serves that zone to the containers of the node. A name in
  the zone that it does not know fails rather than escaping to public DNS. Oversized
  answers set the truncation flag and count only complete A records. All other names it
  passes on to the name servers of the host, over UDP and TCP, and for nobody but its
  containers.
- Connections to a service on another node. The caller's node carries them over mutual
  TLS with the enrollment keys, and the node with the copy judges the calling workload
  by its own network policy.
- Forwarding from a gateway to copies on other nodes, over the same kind of connection.
  A request that cannot reach the copy it was meant for goes to another one, on any node.
- A goal can name the node whose gateway serves its route. When a route moves, the old
  gateway serves it until the new one answers, and for ten more minutes if the goal names
  the new node.
- Typed network policy on container traffic. Intent is declared as ingress and
  egress rules naming workloads or CIDRs. The kernel compiles it to permissions,
  and the node writes nftables rules into each container's own network namespace,
  with the addresses it handed out itself. They are there before the process
  starts, and after a reboot without the server. Ingress defaults to the workload
  port. Only private CIDRs permit unrestricted egress, and a wide one leaves
  the private ranges out. A goal that declares a policy is met only where it is
  really enforced, and its copies go nowhere else.
- Routes name the copies they lead to. The kernel works them out, the gateway is
  given them again when a copy is replaced, and a goal is met only while a request
  through the gateway is answered. Tailnet hosts answer the tailnet only. A node
  keeps its routes and gives them back to a gateway that restarted. A route no
  goal asks for is removed.
- Several names for one route, each with its own certificate and check.
- Several goals on one host, each with a path of its own, a limit for what a request may
  send, and the address of the visitor for the workload, behind a trusted proxy too.
- An access log at the gateway, without passwords, cookies and the node's own checks.
- A password in front of a route. The gateway asks for it, the node opens it from an
  encrypted file, and the check of the route makes sure that nobody gets by without it.
- Canary weights are computed from measured readiness and hold time, and reach
  the gateway. The rollout waits for every hold as well, and the kernel stops no old copy
  before.
- Scheduled jobs. A run starts when it is due, a missed one is made up for once,
  and exit codes, retries and a deadline decide how it ended. A node starts a copy
  at most once, also across restarts, and a server that restarts neither repeats
  nor forgets a run.
- Goals from a versioned repository. A git source mirrors a tracked ref into a
  bare repository and submits every goal document it finds through the same
  admission path as the operator API. Nothing is checked out, so a repository
  cannot write a working tree onto the control plane, and one malformed document
  is reported without stopping the rest of the repository from converging. A goal
  whose file is deleted ends: its route and copies are taken away, its volumes stay.
- Goals that follow an image registry, by tag or by release. A node looks up what
  the registry has and whether it could run it. The server puts a new image on
  trial, keeps it once the goal was met for the whole of it, and goes back by itself
  otherwise. Every image that ran is a digest in history.

### Operator introspection

- Causal explanation of any allocation or route from durable history: the goal
  that requested it, the agent that proposed it, the kernel authorization, and
  the evidence that proved the result.
- Dry-run planning that reuses the kernel's own simulation, so a plan cannot
  drift from what execution would do. Steps contingent on unmeasured readiness
  are marked rather than promised.
- Deterministic diagnosis of a non-converging goal, with a suggested next step.
  The diagnoser reads events and writes text; it holds no grants and cannot
  mutate anything, which is why a model-backed implementation can replace it
  without widening authority.

### Event persistence

- SQLite in WAL mode with `synchronous=FULL`, so every acknowledged event is
  fsynced before the append returns. Verified by SIGKILLing a writer mid-append
  across repeated trials: no acknowledged event was lost and the chain verified
  on every recovery.
- A versioned schema with migrations applied transactionally. A store written
  by a newer build is refused rather than interpreted through a schema that no
  longer describes it.
- The hash chain is retained on top of the database rather than replaced by it.
  SQLite guarantees the rows are the ones that were committed; only the chain
  establishes that they are the ones a4s wrote, which is what catches an edit
  made through `sqlite3` directly.
- The chain verified when the log is opened, not on first read. A store whose
  event blobs cannot be decoded satisfies the head-and-count check, so it would
  otherwise come up and fail later in whichever caller read records first.
- Chain invariants enforced by the schema: sequence is the primary key, hashes
  are unique, and CHECK constraints reject a malformed link. A record and the
  chain head advance in one transaction, and the head update is conditional on
  the sequence the append observed, so two writers cannot fork history.
- Backups taken with `VACUUM INTO`, which is transactionally consistent without
  stopping writers, and verified read-only so checking a recovery point cannot
  alter it.
- Pure-Go driver, so `CGO_ENABLED=0` cross-builds still produce statically
  linked binaries for linux/amd64 and linux/arm64.
- Monotonic sequence validation.
- SHA-256 hash chaining and replay-time corruption detection.
- Mode `0600` enforced on the event log.
- Intent persisted as `action.dispatched` before mutation.
- A goal at rest writes nothing. A run that changed nothing and explained itself
  exactly as the goal's previous run did is left out, so history holds changes
  rather than a heartbeat. Its events are released, in order, before the first
  dispatch or observation. The first run after a restart is always recorded.

The hash chain detects edits and reordering relative to the local first record.
Truncation and wholesale replacement are caught by the external anchor, which
also shows a server that another one has taken over its history. The anchor
witnesses the chain head outside the store it describes; without an anchor path
configured that gap stays open. The anchor is a single local file, so it raises
the cost of forging history rather than making it impossible: an attacker with
write access to both the store and the anchor can still produce a consistent
pair.

### Operator API and observability

- An authenticated HTTP operator API. Every request carries an Ed25519-signed
  envelope binding the signature to the method, path, and body digest, with a
  nonce ledger that makes a captured request single-use and a five-minute
  maximum lifetime. Reads are authenticated too: the world projection and
  history describe the whole cluster. Only liveness is public.
- Request and decoder limits applied before authentication, so an unbounded
  body cannot exhaust the control plane without a valid signature.
- `a4s submit`, `a4s status`, and `a4s events` speak to a running server, so a
  goal reaches the control plane without a scenario file.
- Structured logging in both daemons, text or JSON, with the level and format
  chosen at startup and an unrecognized value refused rather than defaulted.
- In-process metrics with a Prometheus text endpoint: world revision, node,
  allocation, route and event counts, connected nodes, reconciliation
  outcomes, and operator request outcomes from a closed set. `--metrics` serves
  them to a scraper without a signature, on a loopback, private or tailnet
  address only, with what an alert needs: whether each goal is met or waits on
  purpose, which nodes are connected, when the goals were last driven, and
  whether the repository could be read. See
  [Monitoring](operations.md#monitoring).

### Controller state and key custody

- Verified backup and restore of the authoritative event log. A backup records
  the chain head outside the file, which closes the truncation gap the hash
  chain alone cannot detect, and a restore verifies before touching the
  destination and preserves any log it supersedes.
- Controller signing keys as a distributable keyset with active, accepted, and
  retired states. Rotation demotes the previous key to accepted rather than
  removing it, so a fleet rotates without a coordinated restart; retiring the
  active key is refused.

### Server

- Durable event log opened at startup and world projection rebuilt from it, so
  recovery is the normal startup path rather than a special case.
- Goal admission validated before acceptance. A workload, a volume and a route
  host each belong to one goal, and a second goal for one of them is refused.
- Changes to image, resources, launch settings, secrets, volumes, mount paths,
  and an agent's budget and tools all replace the running copies. A goal is not
  reported as met before that.
- Goals held in durable history. A submission records the whole document and who
  it came from before it takes effect, so a restarted server and a promoted
  standby drive what the last one did. A goal can be removed, which
  stops its copies, or withdrawn, which leaves them running. One that no longer validates is suspended and reported
  rather than stopping the server.
- Lease manager shared across reconciliations, so goals touching the same
  allocation cannot interleave.
- Repeatable rebuild, proving the projection is a function of the log.
- An anchored warm standby, with `a4s standby` following a primary over the
  operator API. The primary serves hashed records in batches; the follower
  re-derives every hash against its own chain, so agreement means it computed
  the same history rather than faithfully copying what it was sent, and a
  divergence stops replication rather than being stored. Promotion is refused
  unless the chain verifies and the follower is at or beyond the externally
  witnessed head, which is the check that stops a replica promoted
  mid-replication from silently rolling history back. It is not consensus and
  holds no election: it makes an operator's failover decision safe to make.
  Two deployment requirements fail quietly if got wrong, and both are checked
  in operations: the anchor must be the primary's, on storage both can reach,
  because a replica-local one witnesses whatever the replica last ingested and
  agrees with itself; and the follower needs the same base world, since the log
  carries node inventory and pre-existing approvals nowhere.

### Node trust boundary

- Ed25519 signatures over the exact transmitted envelope bytes, verified before
  the payload is decoded or interpreted.
- Rejection of unknown fields and trailing content in a signed envelope.
- Local key-ID trust map.
- Exact node targeting.
- Issue time, expiry, and maximum five-minute envelope lifetime.
- Thirty-second future-clock tolerance.
- Envelope/action node agreement.
- Persistent idempotency-key-to-envelope-digest ledger.
- Rejection when one idempotency key is reused for a different envelope.
- Serialized dispatch in the initial implementation.
- Per-message dispatch responses, so a rejected or failed action does not
  terminate the node.
- Sessions that end when either side stops answering: a limit on each answer
  by kind of action, TCP keepalive, and on Linux a 30-second limit on
  unacknowledged data. A reply that does not match the request ends the session
  too, since later replies could not be trusted to line up.
- A node daemon that keeps its session: it reconnects with jittered backoff of
  at most 30 seconds, and its ledger, supervisor and workloads carry on meanwhile.
- Deduplication on a digest of the authorized work rather than the whole
  envelope, so a legitimate retry returns the stored result while a key reused
  for different work is refused.
- Durable desired-state cache and a supervisor that restarts crashed workloads
  during a control-plane outage, bounded by a crash-loop budget and backoff.
- Orphan discovery for a4s-managed containers absent from desired state.
- Node attribution of evidence: the node stamps its own identity and observation
  time onto everything a runtime adapter reports.
- Optional channel encryption with ephemeral X25519 shares, per-direction
  keys and sequence numbers. `--require-encryption` refuses plaintext.
  The node signs the handshake. The controller signs individual actions.

### Linux container runtime

- A complete start: command, arguments, environment, files, volumes, secrets
  and network are recorded first and the container is built from the record.
- The same start for a task that exited, a container that is gone, and every
  allocation after a reboot, without the server.
- Network namespaces created by the node, plugin chains run through `libcni`,
  and attachments found again after a restart.
- Hosts and resolver files, private registry logins, and log rotation.
- Secrets from files that sops encrypted for the node, as files or as environment
  variables that containerd never sees.
- Official containerd v2 Go client integration behind a Linux build tag.
- Configurable containerd socket, namespace, snapshotter, and log directory.
- Five-second containerd health check at startup.
- Pull and unpack by immutable image reference.
- Pulled manifest digest compared with the requested digest.
- Idempotent a4s-managed container creation with ownership labels.
- Snapshot and OCI specification creation.
- CPU, memory, and PID limits.
- `noNewPrivileges`, empty capability set, and namespaced cgroup.
- Idempotent task start and allocation log file creation.
- Evidence differentiates `allocation.running` from readiness.

### Developer tooling

- `validate`, `simulate`, `node`, `server`, `keygen`, `keys`, `seal`, `plan`,
  `explain`, `diagnose`, `approve`, `history`, `backup`, `restore`, `submit`,
  `status`, `events`, `version`, and `help` CLI commands.
- `seal` encrypts secret material to a node's public identity, so the sealed
  file is readable only by the node it was sealed for and never transits the
  control plane in the clear.
- Race-tested unit and contract tests, including a denial matrix that drives
  the node over the real protocol: unknown signing key, tampered envelope,
  wrong node, expired capability, idempotency-key reuse, replay after node
  restart, stale readiness, complete deletion, and an unapproved public route.
- CI running race tests, vet, gofmt, `go mod tidy`, Linux and arm64
  cross-builds, all example simulations and documentation link checking. The
  committed fuzz seed corpora run with the ordinary tests; fuzz campaigns are
  run locally rather than on every push.
- Build-time version, commit, and date stamping, with a release script
  producing checksummed binaries for four platforms.
- CI runs `scripts/check-nftables.sh`, which sends real packets between containers'
  worth of network namespaces on a real Linux kernel, with and without a policy, and past a
  host firewall that denies by default.
- Generic web-service example with an explicit public-route approval.

## Simulated in `a4s simulate`

The simulator uses rollout, placement and network agents with in-memory
execution. It starts at the scenario's `observed_at`, if there is one. These results do not establish that the node installed the configuration
or that an application answered a request.

- World materialization and revision changes.
- Allocation readiness.
- Route creation and reachability.
- One run of a job that is due.
- Placement across multiple observed nodes.
- Public-route approval ingestion.

The simulator can treat a running task as ready. The node's
`RuntimeObserver` supports process, TCP and HTTP measurements.

## Not implemented

- Multi-server consensus or automatic failover. One server owns the event log.
  A warm standby replicates over the operator API and refuses to promote unless
  it can prove it is caught up, but nothing elects it: promotion is an operator
  or supervisor decision, and the anchor it checks against has to be on storage
  both machines can reach.
- A dedicated transfer transport. The node moves data through the shared backup
  store, so a move needs a store both nodes can reach; direct node-to-node
  streaming is not implemented.
- Model-backed storage scheduling. The storage agent is deterministic, and its
  cadence would come from reconciliation frequency rather than an internal timer.
- Secret rotation without a workload restart, and a Vault-backed broker. The
  broker and staging path exist. Changing a secret version replaces the
  copies that use it.
- Kubernetes manifest importer.
- Distributed tracing. Structured logs and metrics exist; spans do not.
- IPv6 allocation addressing. The CNI configuration and the policy compiler
  both assume IPv4.

## Open defects from the November 2026 review

The following defects remain open after December maintenance. See the
[changelog](../CHANGELOG.md) for changes made during the upgrade.

### Kernel

- A workload without a network policy is not filtered. It reaches the host, its
  neighbours, and the internet.
- The server never runs the storage agent, so the built-in snapshots and backups are
  not taken or verified on their own. Back up with a
  [job](operations.md#backing-up-the-data-of-an-app) instead.
- A workload with a volume is updated only with a `destroy-stateful` approval,
  although an update destroys no data. It cannot be moved to another node.
- A replica that is recorded as running and keeps measuring unready is not
  replaced. That includes one whose stop was carried out but whose answer was
  lost, if the goal is changed back before the stop is tried again.
- Abandoned copies of a withdrawn goal are not removed when their node returns,
  and they keep its automatic cordon in place until an operator lifts it.

### Server and event log

- Replication responses are unsigned; see [security](security.md).
- A second server on one anchor is detected, not prevented. The superseded one
  stops only after the other has recorded something, and only while it can read
  the shared anchor.
- The best-effort Go history helpers omit read errors. The operator API uses
  checked reads.
- The git source accepts a ref that moved backward. A goal withdrawn while its
  file remains comes back with the next commit.
- A goal whose `id` changes in the repository is taken away and started anew, so
  its app is gone for a moment.
- A trial of a new image sees what readiness sees. An app that answers its check
  and does the rest wrong passes.
- One node is asked whether an image has a part for its processor. If the nodes of
  a workload differ, the others may find out only in the trial.

### Node

- The server is not authenticated during the handshake.
- A ledger replay older than the attestation age is refused forever, which can
  wedge an idempotent retry after a long partition.
- The server learns of a restart by the supervisor only through the next probe.
  What the supervisor did is in the node's log.
- When a host shuts down, containers are only asked to stop by systemd's last
  step, after containerd is gone. One that ignores SIGTERM delays the reboot by
  90 seconds.
- Logs of a deleted allocation stay until somebody removes them.
- `Execute` takes no context, so a shutdown waits for the action in flight, and
  goals are driven one at a time. A node that hangs during a bulk operation
  such as an image pull delays every goal until that operation's limit of 35
  minutes.
- Copied trees (snapshots, restores, backups) are not fsynced, backup fetches
  are not staged, and the copy follows symlinks swapped in after the check.
- Agent runtime state is not durable across a node restart.
- Snapshot ids and action targets are not validated on the node before they are
  used in paths. Control constrains them, so this is defense in depth.

## Known implementation constraints

- A connection that arrives in the few milliseconds of a Caddy reload can be closed
  without an answer. Replacing copies does not reload it if the node runs with
  `--gateway-upstreams`. New routes, more copies than before and the steps of a canary
  still do.
- Go 1.26.12 is the minimum and Go 1.27.5 is the CI and release pin. The
  containerd client is v2.3.8, x/crypto is v0.62.0 and modernc.org/sqlite is
  v1.64.0 (SQLite 3.54.1). The dependency and Go updates grew the unstripped
  linux/amd64 binary built with `-trimpath` from 34,229,988 to 36,323,795
  bytes. The new indirect
  OpenTelemetry log module belongs to the existing telemetry stack.
- The example image digest is all zeroes and exists only for simulation. It
  cannot be pulled on a real node.
- Node stream requests and responses are bounded to 4 MiB per JSON line.
- The node harness reports rejected and failed envelopes per message and keeps
  running. It still exits on an undecodable frame, because a malformed frame
  desynchronizes the stream.
- A single replica that cannot be updated through a stand-in is away for as long
  as stopping it and starting the new one take. That is one with durable data, with
  `node_loss: "wait"`, or without room for a second copy. A process that ignores
  SIGTERM alone takes 30 seconds of that. Draining a cordoned node stops a single
  replica first as well.
- A stand-in makes an update start the new version twice, and count as two
  disruptions. Connections that are still open when a copy is stopped are cut
  unless the process finishes them on SIGTERM, and a caller that caches a service
  name can hold the old address for five seconds.
- With several replicas one of them gets no requests while it waits to be replaced, so
  an update runs on one replica less than the goal asks for, as it always did.
- A canary shares out the requests that come through the route. Callers of the service
  name reach all ready copies alike, so 10 percent on one of four replicas is a quarter
  for them.
- A gateway shares requests out equally among all copies, near and far. It does not
  prefer those on its own node.
- A route whose goal names no node moves to another one if its node is lost, and does not
  come back by itself. A name in public DNS has to follow. One whose goal names a node is
  away as long as that node is.
- Moving a public route to another node takes until its name in DNS leads there and the
  new gateway has a certificate. Certificates are not handed over, so visitors can meet
  a gateway without one for some minutes. An update of the workload waits until the old
  gateway is done, which takes ten minutes after that.
- Only a change of the image is a canary. Changed settings or files are rolled out copy by
  copy without a hold.
- One dispatcher serializes all actions. There are no per-target concurrent
  leases yet.
- The file ledger records success after host mutation. Recovery in that
  interval depends on how each adapter detects a prior effect.
- A workload without a port is never attached to a network, so egress rules it
  declares are admitted but never applied. The container gets an empty network
  namespace rather than the host's.
- A secret as an environment variable can be read by every process of the container, like
  any environment. The value is kept out of goals, events and containerd's files only.
- Whether a node can open a secret file shows when it tries. The kernel does not place a
  workload by that, so an update to a file that a node cannot open costs the copy there until
  the goal is corrected. A workload with one copy keeps it.
- Containers have no Linux capabilities, so an image that starts as root and
  switches users does not start. A goal cannot ask for one.
- The container is hardened relative to image defaults, but it may still run as
  root inside its namespace. Do not treat the current OCI profile as a complete
  production sandbox.

## Migration checks

Run `go test -race -tags=architecture -count=1 -v ./verification` to check
cross-package behavior against the K3s replacement criteria. Against `acd6926`,
3 cases passed and 13 failed, counting the three intent changes separately. All
16 pass now, without a change to any of them. The normal Go suite excludes this
tag, and CI runs it as a step of its own.
The checks use temporary files, in-process executors, and test doubles for
privileged host operations.

## Verification results

Local verification on macOS arm64 used Go 1.27.5, with the tests repeated on
Go 1.26.12. The development binaries were built from `99be574` with Go
1.26.12. These checks passed.

| Check | Result |
| --- | --- |
| Modules | `go mod tidy -diff` clean and `go mod verify` passed |
| Tests | `go test -race -count=1 ./...` passed on both Go versions |
| Static checks | `go vet ./...` for macOS arm64, Linux amd64 and Linux arm64, pinned `gofmt -l .`, documentation links and `git diff --check` passed |
| Fuzzing | Four control targets for 60 seconds each and event-log open for 300 seconds passed during maintenance |
| Vulnerability scan | `govulncheck` v1.11.0 reported no findings for the native, Linux amd64 or Linux arm64 builds. The build before the December update had four |
| Cross-compilation | Linux node test binaries compiled for amd64 and arm64 with CGO disabled |
| Distribution | `scripts/build-release.sh 0.2.0-dev` built Linux and macOS binaries for amd64 and arm64. All four SHA-256 checksums verified |
| Examples | All five validated, produced plans without blockers and simulated through `goal.achieved` |
| Recovery | Backup, verification and restore reproduced all 19 events in the web-service example byte for byte as JSON |
| Upgrade | For all five examples, this build read, planned against, backed up and restored logs written by `c16cfc8`, and `c16cfc8` did the same with logs from this build |
| Encoding | Go 1.26.12 and 1.27.5 produced the same JSON for 4,800 generated protocol values and agreed on 40,000 strict decodes. They differ only on invalid UTF-8, which the event log now settles before hashing |

The firewall script rendered the compiler output. Test doubles confirmed
that failure to create a namespace prevents rule application and that
`nft` failures propagate. The CI job that applied those rules to a live kernel
passed on `0912d8e`. The rules and the job are different ones since December.

The later changes to node sessions, repair, durable goals, approvals, the anchor
and lost nodes passed the same static checks, race tests, Go 1.26.12 tests, Linux
builds and examples. Real server processes also kept their goals and approvals
through SIGKILL and SIGTERM restarts. A log written by `8b64bde` was backed up
and upgraded by this build, and `8b64bde` then refused it. Replacing the work of
a lost node was tested with simulated nodes and, for the removal of the old copy,
over a real node session with a test runtime. A simulation of random outages,
cordons, updates, scaling, lost answers and restarts settled for 600 seeds, of
which the test suite keeps 25. Dependencies did not change, so the
vulnerability scan was not repeated.
These runs did not exercise a live Linux node, containerd or CNI. Earlier
hardware results apply to the revisions tested at that time.

### A service on a real Linux machine

On 2026-12-24 this build ran on a disposable Ubuntu 24.04 machine (linux/amd64,
emulated, containerd 2.4.4, runc 1.6.1, CNI plugins 1.10.0) with the two units
from `init/systemd`, server and node on the one host. The service used every
setting: a private registry with a sealed login, command, arguments, a variable,
a file, a secret, a volume, and port 80.

| What was done | Result |
| --- | --- |
| First start with no `iptables` on the host | The network plugin failed and left no namespace and no address. The service started by itself once `iptables` was installed |
| Look inside | Every setting was there. No capabilities, `no_new_privs`, seccomp on |
| Names | An outside name resolved through the second resolver, and a download worked |
| `kill -9` of the process, server stopped | Back at the same address with the same data |
| containerd restarted | Same process |
| Node restarted, and later a4s replaced by a new build | Same process |
| `kill -9` of the node in the middle of a start | systemd brought the node back after 5 seconds. The start was finished without a second container or address |
| Reboot, server not running | Back at the same address, with its data, secret and files |
| A variable changed | The allocation was replaced and served the new value |
| A public image by its index digest | `nginxinc/nginx-unprivileged` ran. Stock `nginx` did not, for want of `CAP_CHOWN` |
| A goal with `DB_PASSWORD` in `env` | Refused by the server |

### Routes and jobs on the same machine

Later the same day, with Caddy 2.11.9 beside the node and its admin API on a port
of its own. Times are those of an emulated machine.

| What was done | Result |
| --- | --- |
| A site published through Caddy | Answered over TLS, and the goal was met only then |
| Its page changed | The copy was replaced, came back at another address, and the gateway was given it. One replica, so there was a gap |
| Caddy restarted, server stopped | The node gave the routes back after 13 seconds |
| Node restarted | The site kept answering |
| A tailnet host | Answered the node and a Tailscale address. The connection of any other client was closed, while a public host on the same port answered it |
| The route removed from the goal | Gone from the gateway after 3 seconds. The other site was not affected |
| Node cordoned in the middle of a pull | The pull ended and nothing was created. After the cordon was lifted the service started |
| A job | Nothing ran before it was due. It ran once, reached another service, and was removed |
| A job that exits with 3, one retry | Two attempts. The goal then named the exit code |
| A job that sleeps past its deadline | Stopped. The goal then named the deadline |
| Server restarted and node killed during a job | The same process ran to its end. Started once, finished once |
| Reboot in the middle of a job with a retry | The sites came back at the same addresses with the same routes, one copy after another, and counted as unreachable until then. The end of the job was not seen, so it counted as failed and was run again, although it had finished during the shutdown |

The first attempt to change a route failed. Caddy's configuration did not name the
admin API's address, so the first one had moved it to the default port. That is
fixed, and the table was made with the fix.

### Network policy on the same machine

With nftables 1.0.9 on kernel 6.8, on a bridge without `br_netfilter`, which is where
rules on the host would have seen nothing.

| What was done | Result |
| --- | --- |
| A node and its running workloads taken over from the build before | The policy of a running workload was in force 12 seconds later. Nothing was restarted |
| Connections to it | Open for the named workload and for the node, closed for another. The host's own rules did not change |
| A new workload whose first command makes connections | Open to the workload it names, by address and by service name. Closed to another workload, and to a private address in spite of a `0.0.0.0/0` rule for that port |
| Order | The node had the policy before the copy was created |
| A second replica of the permitted caller | Known to the filtered workload before the replica ran, and let in |
| Reboot, server not running | The node took the policy from its own file. The filtered workloads came back with their rules. Connections were tried once the server ran again, with the rules of the boot: the permitted caller got through and two others did not |
| The policy dropped from a goal | The workload was opened without a restart. Right after a server start this waited behind the other goals for about a minute |
| Node without `nft` | A new workload with a policy was not created, and the goal named the node and the reason. What was running stayed filtered |
| `nft` back | The workload was created and started with its rules. Its first start got no answer for two minutes, because containerd waited for its shim on the busy emulated machine. The second attempt, made without help, succeeded |

### Two machines

Two emulated machines with 40 ms between them, the server on the first. The services
called each other by name.

| What was done | Result |
| --- | --- |
| A service on the other machine | Reached by its name and port, over HTTP and over a plain TCP echo. 30 MiB sent and returned at once came back identical, and so did 10 MiB in the other direction |
| A policy on the called service | The named workload got through. Another on the same machine was refused |
| A container that connects to the port between the nodes | Got nowhere, for want of a key. One with a policy could not even connect |
| A permission taken away during a connection | The connection ended in the same second |
| Every packet between the machines dropped | An open connection ended after 18 seconds. New ones failed after at most 12 seconds, which is 6 since. Once the server had no contact, the name was gone |
| The network back after 70 seconds | Connections worked again after 18 seconds, without help |
| Node process restarted on either side, also without the server | New connections worked within 13 seconds |
| Both machines rebooted | The services came back, and the caller reached the other machine under the same address |
| One machine switched off hard | Its movable copy ran on the other one 6 minutes later, 5 of which are the grace period. A service pinned to the lost machine was not moved, and the goal said why |
| That machine back | Its pinned services came back and could be reached 80 seconds after it answered. The surplus copy was stopped, and the machine took work again, without help |
| Upgrade from the build before, nodes first | The filtered workload on the first machine kept its process. 24 seconds after the new server had started, a caller reached the other machine, which it could not before |

A CPU limit counts from the first moment of a container. With 50 millicores of an
emulated processor a start took 40 seconds, most of it for loading seccomp, and an
answer from a service was too slow for a probe. With 1000 it was ready at once.

Not covered: more than two machines, a real tailnet, a public certificate, canary
weights in Caddy, user namespaces, load, and hardware that is not emulated. It was
done by hand and is not in CI, except for the packet test of the network policy.

### An update of a single copy

One emulated machine, one page, one copy, with a real containerd and Caddy. Two clients
asked for it all the time, one through the gateway and one by service name, with a new
connection for every request.

| What was changed | Failed, through the gateway | Failed, by name |
| --- | --- | --- |
| The page | 0 of 672 | 0 of 1312 |
| The page, a second time | 0 of 131 | 0 of 162 |
| An image that does not exist, before that update had ended | 0 of 82 | 0 of 93 |
| The image corrected, until the final copy had the route | 0 of 141 | 0 of 169 |
| A command that exits at once, before the stand-in was gone | 0 of 126 | 0 of 151 |
| Back to the version before | 0 of 71 | 0 of 85 |
| More memory than is free beside the copy | 16 of 37 | 40 of 76 |

During the first update the machine was so busy that one attempt to connect the new copy
to the network was killed. The next attempt worked, and the stand-in kept serving.

In the last case nothing could run beside the old copy, so it was stopped first, and the
page was away for about 70 seconds. Most of that is the emulated machine starting a
container. The clients paused for a few seconds between the cases.

### Copies replaced without a reload

With `--gateway-upstreams`. `TestCaddyFollowsCopiesWithoutAReload` replaces copies under a
real Caddy while four clients open new connections all the time.

| What was done | Result |
| --- | --- |
| One copy replaced 40 times, then one of two 20 times | None of 5693 requests failed, and Caddy did not reload |
| The same with the addresses in the configuration | 80 reloads. Requests ended in resets, empty answers and a 502 |

On an emulated machine, with real containers and the units of `scripts/install-beside.sh`:

| What was done | Failed, through the gateway | Failed, by name | Reloads |
| --- | --- | --- | --- |
| New page, one copy | 0 of 88 | 0 of 114 | 0 |
| A second copy | 0 of 73 | 0 of 89 | 1 |
| New page, two copies | 6 of 78 | 13 of 160 | 0 |
| Node and server stopped | 0 of 20 | not asked | 0 |
| Reboot with the server switched off | 0 of 20 once the page was back, which it was without help | not asked | not counted |

The failures with two copies had nothing to do with the reload. The first copy had been
replaced and was ready, but gateway and names still knew the second one only when that one
was stopped. They were told 43 seconds later, on a machine this slow. A copy is now
stopped only after they were told. That alone was not enough, as the second update with it
showed:

| Updates of two copies on the same machine | Failed, through the gateway | Failed, by name |
| --- | --- | --- |
| Told first, first update | 0 of 181 | 0 of 240 |
| Told first, second update | 9 of 118 | 28 of 175 |
| No copy stopped in doubt either, three updates | 0 of 475 | 0 of 619 |
| The same, containerd frozen for 47 seconds after the first start | 0 of 255 | 0 of 318 |

In the second one, the last measurement of the old copy ran out while a container took 23
seconds to start, the next one got no answer, and the copy was taken for broken. The three
updates after that did not meet this again by themselves, so the last row provokes it:
the kernel kept the old copy "until it is known whether it serves". Requests were made
until shortly before that copy was stopped in the end, not beyond.

### A canary that holds

One emulated machine, one page with four copies, the steps 10, 50 and 100 and a hold of two
minutes. Two clients asked for it through the gateway all the time. This machine is so slow
that starting a copy took one to two minutes and a route up to 26 seconds.

| What was done | Result |
| --- | --- |
| A new image | One new copy with about 10 percent for two minutes, then two with half for two minutes, then the rest. None of 3255 requests failed |
| A new image, called off during the first hold | No answer came from it after about half a minute. None of 1515 requests failed |
| A new image whose only copy was frozen during the first hold | Six requests got no answer until it was noticed. Then it had none, and in more than three minutes no other copy was replaced |
| That one thawed and called off | One of about 1000 requests failed, at the moment Caddy was reloaded |

In between the new version had up to 37 percent while an old copy was being replaced, which is
what one of three copies gets. It also had about a quarter for half a minute twice, when an
old copy had not been measured in time.

On a real server, with two copies, the same steps and a hold of 45 seconds:

| What was done | Result |
| --- | --- |
| A new image | 10 percent for 45 seconds, half for 45 seconds, then everything |
| The next image, called off 15 seconds after it had its first requests | It got none after that |
| Both, a second copy before and one copy after | 1 of 2408 requests failed, with a 502 |

That one had been taken by Caddy just before a canary began, and the file with its address
was removed 28 milliseconds later, before it was read. Such files now stay for a while.
`TestCaddyFollowsCopiesWithoutAReload` goes back and forth between the two kinds of
configuration, which finds this with a real Caddy.

### A gateway and copies on two machines

Two emulated machines with 40 ms between them, installed with `scripts/install-beside.sh`.
The gateway was on the first, with half of the copies on each. Four clients asked it all
the time, every second request a POST, each on a new connection.

| What was done | Failed | What else |
| --- | --- | --- |
| Nothing, two copies | 0 of 274 | Half of the answers came from each machine, after 0.5 seconds at most |
| A new page | 0 of 1472 | While the copy beside the gateway was replaced, the other machine answered everything |
| A new image and four copies, steps 25 and 100 | 1 of 3406 | The new version had about a quarter until the hold was over. The one was reset when Caddy was reloaded for a step |
| Both copies beside the gateway killed | 0 of 429 | |
| Node process restarted beside the gateway | 0 of 391 | |
| Node process restarted on the other machine | 0 of 459 | |
| Every connection between the machines cut | 1 of 526 | A POST that was under way. All four copies had requests again within 15 seconds of the repair |
| The other machine switched off hard | 1 of 883 | A POST that was under way. The longest answer took 11 seconds |

Then the goal named the machine for its route. Clients asked both gateways all the time.

| What was done | Failed | What else |
| --- | --- | --- |
| Route moved, the new gateway refused every request for two minutes | 0 of 1693 at the old gateway | The goal said that the new one does not answer and which one serves. The old one was stopped after the new one answered |
| One copy, on the machine without the gateway, two updates | 0 of 4906 | |
| Route moved back, and a new page right after that | 0 of 6416 at the new gateway, 0 of 5759 at the old one | The update waited for the ten minutes, said so, and began 6 seconds after them |
| The same once more, with the first minute and a half of the wait | 0 of 866 at the new gateway | Both copies got half of the requests while the update waited. Before, one of them got none |
| The machine named for the route switched off hard | Not counted | No other gateway was given the route, and the goal said why. The machine took 5 minutes to start. The route worked again a minute and a half later, and 7 minutes after the loss the goal was met |

Requests that take long were not tried: one that is with a lost copy ends with it. Not
covered either: a move with a name in public DNS and a certificate, more than two
machines, load.
`TestCaddyReachesCopiesOnOtherNodes` does most of this with a real Caddy and no containers.

### Secret files and blocked requests on two machines

The same two machines, with sops 3.13.3 and a file encrypted for both of them and for a
recovery key. The site had two copies, one on each machine, with one entry of the file
mounted and two as environment variables. nginx ran as its own user and put one of the two
into its page.

| What was done | Result |
| --- | --- |
| Both nodes updated, then the server | Each node made its age key |
| A goal before its file, and a file in plain text | Both refused, the second one before it was sent |
| The file sent, and the goal | Both copies had all three values. The digest that `a4s secret` prints is the one of `sha256sum` |
| Both machines searched for the values: event log, node and containerd state, logs, journal, `/etc`, `/run`, `/tmp`, process arguments | The mounted value and the variable that nginx does not use were in the memory file system for secrets only. The other one was also in the file nginx wrote |
| Two rules added to the route | No copy was replaced. `/_next/image` got 404 also with two slashes, an escape, capitals and `..`, and so did a `Next-Action` header with another value, alone or next to a good one |
| New values, and the rules taken away | Both copies replaced. 1 of 2200 requests failed, at the moment Caddy was reloaded for the rules |
| A file that only one of the two machines can open | The goal says so. The other copy answered 12 of 12 requests. The copy on the machine without the key had been stopped for the update by then |
| Writing to the node's program and to the secrets from inside of the container | Refused, both are mounted read-only |
| A file whose key is at a key service that the file names | Run by hand, sops asked that service. The way the node runs it there is no network, and `TestSopsHasNoNetwork` checks that as root |
| Both machines rebooted, with the server switched off on the first | Both copies back with all values, and the route with its rules. The first machine took two attempts: under the load of the start, sops did not finish within its 30 seconds |
| A copy killed, still without the server | Back with all values |
| Node process restarted | The copy kept running with its values |
| One copy, and a new file that no machine can open | 0 of 744 requests failed. The old copy stayed and the goal says why |
| The event log read by the build before this one | Refused with `invalid hash`, as the [upgrade notes](upgrading.md#secret-files-and-blocked-requests) say |

Two faults were found on the way and are fixed. A node that was restarted right between
attaching a network and writing down its address could install no network policy any more,
so its goals stayed blocked. That one is older than secret files, and the machine that was
stuck in it went on by itself with the fix. And a container that runs as root could have put
a file beside its secrets, which the next start would have read as more variables.

### Images that update themselves on two machines

The same two machines, a registry on the first whose tags could be moved at will, and four
goals with one copy each. The trial was one minute, the server asked every 15 seconds and read
the repository every 20. One client asked all four sites once a second. The machines are so
slow that starting a copy took 5 to 40 seconds.

| What the tag was moved to | Result | Failed requests |
| --- | --- | --- |
| A good image | On trial at the next question. It took over after it had served for 30 seconds and passed after 3 minutes | 0 of 212 |
| One that exits at once | Undone after about two minutes. The old copy served all the time | 0 of 288 |
| One that runs and never answers | The same | 0 of 169 |
| One that answers for 25 seconds and dies, again and again | Undone after about two minutes, and never got a request | 0 of 432 |
| One that lacks a part in the registry | Not tried. The log names the missing part | 0 of 288 |
| One for another processor | Not tried. The log says so | 0 of 288 |
| With `"versions": "1"`: v1.1.0, v2.0.0 and v1.2.0-rc1 at once | v1.1.0 ran. The server was killed in the middle of the trial, which began anew and passed | 0 of 636 |

| What was done in the repository | Result |
| --- | --- |
| A goal deleted in the middle of a canary, with copies on both machines | Its route went, then all copies on both |
| A goal deleted while another file was broken | Nothing ended. `a4s_git_rejected_files` was 1 |
| The broken file repaired | The deleted one was gone 35 seconds after the server had read it |
| The file brought back | The site answered again after about a minute |
| All files deleted | Nothing ended, and the log names the four goals |

Then a goal with its one copy on the second machine, which had the build before this one.

| What was done | Result |
| --- | --- |
| The goal with `update` | The app ran. The old node refused each question with `unknown field "update"`, and the server went on asking |
| That node updated | The next question found the new image |
| The image replaced where two copies did not fit | The old copy was stopped first, and the site was gone for about half a minute. Such an update is not tried any more, and the log names the reason |
| The event log read by the build before this one | Refused with `invalid hash` |

Three faults were found on the way and are fixed. An image that dies soon after its start had
taken over from the old copy by then, so 34 of 367 requests failed until it was undone. Now it
has to serve beside the old copy first. If a goal changed at the moment its image was undone,
the copy with the failed image was the one that kept the requests. And a goal that changed
while the server restarted in the middle of starting a copy stayed blocked for good, because
the server wanted to delete a copy that was running. That one is older than updates.

Not tried: a registry that is slow or away for long, and more than one copy while the image
dies again and again. `TestFlappingImageIsUndone` covers the second one without containers.

### Two goals on one public host

On the same machine, for a few minutes. `TestCaddySplitsAHost` covers a trusted proxy and the
login of the rest of a host, with a real Caddy and without containers.

| What was done | Result |
| --- | --- |
| A second goal with `"path": "/echo"` | It answered after 5 seconds. The page on the rest of the host answered 147 of 147 requests during all of this |
| `/echo/deep?x=1`, `/echoes`, `/echo/%2e%2e/` | The first went to the new goal, the other two to the page |
| `max_body_kb` of 10, with 10240 and with 10241 bytes | 200 and 413 |
| A visitor with an `X-Real-IP` and an `X-Forwarded-For` of their own | The workload was told the real address |
| `a4s remove` for the second goal | Its route and its copy were gone after 4 seconds, and the page answered 48 of 48 requests meanwhile |
| The log of the gateway afterwards | A line for each request with the real address. None of the node's own checks, and a cookie and a password only masked |
| A Next.js application with 12 secrets as environment variables, beside the original on Kubernetes | The same answers on 25 paths. No secret in the event log, the journal or containerd's store |
| The same image printing a page with its Chromium | 5 seconds, within 232 MB, with seccomp on and no capabilities |
| Its image, of which the registry has only the index left | Started, because the layers had been imported on the node. The node still asked the registry before every new copy then, and does not any more |
| The same application for its real visitors, behind the Caddy of Kubernetes with the original as standby | 40 addresses the same before and after. The gateway of a4s was stopped for a while, and 196 of 196 requests were answered |
| A goal whose image names a registry that does not exist, and which is on the node | Running after 7 seconds |
| A second name for that application | Served 1 second after the goal was submitted, without a restart. 40 addresses the same as before under both names |
| Its own certificates for both names, with the other Caddy still in front of it | Both at the first attempt, 10 seconds after the approval. The other Caddy passes the authority's questions on, and uses the route only with a valid certificate |
| The request log in a file, read by a collector | In the log store of another machine within seconds, with the name that was asked for. Nothing lost or doubled over a rotation and a restart of the collector |

### A password in front of a public page

On one real machine with a public address, asked from another one about 100 ms away.

| What was done | Result |
| --- | --- |
| A `login` added while somebody asked all the time | 8 answers with 200, then 10 with 401, and no other. Neither the container nor Caddy was restarted |
| No password, a wrong one, another user, another path | 401 within one round trip each |
| The right password | The page |
| The password changed | Within seconds the new one worked and the old one did not |
| The node restarted | 17 of 17 with the password got the page, 17 of 17 with a wrong one did not |
| Password and hash searched for in the event log, the state on disk, the journal and Caddy's configuration | Found in none |
| The `login` removed | The page kept asking until `public-route` was approved, and was open 3 seconds later |

### A backup and a restore on one machine

An app that adds rows to a SQLite database all the time, a job that copies the database every
minute, and a job that sends the copy to a restic repository and restores it again. All three
ran as user 10001, from public images of Python and restic, on the emulated machine.

| What happened | Result |
| --- | --- |
| Volumes made for the three | Each belonged to user 10001 before its container started |
| The copy job tried to write into the app's volume | Refused by the kernel: the file system is read-only |
| Copy taken while the app wrote | 1006 rows, complete, and the app ran on |
| Backup and restore in the same job | The restored file is identical |
| Copy job before the app had made its database | Failed, and the next run worked |
| The app's goal changed to a job that restores | The app ran on until the approval was given |
| After the approval | The app stopped, the job replaced its data, and the app came back with the 1006 rows |
| `a4s_job_success_timestamp_seconds` | Moved with each good run and not with a failed one |

The repository was on the same machine.

The same with PostgreSQL 16 on the server of the next section, as user 999 and with its
password and the key of the repository in a file that sops encrypted. Four jobs: a dump, restic,
a trial restore into an empty server, and later the restore.

| What happened | Result |
| --- | --- |
| The official image, first attempt | Did not start: an empty `/run` hid its socket directory. A volume at `/run/postgresql` got around it, and the image's `/run` stays since |
| A dump over the network | Impossible: the firewall of that server drops what one container sends another |
| A dump through the shared socket | Worked, without a password or a network |
| A dump job that was killed | Repeated, with the settings the goal had by then |
| restic: backup, check of all data, restore | The restored file is identical |
| Trial restore into an empty server | 2 of 2 tables, 20000 rows |
| A table dropped, and restored by two jobs while the server ran | The same 20000 rows by checksum. No approval was needed |
| The container of the database replaced | The old one ran on until the approval. The new one had the same rows |

A repository on another machine was not tried.

### Beside K3s on a real server

A small server that already ran a K3s node, set up with `scripts/install-beside.sh`. One
static page, public over IPv6.

| What was done | Result |
| --- | --- |
| Install, and the page | It answered 7 seconds after the goal was submitted. a4s itself used about 165 MB |
| The K3s node | Its pods, firewall rules and site stayed as they were |
| A way out of the container | None, neither to the internet nor to the cluster |
| Container killed | Back in under a second |
| Node, server or containerd killed | No request failed, and the container stayed |
| Caddy killed | Back after 6 and 12 seconds, with the certificate it had |
| a4s itself replaced by a newer build | All 122 requests made meanwhile were answered, and the container stayed |
| Its page changed, with a build that stopped the copy first | 9.8 seconds without the page |
| a4s replaced by the build that updates beside the copy | All 115 requests were answered, and the container stayed |
| Its page changed with that build, first attempt | The new copy did not start, see below. All 856 requests were answered with the old page |
| The change taken back, and made again | All 208 and 264 requests were answered. The second time both copies were replaced and the goal was met after 13 seconds |
| A certificate from Let's Encrypt | Issued and served. Two earlier attempts were issued too, but the download answered 404. The goal was blocked for as long as the page did not answer |

The new copy did not start because `systemd-udevd` had changed the hardware address of
the host's end of its network after the plugin had reported it, so the plugin's check
refused a network that worked. The check now leaves the host's own addresses out. The
plugin accepted the recorded network without them on that server.

| With that fix | Result |
| --- | --- |
| a4s replaced by the build with the fix | All 117 requests were answered, and the container stayed |
| Its page changed five times in a row | Each update ended after 12 to 16 seconds. 791 of 792 requests were answered |
| The address changed on purpose, 5 ms after it was recorded | Both new copies started. All 475 requests were answered |
| `hsts` changed on its route | Browsers got the new header, and both containers stayed. All 65 requests were answered |

After the sixth update within ten minutes the disruption budget held back the removal of
the stand-in, which is what it is for. Both copies served the new page meanwhile.

The one lost request got no answer at all. Every change of a route gives Caddy a whole
configuration, and Caddy then opens new listeners and closes the old ones. On an idle
machine, without a4s, 270 reloads under about 690 connections a second lost 94 of 10387.
`net.ipv4.tcp_migrate_req=1` ended the resets, which come from Linux dropping what waits on
a closed listener. Connections that Caddy had just accepted were still closed: 57 of
10526.

Its ufw refuses what passes the host, and K3s sends traffic on bridges by there, so no
container reached another one. With `--open-host-firewall` and `--dns`:

| What was done | Result |
| --- | --- |
| a4s replaced by the build with the option | All 137 requests were answered, both containers and Caddy stayed |
| An app read a PostgreSQL database by its service name | 20000 rows, three times out of three |
| Two apps whose policy does not name them | Refused by the database, and without internet as before |
| The internet, by name | Reached, where the policy allows it |
| The provider's metadata service, the Kubernetes API, the tailnet, the API of a4s | Closed |
| PostgreSQL from the official image, without a volume at `/run/postgresql` | Started |
| 300 lookups of the name from a Debian image | None failed |
| 1500 and 300 lookups from an Alpine image | 2 and 7 failed, which is mended, see below |

On an emulated machine with ufw, the rules were back 10 to 17 seconds after somebody had emptied
the `FORWARD` chain, were there after a reboot before the first workload, and were gone after
a start without the option.

Those lookups failed because containers were given the provider's name servers beside the
node's, and musl takes the first answer. Now the node is the only one and passes all other
names on:

| What was done | Result |
| --- | --- |
| a4s replaced by the build with that change | All 133 requests were answered, both containers and Caddy stayed |
| Lookups of a service name | From an Alpine image none of 2000 failed, from a Debian image none of 500 |
| Lookups of two names on the internet | None of 300 failed from either |
| Both kinds of names over TCP | Answered |
| The node restarted while both looked names up without a pause for 45 seconds | One lookup failed, within a tenth of a second of the restart |

Not tried there: removal, which was tried on an emulated machine only.

Caddy ended its attempts after the second failed download, and publishing the route anew
got the certificate. Since then the node makes Caddy ask again by itself. That was tried
with a real Caddy and an authority that loses certificates, on an emulated machine
(`TestCaddyGivesUpAndIsMadeToAskAgain`), and not yet with Let's Encrypt.

## Next milestone

First verify the
[release gates](architecture-verification.md#release-gates-in-dependency-order)
on disposable Linux nodes. Resolve the [open defects](#open-defects-from-the-november-2026-review)
and the remaining [security requirements](security.md#required-before-production)
before production use. Operational priorities include the following.

1. Finish the container sandbox. Seccomp and user namespaces are in place, but
   a container still runs as the image's own user unless an operator pins one,
   and no AppArmor profile is selected.
2. Record measured failure behavior under sustained load and multi-node
   operation, beyond the single verified round trip. The safeguards are now
   driven against each other in simulation, which found two deadlocks, but
   nothing has observed them pacing a real cluster in trouble.
3. Turn on `--require-signed-images` with a real build signer. The mechanism
   and the `a4s attest` tool exist; nothing in this repository's own examples
   uses them, because their digests are simulation placeholders.
4. Verify snapshot provenance in the gateway independently, rather than
   trusting the node that produced it.
5. Rotate a secret without replacing the allocation that mounts it.
6. Automatic failover. A follower replicates and refuses an unsafe promotion,
   but nothing elects one: stopping the primary and starting a server on the
   replica is an operator or supervisor decision.

Production deployment remains blocked pending these checks and fixes.
