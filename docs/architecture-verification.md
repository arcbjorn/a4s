# Can a4s replace K3s in one small Linux cell?

**Recommendation for `acd6926` on 2026-12-22 — hold migration.** Keep K3s
serving traffic and retain an independent recovery path. Continue on
disposable nodes. The first blocker is a single ordinary service. Its
authorized launch can finish with the requested network and mounts missing
from the container specification. The verifier can then accept evidence
that describes a different outcome from the one requested.

Keep the proposal/kernel split, typed executors, single writer, explicit
stateful recovery and optional model. The immediate work is to make the
accepted goal, running task, service endpoints and evidence describe the
same deployment. Introducing more planners or a replicated control plane
would leave these failures intact.

## Since this review

The text below describes `acd6926` and stays as it was. The first finding,
[assemble the workload before starting it](#1-assemble-the-workload-before-starting-it),
has been repaired since. So has the second,
[one owner and a precise success condition](#2-give-each-workload-one-owner-and-a-precise-success-condition),
the third, [authorization across the dispatch interval](#3-preserve-authorization-across-the-dispatch-interval),
the schedule gap of the fifth, and the fourth. No test was
changed for it. **All 16 checks pass**, and CI runs them. The recommendation to
hold migration has not changed: the checks cover what this review could reproduce,
and the release gates below are still open. Two services on two nodes, with an allowed
and a denied client, were [run by hand](project-status.md#two-machines) since.

| Part of the repair | Where |
| --- | --- |
| `create` reserves, `start` builds from the durable record | `node/container_runtime.go`, `node/desired.go` |
| A start with something missing is refused | `containerSpec` in `node/container_runtime.go` |
| One path for the first start, a crash, a lost container and a reboot | `Launch` and `Resume` in `node/router.go` |
| Namespaces, plugin chains and kept results | `node/netns_linux.go`, `node/cni_linux.go`, `node/cni_check_linux.go` |
| Exited and never started tasks are cleared | `node/containerd_linux.go` |
| One goal per workload, volume and host; accepted goals are copies | `control/ownership.go`, `server/goals.go` |
| Secrets, volumes, mount paths, budget and tools count as drift | `runs` in `control/types.go` |
| Names and rules are computed from every goal | `control/shared.go` |
| A dry run, no firewall and no resolver never count as installed | `control/projection.go`, `node/firewall.go`, `node/router.go` |
| Network policy filters container traffic, before the process starts | `node/firewall.go`, `checkFiltered` in `control/shared.go` |
| What a node installed is asked for again in every session | `ObserveSessions` in `server/server.go` |
| Live reads are judged at the present time | `View` in `server/server.go` |
| Each further action of a plan is authorized again before it is sent | `control/standing.go` |
| A route names the ready copies, and counts once a request was answered | `control/route.go`, `Check` in `node/gateway.go` |
| Tailnet hosts answer the tailnet only | `render` in `node/gateway.go` |
| Routes survive a restart of the node and of Caddy | `Reassert` in `node/router.go` |
| Jobs run when due, once, and end with their exit code | `control/job.go`, `node/job.go` |

The source links in the findings point at current files. Line numbers have
moved since.

## What counts as success

The [originating workload mix](architecture.md#why-build-this-instead-of-another-kubernetes-distribution)
includes 17 Deployments, two StatefulSets, jobs, a CronJob and six claims,
with ingress, policies and GitOps around them. This is the project's
historical baseline. No live inventory was inspected. The test is whether
the operator can retire those dependencies one cell at a time using fewer
objects, maintain service through routine failures and recover from a clean
host. Kubernetes API compatibility, automatic leader election and an LLM
are outside this bar.

A single server with local SQLite is a reasonable starting point.
[K3s also supports that topology](https://docs.k3s.io/architecture). Replacing its
[networking services](https://docs.k3s.io/networking/networking-services)
still requires observable discovery, traffic delivery and isolation. A
correct plan has to result in the right workload serving the right clients.

The review used three questions.

1. **Safety.** Can a denied, stale or conflicting operation change the host?
   Can the same writable data become active on two hosts?
2. **Progress and stability.** With fixed goals, available resources and
   faults that stop, does the cell reach the requested state and stay there?
3. **Truth of success.** Can an operator reproduce the result independently,
   including after an idle interval, restart or lost reply?

The stability criterion draws on [Anvil, OSDI 2024](https://www.usenix.org/conference/osdi24/presentation/sun-xudong).
The mid-pull cordon, idle clock and restart cases follow the intermediate,
stale and missing-state approach in [Sieve](https://www.usenix.org/publications/loginonline/sieve-chaos-testing-kubernetes-controllers).
This review used Go tests and source tracing. It makes no formal proof or
claim of exhaustive fault coverage.

## Evidence and reproduction

On macOS arm64 with Go 1.27.5, the ordinary race suite passed in all nine
tested packages. Module verification, tidy diff, formatting and native vet
passed. Vet, static CLI builds and compilation of node and architecture test
binaries passed for Linux amd64 and arm64 with CGO disabled. The only
non-standard package in the dependency closure of `./control` was itself.
All five examples validated, planned and simulated to `goal.achieved`.
On the minimum Go 1.26.12, the ordinary race suite passed and a separate
race-enabled run reproduced the same 16 acceptance outcomes.

Run from the repository root. The final command is a separate acceptance
suite and exits nonzero on this revision.

```sh
go mod verify
go mod tidy -diff
go vet ./...
go test -race -count=1 ./...
go vet -tags=architecture ./verification
go test -race -tags=architecture -count=10 -v ./verification
```

All ten runs produced the same **3 passes and 13 failures** with no race
reports. Counts include the three changed-intent cases individually and
exclude their parent. The cases target specific requirements. The failure
count cannot estimate overall reliability. Each case asserts the desired
behavior so that a repair can turn the case green. See the [control and server checks](../verification/architecture_test.go)
and [node checks](../verification/runtime_test.go). Test names below omit `Test`.

| Acceptance case | Observed outcome | Result |
| --- | --- | --- |
| GoalSurvivesRestartAndWithdrawal | Reopening SQLite restored the submission and later honored withdrawal | Pass |
| KernelChecksRevisionAndWholePlan | Valid placement accepted, mismatched revision and invalid final dependency denied | Pass |
| StatefulCopyWaitsForLostNode | Eligible stateless abandonment allowed, same action with durable ownership denied | Pass |
| FirstStartIncludesPreparedResources | Empty namespace, zero data and secret mounts, desired endpoint port 0 instead of 8080 | Fail |
| ChangedIntentRequiresFreshEvidence / secret-version | Plan and engine accepted v1 after a v2 request | Fail |
| ChangedIntentRequiresFreshEvidence / volume | Both accepted the change without the new volume | Fail |
| ChangedIntentRequiresFreshEvidence / policy | Both accepted the change without installed policy evidence | Fail |
| CordonDuringPullPreventsNewPlacement | Create and start reached the executor after the operator cordoned the node | Fail |
| ConflictingGoalsHaveOneOwner | Two stable goals for one workload produced replica counts 1, 2, 1, 2 | Fail |
| AcceptedGoalIsSnapshot | Caller edited a nested slice after submit. Live goal became v2, replay stayed v1 | Fail |
| LiveViewsExpireWithoutAnotherEvent | Live plan and directory retained readiness years past expiry | Fail |
| InstalledZoneMatchesBothServices | Last projected zone fingerprint differed from the server's two-service zone | Fail |
| AbsentResolverCannotConfirmPublication | Node without a resolver got credit for installing the zone | Fail |
| FirewallDryRunCannotConfirmEnforcement | Dry-run fingerprint projected as installed | Fail |
| RouteEvidenceRequiresServingEndpoint | Successful admin response produced reachable evidence for a static HTTP 503 | Fail |
| ScheduledJobWaitsUntilDue | A 03:00 UTC job planned a start both at 02:00 and at 03:00, with no prior run | Fail |

The tests use public package interfaces, synthetic credentials and temporary
state. They exercise the real kernel, server or node code indicated by each
case. The first-start test uses signed actions and verified attestations
over an in-process transport, a recording container backend, memory network
and real file-backed resource preparation. The gateway test captures the
actual Caddy JSON and supplies an HTTP 200 admin response. No live request
to a workload, external registry or gateway was made. The standard
[node acceptance rig](../node/acceptance_test.go#L76) also uses runtime,
gateway and network doubles and checks the process through the test
backend. Its passing result is consistent with the missing task resources.

Docker's daemon was unreachable. The Linux nftables check could not run.
There is no current live validation of systemd, containerd/runc, CNI,
nftables packet paths, Caddy/TLS, Tailscale, multi-host failover or storage
restore in this review. Earlier hardware and CI results belong to their
respective revisions.

## Assessment of the ten design invariants

Numbers follow the [architecture contract](architecture.md#non-negotiable-invariants).
“Partial” means a mechanism exists but the stated end-to-end guarantee
requires more evidence or a narrower scope.

| Invariant | Assessment | Boundary |
| --- | --- | --- |
| 1. Agents only propose | Holds for built-ins | Production agents return proposals. No generic shell action. In-process Go agents remain trusted code. |
| 2. Observations come from executors | Partial | Evidence admission checks kind and target. A signature authenticates the reporter even when the reported outcome is too strong. |
| 3. Exact world revision | Partial | Kernel rejects mismatched snapshots. A later cordon can be missed during dispatch. |
| 4. Full plan checked first | Partial | Ordered simulation rejects an invalid suffix. It models projected facts, without proving the backend can realize them or undo each prefix. |
| 5. Typed, idempotent actions | Partial | Durable completed-action replay exists. Effect-before-ledger crashes and aged receipts still need recovery. |
| 6. Hard policy outside the model | Holds at decision time | Grants and approval checks live in code. The optional diagnoser has no action path. Node enforcement can diverge. |
| 7. Bounded disruption | Partial | Action limits, placement checks, rollout floors and outage brakes exist. Conflicting goals can cause repeated disruption over time. |
| 8. Independent verification | Fails | Wrong intent, missing capabilities and HTTP 503 can all look successful. |
| 9. Auditable decisions | Partial | Durable goals, observations and action events survive replay. The full authorized proposal and dispatch inputs are absent from history. |
| 10. Independent bootstrap | Partial | Static binaries build. The supplied units alone leave a fresh server without schedulable inventory. |

## Findings that block the first service

### 1. Assemble the workload before starting it

**Reproduced at the container backend.** The [placement agent](../control/agents.go#L110)
creates the allocation, then [prepares resources](../control/agents.go#L196).
[Create](../node/container_runtime.go#L214) already reads the namespace and
mount callbacks configured by the [node command](../cmd/a4s/node.go#L128).
They return empty results. By start, all three callbacks return the
requested resources, but the [Linux adapter](../node/containerd_linux.go#L143)
has saved the spec and calls `NewTask` on that container. The create action
also omits the port copied into [desired state](../node/dispatcher.go#L341)
and later used by the router. This can leave application writes on the
container filesystem even though the controller believes a volume is attached.
The test did not observe actual data loss.

**Source review.** [CNI](../node/cni_linux.go#L106) constructs a path
without creating the namespace, passes a list to a single plugin, keeps
attachments in memory and omits the prior result on CHECK. The
[CNI specification](https://www.cni.dev/docs/spec/) assigns the runtime
responsibility for preparing the isolation domain, invoking the chain and
retaining the result. A stopped or created task also makes
[Start](../node/containerd_linux.go#L170) return an error. The
[containerd lifecycle](https://github.com/containerd/containerd/blob/main/docs/getting-started.md)
separates durable container metadata from each execution task.

**Repair and acceptance.** Reserve an allocation identity first. Prepare
namespace, network, volume ownership and secret references under that
identity. Persist the final spec and port, then start. Each phase needs
an idempotent resume or safe cleanup path. Refuse an incomplete required
resource. Inspect the running task's namespace and mounts, read a synthetic
secret, write a sentinel, kill the task and restart both daemons. Verify
the same sentinel through the mounted path and connect from another node.
Repeat at each phase boundary, including failed CNI ADD and lost replies.

### 2. Give each workload one owner and a precise success condition

**Reproduced in server and engine tests.** [Submission](../server/goals.go#L40)
keys by goal ID. [Placement](../control/agents.go#L55) keys replicas by
workload name and ordinal. Two IDs can repeatedly undo each other's work.
A shallow copy in [acceptGoal](../server/goals.go#L136) and
[Goals](../server/server.go#L184) also leaves nested data shared with Go
callers. The test changes caller-owned data in process. It makes no claim
about a remote client changing a serialized request.

[goalAchieved](../control/engine.go#L728) relies on matching ready replicas
and an optional route. [Rollout drift](../control/rollout.go#L270) covers
image, resource limits and placement, among other checks. These predicates
miss changes to secret versions, mounts and policy. Once satisfied, the
[engine skips ordinary agents](../control/engine.go#L250). A successful
return can therefore hide work indefinitely. See also the
[allocation match predicate](../control/policy.go#L1294). [Live reads](../server/server.go#L742)
have another discrepancy. They can evaluate expiry using the last
[world timestamp](../control/types.go#L396) while the running engine
advances its clock. This is a read-side defect, independent of probe quality.

**Repair and acceptance.** Store immutable normalized goals with a generation.
Define one owner per workload and host, or reject conflicts with a useful
error. Split required outcomes into task configuration, attached data,
runtime health and shared network state. Record which generation each
measurement covers. Compare actual secret versions and mount identities,
without recording secret bytes. Evaluate live reads with an injected current
time and replay with recorded time. Change one field at a time, wait through
expiry, restart and verify that the desired state remains stable.

### 3. Preserve authorization across the dispatch interval

**Reproduced at the executor.** [Authorize](../control/policy.go#L138)
correctly checks the supplied actor, revision, grants, dependencies and
simulated effects. [Reconcile](../server/server.go#L200) takes a goal and
releases the mutex. The [engine](../control/engine.go#L256) obtains a
proposal and authorizes it against the snapshot supplied to the agent.
[Dispatch](../control/engine.go#L350) checks reachability but does not
re-evaluate placement eligibility between actions. The test records the
cordon during pull, before create or start is sent. Neither operation was
already in flight.

**Source review.** [LeaseTargets](../control/lease.go#L129) selects a
subset of allocation and route actions. It leaves out shared zone, policy
and volume writes. The controller's default five-minute lease, the node's
[in-memory lease](../node/dispatcher.go#L246) ending with the envelope
(normally 60 seconds) and [bulk request limit](../node/session.go#L19)
of 35 minutes have different lifetimes. They cannot establish durable
ownership by themselves.

**Repair and acceptance.** Register actor identity outside proposal input,
give planners isolated snapshots and bind the authorized plan to the goal
generation and affected resources. Track the expected changes from its own
evidence. Before dispatching each remaining action, stop and replan on a
conflicting change, expired approval or lost ownership. A simple comparison
with the first revision would invalidate a plan on its own first success.
Test cordon, withdrawal, approval revocation, lease expiry and normal
multi-action progress. Avoid holding a global lock through host I/O.

### 4. Make network success observable from the client

**Reproduced in projection and gateway rendering.** The [network agent](../control/agents.go#L393)
builds node-wide replacements from a single goal. The second service changes
the zone fingerprint away from the authoritative two-service directory.
Policy also replaces a whole table. A [missing resolver](../node/router.go#L148)
can return a successful fingerprint, and a [firewall dry run](../node/firewall.go#L66)
can populate the same projected field as installation. The
[router](../node/router.go#L39) treats accepting the snapshot as
`route.reachable`, even when the [rendered handler](../node/gateway.go#L131)
returns 503. The [engine check](../control/engine.go#L640) tests route
presence. [Caddy's load endpoint](https://caddyserver.com/docs/api)
replaces configuration. Its response does not measure application health.

**Source review.** Four more checks are necessary before publishing.

- The [endpoint callback](../cmd/a4s/node.go#L200) reads desired running
  state and attachments. It does not consume measured readiness or canary
  weights. Routes live in a process-local map. A later load after restart
  can omit other routes. There is no explicit route removal action.
- Public and tailnet hosts share a `:443` listener. The exposure choice
  influences certificate handling. The renderer does not establish a
  tailnet-only bind or source filter. Actual access depends on the network
  and firewall. No public exposure was observed in this review.
- [Remote resolution](../control/resolve.go#L101) can change the port to
  the gateway port. The [DNS responder](../node/dns.go#L176) emits A
  records. [An A record](https://www.rfc-editor.org/rfc/rfc1035.html#section-3.4.1)
  carries an address. Clients need a consistent port and routing contract,
  or explicit support for discovery such as [SRV](https://www.rfc-editor.org/rfc/rfc2782.html).
- [Policy generation](../control/netpolicy.go#L200) defaults host input
  and output to drop. [Netfilter](https://netfilter.org/projects/nftables/manpage.html)
  treats forwarded traffic separately. Parsing a ruleset leaves both host
  access and actual workload isolation unproven.

**Repair and acceptance.** Reconcile a complete, kernel-validated snapshot
per node across all active goals. Rebuild on restart, endpoint expiry and
removal. Specify what persists on withdrawal separately from explicit
teardown. Distinguish rendered, installed and independently tested states.
Use [fresh readiness for traffic selection](https://kubernetes.io/docs/concepts/workloads/pods/probes/).
Exercise two services from two nodes, an allowed and denied client, an
unhealthy replica, a failed reload and a real TLS request with host and
certificate checks. Measure the actual version split during canary and
verify the controller connection survives enforcement.

## Remaining architecture and recovery boundaries

### 5. Separate available actions from working control loops

**Source review.** Of [31 action kinds](../control/types.go#L772),
`probe_readiness` is a measurement with its own path. The other 30 have
[default grants](../control/policy.go#L49) and [evidence rules](../control/admit.go#L50).
Tracing action construction in the [five registered agents](../cmd/a4s/server.go#L150)
finds 19 distinct kinds. This counts proposal construction only. It does
not imply all 19 work over a node session.

| Path | What runs | Missing link |
| --- | --- | --- |
| [Placement and network](../control/agents.go) | Pull, create, prepare, start, tools, route, policy and zone | Reliable activation and proof of actual serving state |
| [Rollout](../control/rollout.go), [repair](../control/remediation.go) and [cleanup](../control/node_loss.go) | Drain, stop, delete, cordon, uncordon, abandon, reclaim and remove abandoned copies | No proposed volume detach for retirement. Persistent unready tasks can stall replacement. |
| [Storage](../control/storage_agent.go) | Library can propose stale backup verification and has a separate database backup helper | Agent absent from server roster. No routine snapshot, backup, verify, quiesce, transfer, adopt, restore, prune, database backup or image collection loop. |
| [Database and agent workload capabilities](../node/router.go#L104) | Library managers, budgets, queues, runtime API and specialized observers | [Node startup](../cmd/a4s/node.go#L277) leaves these fields unset. [Specialized probes](../node/probe.go#L36) refuse missing managers. |
| [Optional reasoning](../reason/diagnoser.go) | Bounded explanation with deterministic fallback | Keep diagnosis outside the mutation path and keep provider failure independent of core reconciliation. |

The five examples are useful protocol checks. The [simulator](../cmd/a4s/scenario.go#L41)
uses two agents and an in-memory executor. It cannot certify the roster or
the Linux adapters. Report capabilities during enrollment and require the
ones a goal actually needs before scheduling. Refuse unsupported workloads
early with a concrete reason.

**Reproduced schedule gap.** [Schedule validation](../control/validate.go#L427)
and [Due](../control/schedule.go#L247) exist. The production placement loop
does not call Due. The example records running and readiness followed by
achievement, with no successful exit. A [completed job has a different
outcome from a running service](https://kubernetes.io/docs/concepts/architecture/controller/).
Use a durable run key derived from goal generation and intended UTC slot,
track attempts, deadline, concurrency and exit evidence, and test through
controller downtime. Document duplicate delivery and require idempotent
job effects as in the [CronJob limitations](https://kubernetes.io/docs/concepts/workloads/controllers/cron-jobs/).

### 6. Recover the effect of an action across a crash

**Source review.** [Dispatch](../node/dispatcher.go#L129) detects reuse
with different work and returns completed results. The runtime can change
the host before desired state and the ledger are both durable. A retry of
a completed action can also return an old attestation beyond the
[default five-minute age](../node/remote.go#L22). The node can remember a
success that the controller can no longer accept as fresh. The current
[key](../node/remote.go#L113) is proposal ID plus action ID. A new
revision can produce a different key for an unfinished effect.

For each mutation, document the durable operation identity, precondition,
detectable effect and recovery procedure. Journal intent before the
external operation. On restart inspect the effect, finish or safely block,
then issue a new observation separately from the original receipt.
[Safe retry semantics](https://aws.amazon.com/builders-library/making-retries-safe-with-idempotent-APIs/)
depend on matching the caller's intent. A local transaction cannot also
commit containerd, a filesystem copy and a gateway reload.

[History](../control/types.go#L972) stores the submitted document, proposal
IDs and reasoning, dispatch metadata and resulting evidence. It lacks
the complete proposed actions and checks. Retain a canonical, secret-free
plan and associated policy version, generation, lease and operation IDs
to reconstruct exactly what was approved and which effects need inspection.

### 7. Protect ownership during loss and restore

**Positive kernel test and source review.** Keep the [node-loss decision](decisions/0006-replace-stateless-work-of-a-lost-node.md).
A disconnected node may still run. The kernel checks elapsed loss, cordon,
readiness, outage size, replacement capacity and durable ownership. The
positive test covers the stateless/durable distinction. Overlap remains
possible for stateless work. Use `node_loss: "wait"` for non-repeatable
effects. [Nomad's disconnect policy](https://developer.hashicorp.com/nomad/docs/job-specification/disconnect)
likewise separates replacement and reconciliation. The a4s outage brake
uses its inventory. Kubernetes evaluates [zone health](https://kubernetes.io/docs/concepts/architecture/nodes/)
and cluster size, so similar percentages have different meanings.

Local generation checks, checksums and approved handoff are valuable.
A true recovery drill must also prove the old writer cannot resume after
a partition, a concern illustrated by [StatefulSet force deletion](https://kubernetes.io/docs/tasks/run-application/force-delete-stateful-set-pod/).
Test failure during copied-tree persistence, staged restore and owner
transfer. Verify a fresh independent restore, reject corrupt backups and
reconnect the old node before reporting success. For PostgreSQL require
engine-consistent backup and a restored query against expected data.
[PostgreSQL documents the constraints on copying live files](https://www.postgresql.org/docs/current/backup-file.html).

### 8. Bootstrap, authenticate and operate the cell

**Fresh CLI and source review.** With a new event log and no `--file`,
`a4s server --event-log <new-log> --status` reported zero nodes.
The [server unit](../init/systemd/a4s-server.service)
has the same inventory default. [Startup](../cmd/a4s/server.go#L97)
loads the base from a scenario. Enrollment keys establish identity.
[ObserveNodes](../server/server.go#L549) only updates existing entries
and [validation](../control/validate.go#L94) requires a node. Provide an
explicit trusted inventory bootstrap and test it separately from goal
submission. A scenario also imports a world and can submit its goal.
The [node unit](../init/systemd/a4s-node.service) leaves DNS, Caddy and
nftables disabled. The units are templates for a disposable environment.

- **Identity.** [Enrollment](../node/enroll.go) proves node identity. A
  trusted controller key name alone gives no proof of possession in that
  exchange. Signed actions and authenticated requests cover specific
  messages. The [operator request verifier](../server/apiauth.go#L169)
  checks method, path and payload, with a process-local nonce ledger.
  [Standby](../server/standby.go) validates the received chain,
  but responses lack server signatures. Require authenticated transport
  for both directions and test wrong peers and rotation. See [TLS server
  authentication](https://www.rfc-editor.org/rfc/rfc8446.html#section-1)
  and [signed message coverage](https://www.rfc-editor.org/rfc/rfc9421.html#section-7.2.1).
  These are design references. a4s uses its own envelopes.
- **Authority.** [Public route grants](../control/policy.go#L1141) match
  goal ID and scope. The recorded revision is advisory. Decide explicitly
  whether a change of host or workload should require a new grant. For
  migration, bind sensitive decisions to the concrete subject being approved.
- **Recovery.** Keep [one writer](decisions/0005-single-server-event-log-first.md)
  and local [SQLite WAL](https://sqlite.org/wal.html). Writer locking and
  an external chain witness help detect divergence. They cannot fence two
  machines by themselves. Stop and isolate the former primary before
  promotion. Restore the log, independently trusted head, inventory, keys
  and node data from separate media. Record recovery time and lost work.
- **Git.** [Sync](../source/git.go#L81) submits documents at a changed
  ref. Removal does not withdraw a goal, a retained file can reassert a
  withdrawn goal, and a ref can move backward. Define ownership, rollback
  and deletion policy explicitly using [versioned desired state](https://opengitops.dev/).
  Keep stopping reconciliation distinct from destroying resources.
- **Availability and operations.** [The loop](../cmd/a4s/server.go#L466)
  drives goals serially. A stalled pull can delay unrelated readiness
  refreshes. [Supervision](../cmd/a4s/node.go#L379) logs local actions.
  Reconcile them back into durable history after reconnect. Track age
  of outstanding work, measurements and verified backups alongside
  existing counters. Test a stalled node while another serves traffic.
  Separate bounded observation work from bulk mutations after ownership
  checks are in place.

## Release gates in dependency order

| Gate | Required demonstration before advancing |
| --- | --- |
| 1. One service on one disposable Linux host | Bootstrap with explicit inventory and trusted identities. Demonstrate the final namespace, mounts, port, HTTP response and task recovery across process restarts. |
| 2. Truthful convergence | All 16 checks pass. Mutate one field, revoke authorization during a pull, lose a reply beyond the freshness window and recover without duplicated effects or false success. Move repaired checks into normal CI. |
| 3. Two nodes and two services | Verify discovery, TLS, allowed and denied packet paths, actual canary traffic, explicit route removal, partition and return. Confirm continued service with the model and controller offline. |
| 4. Reversible stateless pilot | Use an alternate endpoint. Rehearse Git rollback, server restore, old-primary isolation and return to K3s. Measure outages and recovery against operator requirements. |
| 5. Additional workload classes | Enable schedules, agent runtimes and storage independently after execution-specific tests. Require fenced restore and application-level validation before moving any writable data. |
| 6. Cell retirement | Rebuild a blank node, restore every required service class, recheck private and public access and demonstrate recovery without a working scheduler or K3s. |

The [security requirements](security.md#required-before-production) remain
in force. The opt-in checks cover a reproducible minimum. A migration also
requires live service and recovery evidence.
