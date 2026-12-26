# Project status

Status date: 2026-12-26

Version: `0.2.0-dev`

**The changes of 2026-12-26 compile and have not been tested**: recovery archives,
controller epochs, the second handshake, goals driven side by side, repairs of copies that
hang, chained jobs, expected answers, admission for production, the rules for git, and
[containers and init steps](#containers-init-steps-and-goal-identity). Their
tests are written and were not run. What this page says about tests and measurements is about
the builds before that.

The standard suite and cross-builds passed for those. A real service was started, broken and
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

Nodes and the server prove possession of their keys to each other, sessions are
encrypted, and replicated history is signed. Other answers of the operator API are
not. Use a protected network or authenticated tunnel for it. See [security](security.md) for the remaining production blockers.

## Implemented

This inventory includes library capabilities. The running server omits
the storage agent, and the node command leaves the database and agent
workload managers, specialized observers, queues and runtime API unset.
See [production wiring](architecture-verification.md#5-separate-available-actions-from-working-control-loops).

### Control kernel

- `a4s.io/v1alpha1` goal and observed-world types.
- Scenario normalization and strict JSON decoding.
- Workloads of several containers, each with its own command, variables, user, limits and
  mounts, on shared volumes and one address, with configs, memory as scratch space and
  directories of the node. Fields that nothing carries out yet are refused by name.
- Init steps before a start, each attempt written down on both sides before it is made.
  One that may not be repeated and did not end well waits for an operator.
- Generations of a goal, and approvals that are for one of them.
- A uid for every copy, in every action and answer about it.
- Conditions of a goal, recorded when they change.
- Grants for single workloads in a file of the server, and a ceiling on every node.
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
- Channel encryption with ephemeral X25519 shares, per-direction keys and
  sequence numbers. Both sides sign the handshake, the controller first. The
  controller signs individual actions as well.
- Several actions at a time on one session, and taking back an image pull.
- A node remembers the latest controller epoch it has served and refuses earlier
  ones.
- Memory, its limit, kills and restarts of each copy as metrics.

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
  although an update destroys no data, unless the server's workload policy says
  otherwise for it. It cannot be moved to another node.
- A copy that hangs and keeps data is restarted twice and never replaced. An agent
  workload that keeps measuring unready is not repaired at all.
- Abandoned copies of a withdrawn goal are not removed when their node returns,
  and they keep its automatic cordon in place until an operator lifts it.

### Server and event log

- A replaced controller stops once a node that has served the new one tells it so,
  or once it sees the new one in a shared anchor. Until then it acts on the nodes
  that only it can reach.
- One goal decides at a time, and it keeps the turn while a node creates, stops or
  deletes a copy or changes routes, names or rules. A node that hangs in one of
  those holds up every other decision for up to 2 minutes, until its session ends.
- The best-effort Go history helpers omit read errors. The operator API uses
  checked reads.
- A goal withdrawn while its file remains comes back with the next commit.
- A goal whose `id` changes in the repository is taken away and started anew, so
  its app is gone for a moment.
- A trial of a new image sees what readiness sees, and what its route has under
  `expect`. An app without that which answers its check and does the rest wrong passes.
- A recovery archive holds neither the data of apps nor the certificates of the
  gateway. The restore has not been rehearsed on a blank machine.
- One node is asked whether an image has a part for its processor. If the nodes of
  a workload differ, the others may find out only in the trial.

### Node

- A ledger replay older than the attestation age is refused forever, which can
  wedge an idempotent retry after a long partition.
- The server learns of a restart by the supervisor only through the next probe.
  What the supervisor did is in the node's log.
- When a host shuts down, containers are only asked to stop by systemd's last
  step, after containerd is gone. One that ignores SIGTERM delays the reboot by
  90 seconds.
- Logs of a deleted allocation stay until somebody removes them.
- Only an image pull and a look into a registry can be given up. A shutdown waits up
  to 20 seconds for any other action in flight.
- The name server of containers and the connections to services on other nodes are part
  of the node agent, and stop for the moment it is restarted.
- Backup fetches are not staged, and copying a tree (a snapshot, a restore, a backup)
  follows symlinks swapped in after the check.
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

## Containers, init steps, and goal identity

**None of this has been run.** It was written on 2026-12-26 against `8b34d68`. It compiles, its
tests are type-checked with `go vet`, and neither they nor the tests from before have been run
with it. Nothing of it was tried with a real containerd. Before a server or a node runs it for
real, these need a look on a disposable Linux machine:

- capabilities for a process that is not root, `NET_BIND_SERVICE` first
- scratch and `/dev/shm` sizes against the memory limit
- a read-only root with mounts at paths that the image does not have
- the state of containers and steps after a reboot in the middle of a migration
- a server that is started from a backup which is older than the last update of a running app
- a volume that was filled before a4s had it, whose files belong to somebody else than its `owner`

What is left out on purpose, or because a4s does it another way since the design was written:

- `pull_secrets`. The login for a registry belongs to the node (`--registry-logins`).
- Importing files of sops. Nodes open them themselves.
- A grant for secrets as variables. They have been possible without one in the short form.
- Refusing a workload in the short form whose image runs as root.
- An inventory of a node after the server's history was restored. What the server remembers wrongly
  shows with the first probe, and the node takes a running copy over or makes room, see
  [copies](control-protocol.md#copies). A restored history with an old goal in it brings that old
  version back for workloads without volumes, until the current goal is submitted.

The uid of a copy has the [epoch](control-protocol.md#controller-epochs) of its controller in it.
How a restored controller and the copies of a node find together again has not been tried either.

## Verification results

The standard suite, the race detector, the architecture tests and the cross-builds
pass in CI. Tests that need Linux privileges, a real Caddy or a real containerd are
run on a disposable machine, see [development](development.md).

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
