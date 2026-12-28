# Codebase

Where the code is, which package may import which, how a call runs through it, and what to change for common
extensions. [Development](development.md) covers the toolchain and the checks. [Architecture](architecture.md) explains
the design.

In code, `Agent` and `AgentDescriptor` mean a **planner**: a built-in component that proposes plans. An `Allocation` is
a **replica**.

## Packages

| Package | Responsibility | Imports |
| --- | --- | --- |
| `control` | Goals, world, planners, kernel, engine, evidence, simulation | Standard library only |
| `eventlog` | Hash-chained event log in SQLite, external anchor, backup | `control`, `internal/fsutil`, `modernc.org/sqlite` |
| `server` | Control plane: owns the event log, reconciles goals, serves the operator API | `control`, `eventlog`, `obs`, `internal/secretfile` |
| `node` | Node agent: verifies signed actions and changes the host | `control`, `internal/*`, containerd client, `libcni` |
| `source` | Goals from a Git repository | `control`, `agentic-git/pkg/gitcmd` |
| `reason` | Model-assisted diagnosis | `control` |
| `recovery` | Encrypted, signed archive of a control plane and its restore | `control`, `eventlog`, `internal/fsutil`, `age` |
| `release` | Signed release manifest and the public keys built into each binary | Standard library only |
| `update` | Installs a release on a host and rolls it back | `release`, `internal/fsutil` |
| `obs` | Structured logs and Prometheus metrics | Standard library only |
| `kube` | Converts between goals and Kubernetes objects | `control`, `k8s.io/api`, `k8s.io/apimachinery` |
| `cluster` | Controller between a Kubernetes API server and the operator API | `control`, `kube`, `node`, `server`, `internal/*`, `client-go` |
| `internal/fsutil` | Atomic replace, exclusive create, directory sync | Standard library only |
| `operatorapi` | For programs outside of this repository: signed requests, the read-only view, a client. Standard library only |
| `internal/operator` | Client of the operator API | `server` |
| `internal/secretfile` | Stores sops-encrypted files by digest. It cannot decrypt them | `control`, `internal/fsutil` |

| Directory | Contents |
| --- | --- |
| `cmd/a4s` | CLI, `a4s server` and `a4s node` |
| `cmd/a4s-convert`, `cmd/a4s-kube` | Separate programs for everything that needs Kubernetes libraries |
| `verification` | [Design checks](development.md#design-checks) that span packages |
| `scripts` | Install, release and CI scripts. `links`, `schema`, `replay`, `release` and `emit-policy` are Go programs |
| `init/systemd` | Service units |
| `examples` | Scenarios for `a4s simulate` |

### Dependency rules

| Rule | Reason | Checked by |
| --- | --- | --- |
| `control` uses the standard library only | The kernel stays small enough to review and fuzz | Review |
| `control` never imports `reason` | The control plane works without a model provider | Compiler (import cycle) |
| `a4s` never links `kube`, `cluster` or `k8s.io` | `a4s` runs as root on every node | CI, job `linux cross-build` |
| Runtime and transport types stay in `node` | Executors expose narrow, typed capabilities | Review |
| A file that must survive a crash is written with `internal/fsutil` | A missing sync appears only after a power loss | Review |

## `control`

![The control package uses only the Go standard library. It can check the researcher’s network policy without calling a model.](assets/control-dependencies.svg)

| Area | Files |
| --- | --- |
| Types | `types.go`, `containers.go`, `launch.go`, `gpu.go`, `models.go`, `kubernetes.go` |
| Validation | `validate.go`, `containers_validate.go`, `support.go` (fields rejected as unsupported), `production.go`, `inline.go` (files beside a goal), `secret_file.go` |
| Engine | `engine.go`, `turn.go` (one goal decides at a time), `lease.go`, `standing.go` (reauthorizes each step), `retry.go`, `run_history.go`, `conditions.go` |
| Kernel | `policy.go`, `approval.go`, `workload_policy.go`, `ownership.go`, `generation.go`, `disruption.go`, `clusterbudget.go`, `provenance.go` |
| Execution and evidence | `executor.go` (interfaces and simulation), `admit.go`, `projection.go`, `durable.go`, `probe.go`, `attest.go` |
| Placement and rollout | `agents.go`, `rollout.go`, `canary.go`, `standin.go`, `spread.go`, `identity.go`, `update.go` (image updates), `leaving.go` (removal) |
| Repair | `remediation.go`, `repair.go`, `node_lifecycle.go`, `node_loss.go` |
| Jobs and init steps | `schedule.go`, `job.go`, `initsteps.go` |
| Network and routes | `netpolicy.go`, `directory.go`, `resolve.go`, `shared.go`, `route*.go`, `login.go`, `hsts.go` |
| Controller identity | `keyset.go`, `epoch.go` |
| Storage | `storage_agent.go` |
| Introspection | `plan.go`, `explain.go`, `diagnose.go`, `modelcontext.go` (redaction), `modeldecode.go` (untrusted output) |

| Planner | ID | Proposes | Started by `a4s server` |
| --- | --- | --- | --- |
| `RemediationAgent` | `remediation-agent` | Cordons, restarts and removal of failed replicas | Yes |
| `RolloutAgent` | `rollout-agent` | Removal of replicas that differ from the goal | Yes |
| `PlacementAgent` | `placement-agent` | New replicas | Yes |
| `NetworkAgent` | `network-agent` | Network policy, service names, routes | Yes |
| `CleanupAgent` | `cleanup-agent` | Removal of abandoned replicas from a node that returned | Yes |
| `StorageAgent` | `storage-agent` | Snapshots, backups, restores | No, library only |

## `node`

The only package that executes actions on a host.

![The node reads control actions, saves state with internal/fsutil and reads encrypted files with internal/secretfile. The Linux adapters use containerd and libcni. For GPU workloads, node/gpu.go uses the CDI library to apply vendor settings at container creation.](assets/node-dependencies.svg)

| Area | Files |
| --- | --- |
| Signed actions | `envelope.go`, `dispatcher.go`, `file_ledger.go` (results by idempotency key), `epoch.go` |
| Connection to the server | `enroll.go`, `channel.go`, `x25519.go`, `listen.go`, `remote.go`, `session*.go` |
| Local state and recovery | `desired.go`, `supervisor.go`, `job.go`, `init_journal.go` |
| Containers | `container_runtime.go`, `group.go`, `containerd_linux.go`, `ceiling.go`, `files.go`, `directory.go`, `parts*.go`, `logs.go`, `usage.go` |
| Images and registries | `images.go`, `image_facts.go`, `refetch.go`, `registry.go` |
| GPUs | `gpu.go`, `gpu_memory.go` |
| Network | `network.go`, `cni*.go`, `netns_linux.go`, `firewall.go`, `hosts.go`, `hostfirewall.go`, `dns*.go`, `services*.go`, `forward.go` |
| Language models | `model_gateway.go`, `model_format.go`, `model_json.go`, `model_usage.go` |
| Gateway | `router.go`, `gateway*.go`, `certificates.go` |
| Secrets | `secret.go`, `sops*.go`, `secret_env.go` |
| Volumes | `volume.go`, `snapshot.go`, `backup.go`, `handoff.go` |
| Measurements | `probe.go`, `observe.go` |
| Library only, not enabled by `a4s node` | `database.go`, `postgres.go`, `agent.go`, `provider.go`, `queue.go`, `runtime_api.go` |

`CompositeRuntime` in `router.go` routes each action to the capability that owns it. `ContainerBackend` in
`container_runtime.go` is the narrow interface to containerd, and tests use a fake. Linux adapters are behind build
tags. On other platforms `OpenContainerd` returns an error.

## `server`

![The server uses control to check a model goal, eventlog to record decisions, obs to export metrics and internal/secretfile to find encrypted files.](assets/server-dependencies.svg)

| Area | Files |
| --- | --- |
| Startup, projection, reconciliation | `server.go` |
| Goals | `goals.go`, `leaving.go` (files removed from Git), `images.go` (image updates), `state.go`, `secrets.go` |
| Operator API | `api.go`, `apiauth.go` (signatures, single-use nonces), `apibody.go` |
| Standby | `standby.go`, `head.go` |

## `eventlog`

![The eventlog package encodes action.completed as a control event and persists it in SQLite. It uses internal/fsutil to write the backup manifest.](assets/eventlog-dependencies.svg)

`eventlog.File` implements `control.EventSink`. SQLite runs in WAL mode with `synchronous=FULL`. Opening a log verifies
the whole hash chain. The log is never compacted.

- `store.go` appends and replays, `chain.go` hashes, `backup.go` copies and restores, `epoch.go` identifies the
  controller that a log belongs to.
- `anchor.go` records chain heads in a separate file. The chain detects edits and reordering. Only the anchor detects
  that the whole database was replaced.
- `schema.go` holds `schemaVersion`. A build rejects a log with a higher version.
- Another storage backend must keep these properties: append before dispatch, atomic sequence numbers, durable commits,
  one writer, verification on replay, and an anchor outside the store.

## `source`

![The source package uses agentic-git/pkg/gitcmd to fetch a commit and control.Goal to represent the researcher workload. The server checks the goal separately.](assets/source-dependencies.svg)

A goal from Git passes the same validation as one from the operator API. A repository cannot carry an approval.
`gitcmd` runs `git` without a shell, with its own environment and a timeout. The mirror is bare.

## `recovery`

![The recovery package uses age to encrypt the archive and internal/fsutil to save it. On restore, eventlog verifies the log and control rebuilds the world from events.](assets/recovery-dependencies.svg)

`config.go` defines the contents and recipients, `archive.go` creates archives, `transfer.go` sends and receives them
over SSH, and `restore.go` verifies an archive and starts a new epoch.

## `reason`

![The optional reason package imports control. If a model cannot explain a failed start, control.LogDiagnoser uses the event log. The kernel has no dependency on reason.](assets/reason-dependencies.svg)

`diagnoser.go` calls a model through the `Completer` interface and falls back to `control.LogDiagnoser`.
`anthropic.go` is a client for the Messages API.

## `kube` and `cluster`

- In `kube`, `apps.go`, `pod.go`, `env.go`, `volumes.go` and `network.go` convert objects to goals. `export.go` converts
  goals to objects, and `merge.go` merges changes into the original.
- `kube` reads each field with `take`, which empties it. `leftovers` then rejects every field that no handler read, so a
  forgotten field is an error. `TestEveryFieldIsReadOrRefused` sets every field of every supported kind.
- `cluster` runs in `a4s-kube`. `controller.go` turns objects into goals, `status.go` and `pods.go` write the results
  back. It holds an operator key like any other client and authorizes nothing.
- `a4s convert` starts the program `a4s-convert` through `cmd/a4s/companion.go`.

## Control call path

`a4s simulate` and `a4s server` run the same engine. The simulation uses `MemoryExecutor`, the server sends signed
actions to nodes.

![In the local-agent.json simulation, the network planner proposes apply_policy first. The kernel checks the plan and the memory executor returns policy.applied. The placement plan starts one researcher. A probe confirms readiness at revision 9.](assets/control-call-path.svg)

Each piece of evidence that observes the infrastructure increases the world revision by one. A proposal is valid only
for the revision that it was made from.

## Node call path

![After startup and enrollment, the node verifies the signed start_allocation request for researcher-0. The dispatcher loads the saved allocation and calls Launch. The node records the result for retries and returns evidence of a running container.](assets/node-call-path.svg)

The ledger stores successful actions only. A failed action can be sent again, so every host change must be safe to
repeat. Independently of the server, the supervisor restores the recorded state on its own interval.

## Extension checklists

### Add an action

An action extends what a compromised planner could ask for. Do not add a generic `exec`, a shell, an arbitrary OCI
specification or an arbitrary file write.

1. Define the `ActionKind` and its fields in `control/types.go`.
2. Specify preconditions, idempotency, evidence, timeout and rollback in the [control protocol](control-protocol.md).
3. Add a validator to `actionValidators` in `control/policy.go`, and the kind to `placing`, `allocationScoped` or
   `volumeScoped` where it applies.
4. Grant it in `DefaultPolicy` to the one planner that proposes it.
5. Claim its target in `LeaseTargets` (`control/lease.go`) if two plans could conflict. Add it to `yields`
   (`control/turn.go`) if it is slow and other goals can go on meanwhile.
6. Add its effect to `simulateAction` and `MemoryExecutor.Execute` in `control/executor.go`.
7. Implement it on the node and route it in `node/router.go` or `node/container_runtime.go`.
8. Set its time limit in `answerLimit` (`node/session.go`). A node can be one minor version behind the server and
   rejects unknown fields, so omit new fields when they are empty.
9. [Add its evidence](#add-evidence).
10. Test rejection, a stale world, exhausted capacity, a repeated action and a failure in the middle.

### Add evidence

1. Define the kind in `control/projection.go` and project it in `projectInto`. The projection must be deterministic and
   idempotent.
2. Allow it in `control/admit.go`: `actionEvidence` for the result of an action, `probeEvidence` for a measurement.
   Everything else is rejected.
3. For a new check, extend `requireEvidenceChecks` (`control/policy.go`) and `verifyChecks` (`control/engine.go`).
4. If an older build cannot replay it, add a migration that raises `schemaVersion` in `eventlog/schema.go`.

### Add a goal field

1. Add the field with a JSON name and a comment for users. The comment becomes the
   [goal reference](goal-reference.md).
2. Validate it in `control/validate.go` or `control/containers_validate.go`.
3. Decide whether a change replaces running replicas. `TestEveryWorkloadChangeIsNoticed` and
   `TestEveryContainerChangeIsNoticed` fail until you do.
4. Decide what it becomes in Kubernetes in `kube/export.go`, and add it to the random goals in `kube/random_test.go`.
5. Run `make generate` and `make replay`. Names, positions and `omitempty` of released fields must never change.

### Add a CLI command

1. Add it to `groups` in `cmd/a4s/commands.go`. Help, completion and `TestEveryCommandExplainsItself` read that table.
   Subcommands also go into `second` in `completion.go`.
2. Implement it as a method on `cli` in its own file. Create flags with `flagSet`, and use the streams of `cli`, never
   `os.Stdout`.
3. Test it with `runCLI`. A command that needs `kube` belongs in `a4s-convert` or `a4s-kube`.

### Add a planner

1. Implement `Descriptor` and `Propose` without side effects. Bind each proposal to the goal ID and world revision that
   it was given.
2. Grant its actions in `DefaultPolicy` (`control/policy.go`).
3. Register it in `cmd/a4s/server.go` and `introspect.go`, and in `scenario.go` if it takes part in simulations.
4. Test stale, excessive and unauthorized proposals. Output of a model is untrusted input.
