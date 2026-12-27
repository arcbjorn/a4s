# Codebase guide

## Repository layout

```text
.
|-- AGENTS.md                 local engineering instructions
|-- CHANGELOG.md              human-readable change history
|-- CONTRIBUTING.md           contribution expectations
|-- LICENSE                   Apache-2.0
|-- README.md                 project entry point
|-- cmd/a4s/                  CLI composition root
|-- cmd/a4s-convert/          goals and Kubernetes objects, a program of its own
|-- cmd/a4s-kube/             a4s behind a Kubernetes API, a program of its own
|-- control/                  trusted control vocabulary and kernel
|-- server/                   long-running control plane and operator API
|-- eventlog/                 durable controller event records
|-- node/                     signed dispatch and runtime adapters
|-- reason/                   model-backed control agents
|-- source/                   goals from a versioned repository
|-- release/                  what a signed release is, and the keys it is checked with
|-- update/                   replaces the a4s of a host with a release, and goes back
|-- kube/                     conversion between goals and Kubernetes objects
|-- cluster/                  a Kubernetes API on one side, the operator API on the other
|-- obs/                      structured logging and metrics
|-- internal/fsutil/          crash-safe file writes shared by every package
|-- docs/                     handbook and decision records
|-- examples/                 safe simulation inputs
|-- scripts/                  installing, releasing, and what CI runs; links, schema and replay are programs
|-- Makefile                  make check runs what a change has to pass
|-- init/systemd/             service units
|-- .github/workflows/        CI
|-- go.mod / go.sum           pinned Go module graph
`-- .go-version               expected Go toolchain
```

The project deliberately has no framework, generated source, or hidden service.

## Package ownership

### `control`

This is the trusted control-plane kernel and should stay independent of
containerd, networking implementations, model SDKs, and transport libraries.

| File | Responsibility |
|---|---|
| `types.go` | Goal, world, agent, proposal, action, evidence, and event vocabulary |
| `validate.go` | Scenario normalization and input validation |
| `agents.go` | Deterministic placement and network reference agents |
| `policy.go` | Capability grants, goal scoping, proposal authorization, plan simulation |
| `admit.go` | Default-deny admission of executor and probe evidence |
| `executor.go` | Executor interface and simulated memory data plane |
| `engine.go` | Reconciliation coordination, event ordering, verification |
| `projection.go` | Pure, idempotent world projection from evidence |
| `durable.go` | Projection rebuilt from recorded history |
| `approval.go` | Operator grant issuance, expiry, and revocation |
| `keyset.go` | Controller keyset states and rotation rules |
| `lease.go` | Target leases with expiry, so proposals cannot interleave, and the room that authorized plans are about to take |
| `turn.go` | Several goals side by side: who decides, and when the others may go on |
| `epoch.go` | Which controller a history belongs to, and which of two is the later one |
| `production.go` | What a goal has to say in production |
| `rollout.go` | Drift retirement, availability floor, and rollback resolution |
| `probe.go` | Readiness declarations and observation freshness |
| `directory.go` / `resolve.go` | Service discovery and cluster-wide name zones |
| `netpolicy.go` | Typed network intent compiled to permissions for a node |
| `shared.go` | One node's names and rules, computed from every goal |
| `ownership.go` | Which goal a workload, a volume or a host belongs to |
| `attest.go` | Node evidence signing and verification |
| `schedule.go` | Schedules and cron parsing |
| `job.go` | Runs of scheduled workloads: when one is due, what it needs, how it ended |
| `route.go` | What a gateway is given for a route, and whether the route is served |
| `route_names.go` | The names of a route: which ones are allowed, who has them, and when a new one needs an approval |
| `route_expect.go` | What a route has to answer, and the paths its login leaves open |
| `route_path.go` | Routes that begin at a path, and what goals on one host have to agree on |
| `standing.go` | Checking the rest of a plan again before each step |
| `canary.go` | Canary steps, what a hold keeps back, and endpoint traffic weights |
| `launch.go` | How a process starts: command, arguments, environment, files, and what they may not hold |
| `containers.go` / `containers_validate.go` | The long form of a workload: its types, what they mean when left out, its digest, and what may be declared |
| `support.go` | The fields that a goal can have and that are refused by name, because nothing carries them out |
| `initsteps.go` | Steps before a start: which one is due, what is known about an attempt, and what an operator decides |
| `workload_policy.go` | What the server grants to single workloads |
| `generation.go` | Counting the versions of a goal, and which one an approval is for |
| `identity.go` | The uid of a copy, and putting it into the actions of an authorized plan |
| `conditions.go` | How a goal is at the end of a run |
| `standin.go` | Updating a service that has one copy: the stand-in. And which copy gets no more requests, because it is replaced next |
| `leaving.go` | Taking away what a goal has when it is over: when nothing is left, and what may not go yet |
| `update.go` | Goals that follow an image registry: which image is next, its trial, and the way back |
| `spread.go` | Failure domains and per-domain replica ceilings |
| `disruption.go` | Cluster disruption budget and per-target failure backoff |
| `clusterbudget.go` | Cluster-wide compute, allocation, and agent spend ceilings |
| `run_history.go` | Leaving out of history a run that repeats the last one |
| `node_lifecycle.go` | Cordon, evacuation planning, and schedulability |
| `node_loss.go` | Replacing the work of a lost node and cleaning up when it returns |
| `retry.go` | Pacing actions that keep failing |
| `remediation.go` | The repair ladder: cordon, abandon, reclaim, uncordon, retire, repair, evacuate |
| `repair.go` | Copies that run and do not serve: when one is restarted or replaced, and when nothing more is tried |
| `provenance.go` | Image build attestations and trusted signers |
| `storage_agent.go` | Volume backup, restore verification, and handoff proposals |
| `plan.go` / `explain.go` / `diagnose.go` | Dry run, causal history, and deterministic diagnosis |
| `modelcontext.go` | Redacted model input and explanation provenance |
| `modeldecode.go` | Strict decoding of untrusted model output |
| `engine_test.go` | End-to-end kernel safety and convergence tests |
| `agent_workload_test.go` | Agent-workload budget, tool-grant, drain, and queue rules |

Dependency direction:

![The control package uses only the Go standard library. It can check the researcher’s network policy without calling a model.](assets/control-dependencies.svg)

Preserve that property unless there is a compelling, recorded reason.

### `reason`

Model-backed control agents. It is separate from `control` precisely so the
kernel keeps the property above: dependencies point inward, and nothing in
`control` imports `reason`.

| File | Responsibility |
|---|---|
| `diagnoser.go` | Model-backed diagnosis with deterministic fallback and provenance |
| `anthropic.go` | Minimal Messages API client implementing `Completer` |

![The optional reason package imports control. If a model cannot explain a failed start, control.LogDiagnoser uses the event log. The kernel has no dependency on reason.](assets/reason-dependencies.svg)

### `server`

The long-running control plane. It owns the durable event log, rebuilds the
world projection from it on every start, accepts enrolled node connections, and
serves the authenticated operator API.

| File | Responsibility |
|---|---|
| `server.go` | Startup, log ownership, projection rebuild, reconciliation, leases |
| `goals.go` | Durable goal submission, withdrawal, and recovery |
| `leaving.go` | Ending the goals whose files are gone from the repository |
| `images.go` | Asking a registry for goals with `update`, and keeping or undoing what it has |
| `state.go` | One goal with its generation and its conditions, for whoever asks |
| `api.go` | Operator HTTP surface and the request-body limit applied before auth |
| `apiauth.go` | Signed-envelope verification and the single-use nonce ledger |
| `apibody.go` | Carries the pre-read body to handlers, since the signature covers its digest |
| `standby.go` | Follower log ingestion and the anchored promotion gate |
| `head.go` | Signing the end of a batch of replicated records, and checking it |
| `cordon_test.go` | Operator cordon durability, attribution, and safeguard counts |
| `node_loss_test.go` | Lost and retired nodes across restarts, and upkeep of met goals |
| `approval_test.go` | Durable approval admission and restart survival |

![The server uses control to check a model goal, eventlog to record decisions, obs to export metrics and internal/secretfile to find encrypted files.](assets/server-dependencies.svg)

### `recovery`

One encrypted and signed archive of everything a controller and its node cannot be rebuilt
without, the append-only transfer of it to another machine, and the way back. It knows files
and the event log, and nothing about goals.

| File | Responsibility |
|---|---|
| `config.go` | What goes in, for whom it is encrypted, and where it goes |
| `archive.go` | Collecting, signing and encrypting, and which archives stay here |
| `transfer.go` | The receiver behind an SSH forced command, and the sender |
| `restore.go` | Checking an archive in full, and putting it back in a new epoch |

![The recovery package uses age to encrypt the archive and internal/fsutil to save it. On restore, eventlog verifies the log and control rebuilds the world from events.](assets/recovery-dependencies.svg)

### `source`

Goals from a versioned git repository. It is deliberately thin: a repository is a
transport for goal documents, and every goal it reads is admitted through the
same validation as one submitted over the operator API. Nothing here can
authorize anything, and a repository cannot carry an approval.

| File | Responsibility |
|---|---|
| `git.go` | Ref polling, goal decoding, submission through admission, which goals the repository still has, and that it only moves forward |

Git execution comes from `agentic-git/pkg/gitcmd`, which passes arguments as a
slice with no shell, replaces the environment rather than inheriting it, and
times every invocation out. The mirror is bare, so a repository cannot write a
working tree onto the control plane.

![The source package uses agentic-git/pkg/gitcmd to fetch a commit and control.Goal to represent the researcher workload. The server checks the goal separately.](assets/source-dependencies.svg)

### `release`

What a release is: the signed manifest, its parts and the public keys that every build
carries. Standard library only. It has no network and no file access, so that everything a host
trusts can be read in one sitting. `scripts/release` makes these files.

### `update`

Brings the host it runs on to a release. `System` is all it asks of that host, and the tests have
another one, whose power goes at every step. Whatever it changes is saved before, with a record
that the next start finds. The server never calls it: it writes down which release is wanted.

### `obs`

Structured logging and in-process metrics for both daemons. It is separate so
neither the kernel nor the node depends on an observability library, and so
diagnostics never contaminate the protocol stream.

| File | Responsibility |
|---|---|
| `log.go` | Level and format selection, refusing an unrecognized value |
| `metrics.go` | Counters and gauges behind a closed set of outcome labels, and gauges with a value per goal or node |
| `text.go` | Prometheus text exposition rendering, without a client library |

### `internal/fsutil`

Atomic replace, exclusive create, and directory sync. Every durability claim
elsewhere reduces to writing the bytes, syncing the file, and syncing the
directory that names it; getting one wrong is invisible in tests and shows up
only as an empty or missing file after a power loss, so the steps live here
once. Use it for any file a4s must not lose or tear. It depends only on the
standard library.

### `eventlog`

`eventlog.File` implements `control.EventSink`. It appends hash-chained records
to SQLite in WAL mode with `synchronous=FULL`, and validates the chain on
replay.

The chain is kept on top of the database rather than replaced by it: SQLite
establishes that the rows are the ones committed, and the chain establishes
that they are the ones a4s wrote. Each hash covers the event as it decodes,
because verification re-encodes what the database holds.

It is an event durability primitive rather than a complete server database.
World projections are rebuilt from it in `control`; compaction remains future
work.

Dependency direction:

![The eventlog package encodes action.completed as a control event and persists it in SQLite. It uses internal/fsutil to write the backup manifest.](assets/eventlog-dependencies.svg)

The anchor is a separate append-only file, not a row in the database. Storing the
witness inside the thing it witnesses would defeat it.

### `node`

The node package owns the host mutation trust boundary.

| File | Responsibility |
|---|---|
| `envelope.go` | Signed action envelope, signing, and verification |
| `dispatcher.go` | Signature gate, idempotency gate, runtime dispatch, read-only probes |
| `file_ledger.go` | Persistent successful-dispatch results |
| `enroll.go` / `channel.go` / `x25519.go` | Authenticated enrollment and the encrypted channel |
| `listen.go` / `remote.go` | Node enrollment, the session registry, and short-lived capability issuance |
| `session.go` / `session_linux.go` | Session limits, several actions at a time, dead-peer detection, and the node's reconnect loop |
| `epoch.go` | The latest controller epoch this node has served |
| `usage.go` | Memory, kills and restarts of each copy, from the kernel's control groups |
| `desired.go` / `supervisor.go` | Durable authorized intent and local reconciliation |
| `job.go` | Starting a copy of a job at most once, and how it ended |
| `container_runtime.go` | Runtime-neutral action-to-container contract, and the launch from the durable record |
| `group.go` | Allocations of several containers: their specs, secrets, stop, delete, and state |
| `init_journal.go` | Starting an attempt at an init step at most once, and how it ended |
| `ceiling.go` | What this node lets any container have at most |
| `files.go` | Configuration, hosts and resolver files bound into containers |
| `logs.go` | Allocation log rotation |
| `registry.go` | Which login belongs to which image registry |
| `images.go` | What a registry has under a tag or among its releases, and whether this machine could run it |
| `containerd_linux.go` | Linux containerd implementation and OCI profile |
| `containerd_other.go` | Explicit unsupported-platform behavior |
| `cni_linux.go` / `cni_check_linux.go` / `network.go` | Allocation addressing through CNI, called with `libcni` |
| `netns_linux.go` | Creating, finding and removing network namespaces |
| `dns.go` / `dns_linux.go` | The name server of this node's containers, which answers for the a4s zone |
| `dns_forward.go` | Passing all other names on to the name servers of the host |
| `services.go` / `services_linux.go` | Addresses for services on other nodes, and the mutual TLS connections that carry callers there |
| `forward.go` | A socket for each copy on another node, through which the gateway of this one reaches it |
| `gateway_upstreams.go` | The addresses of copies in files that Caddy reads for each request, so that replacing one does not reload it |
| `router.go` / `gateway.go` | Routing each action to its capability and serializing allocation changes; atomic route snapshots applied to the Caddy gateway |
| `firewall.go` | nftables rules in each container's network namespace, before its process starts |
| `hostfirewall.go` | iptables rules that let containers through a host firewall which denies by default |
| `volume.go` / `snapshot.go` / `backup.go` / `handoff.go` | Fenced volumes, checksummed snapshots, off-host backup, ownership moves |
| `gateway_expect.go` | Asking a route for what its goal expects |
| `gateway_login.go` | The password in front of a route: opening it, its hash for Caddy, and the check that it is asked for |
| `secret.go` | Secret material, tmpfs mounts, and the older sealed format |
| `sops.go` / `sops_linux.go` | Opening files that sops encrypted, without a network, and the node's age key |
| `secret_env.go` | Secrets as environment variables: the program a container starts with |
| `database.go` / `postgres.go` | Engine-consistent database backup and readiness |
| `agent.go` | Per-allocation tool envelopes, budget meters, tool-call gate, drain |
| `probe.go` | Readiness measurement and per-kind observer routing |
| `observe.go` | Readiness measured remotely, routed to the node holding the allocation |
| `provider.go` | Model-provider egress measurement, caching, and expiry |
| `queue.go` | Durable work queue, leased claims, and the agent claim gate |
| `runtime_api.go` | Workload-facing `a4s.agent/v1` surface and runtime credentials |
| `*_test.go` | Signature, replay, tamper, contract, and durability tests |

Dependency direction:

![The node reads control actions, saves state with internal/fsutil and reads encrypted files with internal/secretfile. The Linux adapters use containerd and libcni. For GPU workloads, node/gpu.go uses the CDI library to apply vendor settings at container creation.](assets/node-dependencies.svg)

The generic container runtime translates a broad `control.Action` into a much
smaller `ContainerBackend` interface. This makes the authority boundary easy to
fake in tests and prevents containerd types from leaking into the kernel.

### `cmd/a4s`

The CLI is the composition root. It owns flags, file/stdin/stdout behavior, and
wiring concrete implementations together.

Commands:

| Command | Composition |
|---|---|
| `validate` | Scenario decoder and validator |
| `simulate` | Memory executor, built-in agents, kernel, optional event sink |
| `server` | Event log, projection rebuild, node listener, operator API, leases |
| `node` | Key loader, containerd runtime, ledgers, dispatcher, supervisor, enrollment |
| `keygen` / `keys` / `seal` | Key material: single keys, rotatable keyset, sealed secrets |
| `attest` | Signed build-provenance statement for a digest-pinned image |
| `plan` / `explain` / `diagnose` | Read-only introspection over the kernel and history |
| `approve` / `history` | Signed operator grants and recorded-history queries |
| `backup` / `restore` | Verified copies of the event log |
| `recovery` / `takeover` | Encrypted archives of a whole controller, and a new epoch for a history that goes on elsewhere |
| `check` | Goals of a directory judged without a server |
| `convert` | Starts `a4s-convert`, see [below](#kube-and-cmda4s-convert) |
| `releases` / `accept-commit` | Which image each goal runs, and agreeing to a commit that does not follow the last one |
| `new` | A goal for an image, whose digest and user a registry tells |
| `submit` / `secret` / `status` / `events` / `cordon` | Signed operator requests against a running server. `settings.go` finds the server and the key |
| `help` / `completion` | From the table of all commands in `commands.go` |
| `start-with-secrets` | Not for people: the first program of a container that gets secrets as variables |
| `standby` | Follower replicating a primary's history over the operator API |
| `version` | Stamped version, commit, and build date |

A new command is a line in `commands.go`, which `help`, completion and a test read. Each command lives in its own
file, and every command is a method on `cli`, which carries the process's
stdin, stdout, and stderr. Commands never touch `os.Stdout` directly, so tests
drive the real command code with buffers; `server` and `node` both check their
required flags before opening anything, and a daemon component that stops
cancels the daemon with its cause.

### `cluster` and `cmd/a4s-kube`

Keeps goals and the objects of a Kubernetes API together. `controller.go` goes round: objects to goals, goals to the
server, and back. `status.go` and `pods.go` write what became of them, `logs.go` answers for the output of
containers, `seal.go` encrypts Secrets, and `images.go` remembers what a tag stands for. It is a client on both
sides and decides nothing. What a manifest means is in `kube/cluster.go`.

### `kube` and `cmd/a4s-convert`

Conversion between goals and Kubernetes objects, in both directions. `a4s` must not import
`kube`: the types of Kubernetes come with about a hundred packages, and `a4s` runs as root on every node.
CI checks that. `a4s convert` starts the other program, like a plugin of `kubectl`.

| File | Responsibility |
|---|---|
| `read.go` | Strict reading of YAML and JSON, which kinds there are, and dropping the values of Secrets |
| `leftover.go` | Refusing every field that nobody has read |
| `apps.go`, `pod.go`, `env.go`, `volumes.go`, `network.go` | Objects to goals: workloads, containers and probes, variables, storage and files, connections |
| `witness.go` | Which image and which user a running pod has |
| `export.go` | Goals to objects |
| `hosts.go` | The names of services, both ways |
| `forms.go` | The short form of a workload and the long one |
| `files.go` | Naming the files beside a goal again |
| `convert.go`, `merge.go` | Keeping the original, putting changes back into it, and checking the result |

`take` reads a field and empties it. A field that a handler does not take is refused by
`leftovers`, so forgetting one is an error and no silence. `TestEveryFieldIsReadOrRefused` sets every
field of every kind once and expects to hear of it. The ones that may pass quietly are listed there.

## Main control call path

![In the local-agent.json simulation, the network planner proposes apply_policy first. The kernel checks the plan and the memory executor returns policy.applied. The placement plan starts one researcher. A probe confirms readiness at revision 9.](assets/control-call-path.svg)

World revision increments once for every successfully executed memory action.
Events observe the current revision at the instant they are recorded.

## Main node call path

![After startup and enrollment, the node verifies the signed start_allocation request for researcher-0. The dispatcher loads the saved allocation and calls Launch. The node records the result for retries and returns evidence of a running container.](assets/node-call-path.svg)

Alongside that, the supervisor keeps durable desired state true on its own
interval, which is what lets workloads survive a control-plane outage.

The dispatcher records only successful operations. An execution error remains
retryable. The backend must therefore make every mutation safe to repeat.

## Adding an action kind

An action is a cross-cutting security feature, not only a new switch case.
Change it in this order:

1. Define the action and fields in `control/types.go`.
2. State preconditions, idempotency identity, evidence, timeout, and
   compensation behavior in `docs/control-protocol.md`.
3. Add deterministic validation in `control/policy.go`.
4. Add simulation behavior in `control/executor.go`.
5. Grant it only to the minimum agent IDs in `DefaultPolicy`.
6. Require independent evidence where the mutation alone cannot establish the
   outcome.
7. Add proposal generation to the responsible agent.
8. Add a narrow executor interface and real implementation.
9. Add denial, stale-world, capacity/policy, idempotency, and failure tests.
10. Update the security model and project status.

Do not add a generic `exec`, `shell`, arbitrary OCI spec, arbitrary file-write,
or host-command action. A typed action must expose less authority than the
underlying system API.

## Adding an agent

1. Give the agent one domain role and a stable ID.
2. Implement `Descriptor` and `Propose` without mutation side effects.
3. Add only its required actions to kernel-owned grants.
4. Bind every proposal to the supplied world revision and goal ID.
5. Keep proposals bounded and ordered with explicit dependencies.
6. Declare expected evidence.
7. Test malicious, stale, excessive, and unsupported proposals independently
   of the agent's happy path.

A model-backed agent must implement the same interface and receive no more
authority than a deterministic agent. Model output is untrusted proposal data.

## Adding a persistence backend

`control.EventSink` is intentionally small: `Append` and `NextSequence`. A new
backend must preserve append-before-dispatch ordering, atomic sequence
assignment, durable writes, replay validation, and exclusive-writer behavior.

The current backend is SQLite. Anything replacing it must define:

- Transaction boundaries for event append and materialized projections.
- Single-writer ownership. A sidecar lock excludes a competing writer before
  open. A conditional chain-head update also guards every append.
- Recovery after an action is dispatched but completion is absent.
- Backup, restore, and corruption checks.

The chain detects edits and reordering; only an outside anchor detects
wholesale replacement. That witness is `eventlog/anchor.go`, a separate
append-only file recording chain heads outside the store. A replacement backend
must keep the witness outside itself, because an anchor stored inside the thing
it witnesses is replaced along with it.

## Test topology

| Test group | What it protects |
|---|---|
| `control/engine_test.go` | End-to-end control authorization and convergence |
| `eventlog/store_test.go` | Persistence, replay, hash chain, tamper rejection, crash durability |
| `eventlog/backup_test.go` | Archive consistency and read-only verification |
| `eventlog/anchor_test.go` | Outside witness catching truncation and wholesale replacement |
| `node/dispatcher_test.go` | Signature, expiry, target, deduplication |
| `node/acceptance_denial_test.go` | The denial matrix driven over the real protocol |
| `node/file_ledger_test.go` | Durable idempotency replay and corruption handling |
| `node/container_runtime_test.go` | Narrow backend contract and hardened create spec |
| `node/launch_test.go` | A complete start, and its return after a node restart and a reboot |
| `node/cni_linux_test.go` | Plugin chains, kept results, and nothing left by a failed attach |
| `server/apiauth_test.go` | Envelope binding, nonce single-use, and read authentication |
| `server/standby_test.go` | Follower hash re-derivation and the anchored promotion gate |

The Linux adapter is compile-checked because unit-test hosts may not be Linux
and should not mutate a real containerd daemon. Live runtime tests belong on a
disposable node and must use dedicated containerd namespace and paths.
