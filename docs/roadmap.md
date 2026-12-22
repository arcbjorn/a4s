# Roadmap

The roadmap is ordered by risk reduction. A later phase must not compensate for
an unproven earlier trust boundary. Each milestone has an observable exit
criterion.

The [2026-12-22 architecture verification](architecture-verification.md)
reopens several exit criteria for the current build. Earlier hardware results
remain historical evidence. The immediate milestone is a repeatable first
service on a disposable Linux node.

## Product direction

a4s aims to replace the Kubernetes/K3s control plane for a small multi-node
Linux environment while retaining mature data-plane components such as
containerd, runc, CNI plugins, Tailscale, filesystems, and an HTTP gateway.

The differentiator is not workload type. It is an agent-first control layer in
which specialized agents propose cross-domain plans and a deterministic kernel
owns authorization, typed capability issuance, bounded mutation, and
verification.

## M0 control and node boundary

The control and node contract has test coverage.

Complete:

- Goal/world/proposal/action/evidence vocabulary.
- Deterministic placement and network agents.
- Whole-proposal authorization and simulation.
- Memory reconciliation and hash-chained events.
- Signed node envelopes and durable idempotency ledger.
- Containerd pull/create/start adapter and contract tests.
- Linux cross-build.

Also complete since the original plan:

- Stop and delete actions with capacity release.
- Real process, TCP, and HTTP readiness observation with expiry.
- Durable world projection rebuilt from recorded evidence.
- Node desired-state supervision with a crash-loop budget.
- Controller-to-node protocol and an end-to-end acceptance suite.
- Action replay across node-process restart, proven in test.
- Validation against live containerd on linux/amd64 and linux/arm64.

Recheck the exit criterion on this build. A digest-pinned stateless
container must reach independently verified readiness. Repeating signed
actions after a node restart must preserve a single running instance.

## M1 server-to-node round trip

Build:

- Long-running single-server process.
- Durable goal, approval, observation, proposal, action, and evidence event API.
- SQLite WAL event log and rebuildable world projection.
- Controller signing-key custody.
- Node enrollment and mutual authenticated transport over the tailnet.
- Short-lived envelope issuance with enforced target leases.
- Node heartbeats, capability inventory, and signed observations.
- Per-message result/error protocol.
- Recovery for dispatched actions without completion events.

SQLite WAL, durable goal replay and signed actions are implemented. The
controller still needs to authenticate itself during enrollment. A fresh
installation needs an explicit base inventory.

The exit test starts from a blank cell, enrolls a node, reaches measured
readiness and restarts either daemon at each dispatch boundary without
losing history or duplicating effects.

## M2 complete stateless lifecycle

Build:

- Stop, signal, kill deadline, delete, and snapshot cleanup actions.
- Restart policy and crash-loop budgets.
- Orphan container/task/snapshot discovery.
- Process, TCP, and HTTP probes with expiry.
- Compensation and rollback execution.
- Rolling replacement agent with availability and disruption limits.
- Garbage-collection policy with dry-run evidence.

Rollout policy and operator-approved rollback are implemented. First
launch can miss prepared resources, stopped tasks can block restart and
image collection has no registered proposer.

The exit test deploys, updates, fails, restarts, rolls back and deletes a
service across server and node crashes without manual runtime changes.

## M3 node-local network and gateway

Build:

- CNI ADD, DEL, CHECK, and GC adapter.
- Bridge, host-local IPAM, port mapping, and firewall configuration.
- Allocation network namespace ownership.
- Node-local service directory and DNS cache.
- Local gateway consuming atomic signed route snapshots.
- Tailnet and public exposure approvals.
- Independent route and TLS evidence.
- nftables policy compilation from typed intent.

Avoid transparent cross-node allocation IP routing initially. Route named
services through node gateways over Tailscale.

Adapters exist. Namespace creation, multi-goal composition, policy
enforcement and independent route measurement remain open.

The exit test uses two services on two nodes. Resolve both names, verify
allowed and denied traffic, remove a route and recover certificates after
restart. An empty upstream must fail the reachability check.

## M4 sources, schedules, secrets, and observability

Build:

- Git source adapter that submits versioned goals.
- Recipe format for native a4s services and one-way Kubernetes importer.
- Schedule and batch agents.
- Secret broker with opaque node-scoped mounts and version-only evidence.
- Metrics, traces, structured node logs, and event-log query API.
- Operator approval UI or CLI with strong authentication.
- Canary rollout and operator-approved rollback.

Git ingestion, schedule validation, secret staging, canary calculations,
logs, metrics and operator tools exist. Due-time gating, job completion,
mount verification and live traffic weighting remain open.

Rollback requires operator approval. The recipe format and Kubernetes
importer are deprioritized per [ADR 0003](decisions/0003-no-kubernetes-api-compatibility.md).
Tracing remains open.

The exit test deploys a stateless service from a versioned repository with
secret handling, monitoring, TLS, health checks, canary traffic shifting, and
operator-approved rollback.

## M5 durable workload safety

Build:

- Volume identity, node affinity, and ownership leases.
- Snapshot, transfer, restore, and checksum actions.
- Off-host backup policy and scheduled restore tests.
- Quiescence evidence and explicit ownership handoff.
- No-duplicate fencing under network partition.
- Database-specific agent only after generic volume recovery works.

Ownership generations, handoff checks and snapshot verification exist.
Backup and detach proposals are missing from the production loop. Database
managers and observers are absent from node startup.

The exit test restores an application-consistent backup on a second node,
checks the data and proves the former writer stays fenced through reconnect.

## M6 platform migration (on hold)

Migrate in reversible order:

1. Low-risk stateless application on an alternate endpoint.
2. Additional stateless services.
3. Gateway and certificates while retaining an external recovery path.
4. Git source and deployment automation.
5. Monitoring and logs.
6. Simple stateful services with verified restore.
7. Git hosting and secret infrastructure late.
8. PostgreSQL only after database-specific promotion and restore tests.

Exit criterion: one complete cell can bootstrap, converge, serve traffic, and
recover without Kubernetes components while the old environment remains a
tested rollback path.

## M7 remove K3s

Exit criterion:

- A blank Linux node joins with authenticated identity.
- Authorized goals converge after server and node restart.
- Networking, TLS, secrets, volumes, schedules, and observability recover.
- Public and private services remain within declared policy.
- Backup restore and controller-loss procedures are rehearsed.
- K3s removal from one cell does not remove the independent recovery path.

Only then should the remaining K3s control plane be retired.

## Explicit non-goals

- Kubernetes API compatibility as a permanent feature.
- Reimplementation of OCI runtime, container image, filesystem, VPN, or TLS
  primitives already provided by mature tools.
- Arbitrary shell or host-command actions.
- Model dependency for bootstrap, routine convergence, or basic repair.
- Automatic stateful relocation based only on missing heartbeat.
- Multi-server consensus before single-server recovery is proven.
- Transparent cluster-wide allocation IPs without a demonstrated workload need.
- General plugin marketplace before the action vocabulary stabilizes.
- Supporting every Kubernetes workload or Helm chart.

## Decision gates

Before starting a milestone, answer:

1. What exact failure or workload requires it?
2. What new authority enters the system?
3. Can the kernel validate it deterministically?
4. What evidence proves success independently?
5. What is the idempotency identity and crash window?
6. What is the compensation or safe blocked state?
7. How will it be tested on a disposable target?
8. Does it preserve the ability to operate without a model provider?

If those answers are unclear, refine the protocol before implementing the
adapter.
