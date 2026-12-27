# Agent workloads: budgets, tools and queues

> **Not switched on yet.** The kernel, the node library and their tests have everything on this
> page. The programs `a4s server` and `a4s node` do not use it, so a goal with a `runtime` can be simulated and
> not run. [Running agents](agents.md) is about what works today, and the
> [roadmap](roadmap.md#1-agents-that-cannot-overspend) about the way from here to there.

This is the design for workloads whose cost is tokens: who counts them, what happens
at the ceiling, which tools an agent may use, and how it gets its tasks. It
defines the second meaning of "agent" in a4s and the rules that bound it. Read
[the architecture](architecture.md) first: it describes control agents, which are a
different thing entirely.

## Two kinds of agent, one word

a4s uses "agent" for two objects with different hierarchies, purposes, and
authority. They never share an authority path.

| | Control agent | Agent workload |
|---|---|---|
| What it is | A registered decision-maker in the control plane | Scheduled cargo, like any other workload |
| What it holds | `ActionKind` capability grants | `ToolGrant` tool envelope |
| What it does | Proposes typed infrastructure plans | Performs work outside a4s |
| Who executes it | Never executes; the kernel does | Runs in a container on a node |
| Where it is declared | `AgentDescriptor`, policy grants | `WorkloadSpec.Runtime` |
| Can it mutate infrastructure | No, and it cannot be granted the ability | No, and it has no vocabulary for it |

The separation is deliberate and structural. A control agent's grants are
`ActionKind` values the kernel knows how to execute. An agent workload's grants
are `ToolGrant` values that mean nothing to the kernel. Sharing one vocabulary
would make it possible to grant a workload an infrastructure mutation, which is
the authority path that must not exist.

An agent workload never proposes anything. It is not registered, not consulted
during an evaluation session, and has no seat in the coordinator.

## Why a workload kind and not a new primitive

The `Engine` field set the precedent. A database is meaningfully unlike a
generic container: its files are inconsistent when copied hot, it is ready only
when it accepts connections, and it needs domain actions rather than generic
ones. That did not become a new top-level object. It became one declarative
field, and the kernel keys its behavior off it.

An agent is unlike a generic container along analogous axes:

- Its cost is tokens, not cpu-seconds.
- It is ready only when it can reach a provider with budget remaining.
- It has domain actions: grant an envelope, drain a task.
- Its blast radius is not node-local, because a granted tool acts on the world.

So `Runtime` mirrors `Engine`. It is structured rather than a bare string
because an engine's behavior is implied by its name, while an agent's budget
ceiling, tool grants, and provider are per-workload policy inputs the kernel has
to enforce.

A workload may declare `Engine` or `Runtime`, never both. One container cannot
be both a database and an agent without leaving the kernel holding two
contradictory sets of rules for backing it up and probing it.

## Kubernetes capability map

The light-version claim is about cutting capabilities, not just packaging. What
carries over, and in what shape:

| Kubernetes | a4s agent workload |
|---|---|
| Pod | Allocation running an agent runtime container |
| Container image | Pinned image digest plus pinned `runtime.model` |
| Resource limits | `Resources` for cpu/memory, `Budget` for tokens/cost/wall-clock/tool-calls |
| Liveness/readiness probe | `ProbeAgent`: provider reachable and budget remaining |
| Deployment replicas | `Replicas`, but retirement drains first |
| HorizontalPodAutoscaler | `Queue.Depth` scaling, capped by `Queue.MaxWorkers` |
| Service/DNS | Optional; an agent may declare no port at all |
| PVC | Existing volume machinery, unchanged |
| Secret | Existing broker and tmpfs mounts, unchanged |
| NetworkPolicy | `ToolGrant` scopes; the envelope is the real boundary |
| Node | Host with capacity *and* provider egress |
| Scheduler | Kernel feasibility on capacity, provider, budget; agent ranks |

Deliberately not carried over: interchangeable replicas. An agent instance
accumulates task context, so it is closer to a StatefulSet member than a
Deployment replica. That is what drain exists for.

## The Runtime block

```json
"runtime": {
  "name": "a4s.agent/v1",
  "provider": "anthropic",
  "model": "claude-opus-5",
  "queue": "intake",
  "budget": {
    "tokens": 200000,
    "cost_millis": 4000,
    "wall_seconds": 900,
    "tool_calls": 60
  },
  "tools": [
    {"name": "repo.read", "scope": "github.com/arcbjorn/a4s"}
  ]
}
```

Every budget ceiling must be present and positive. A zero ceiling is rejected
rather than treated as unlimited: unlimited is a decision an operator should
have to write down, and the common case of a forgotten field must not be the
case that grants infinite spend.

The model is pinned for the same reason the image digest is. A provider that
repoints an alias would otherwise change the workload's behavior with no goal
change and no audit trail.

Every tool must declare a scope. An unscoped tool is granted whatever its
credential allows, which makes the declared envelope a description of nothing.

## Budget as a resource dimension

`Budget` is separate from `Resources` because a cpu limit bounds how fast an
agent burns money, not how much. An agent blocked on a provider call is idle by
cgroup accounting and expensive in every way that matters.

Nodes carry `BudgetCapacity` and `BudgetUsed`. Placement commits budget the same
way it commits memory, so one node's agents cannot consume a cluster's spend
before any other node schedules one.

`Spent` comes only from `agent.spent` evidence produced by the node runtime.
Spend never decreases: a lower reading is treated as stale and ignored, because
accepting it would let an exhausted agent look affordable again and be restarted
into the same ceiling.

An exhausted agent is not a failed agent. It stopped because it hit a declared
ceiling. It stops being ready, stops counting toward goal satisfaction, and is
treated as drifted so it can be retired and replaced.

## Tool grants and the plan-checking invariant

Invariant 4 says the whole plan is checked before its first action. An agent
workload's internal plan is discovered as it runs, which appears to conflict.

It does not. The kernel checks the agent's **grant envelope** up front, not its
reasoning. `grant_tools` installs the envelope while the allocation is still in
`created` phase, and the kernel refuses to grant tools to a running allocation.
The agent then operates inside a pre-approved box it cannot widen at runtime.

Every granted tool must be one the goal declared, compared exactly including
scope and the mutating flag. A grant matched by name alone would let a read-only
declaration be installed as a mutating capability.

Any envelope containing a mutating tool requires a separately authenticated
`agent-mutating-tools` approval. A mutating tool changes state outside a4s,
where no compensation and no event log reaches.

On the node, envelopes are stored strictly per allocation. A runtime asks the
node what it may call rather than deciding for itself, and there is no path from
one allocation's query to another's grants. Deleting an allocation releases its
envelope, so a later allocation reusing the identifier inherits nothing.

## Context isolation

The requirement is that hundreds of agents never leak context into each other,
with the robustness of an OCI container. These operate at different layers and
do not conflict.

The container provides lifecycle, resource limits, digest-pinned images, the
no-new-privileges and empty-capabilities baseline, and a per-allocation network
namespace. That is unchanged from any other workload.

Context leakage is not something a container boundary prevents. It happens
through shared state in a runtime: a provider client with a cached conversation,
a shared scratch directory, one credential serving every instance. So isolation
is enforced above the container:

- Each instance gets its own credential mount from the existing secret broker.
  No shared provider client, no shared key.
- Each instance gets its own workspace directory under the agent capability's
  root. Nothing is shared between them.
- Tool grants are per instance. One agent cannot call a tool that reads
  another's workspace, because the grant does not exist.

This is also why the node does not run the model loop itself. A native runtime
managing hundreds of agents in one process would hold every context in one
address space, which is precisely the leak the design has to prevent. The
container path is both more robust and better isolated.

## Where the ceiling is actually enforced

The kernel authorizes a budget, but it cannot enforce one. A round trip through
evidence, projection, and a new proposal takes longer than an agent needs to
spend everything it has left. So the ceiling is enforced on the node, and the
control plane learns about it afterwards.

The node holds a meter per allocation, reserved from the authorized
`create_allocation` action rather than from anything the runtime reports. An
agent cannot raise its own limit by claiming a larger one.

Three enforcement points:

- `Agents.Spend` accumulates reported consumption and returns whether the
  instance may continue. Deltas are clamped at zero, because a runtime reporting
  negative usage would otherwise claw back spend it already declared.
- `Agents.AuthorizeToolCall` is the gate a runtime passes before invoking a
  tool. It refuses calls outside the envelope, refuses everything once the
  instance is exhausted, and charges the tool-call budget on success. That last
  part is what stops an agent thrashing between two granted tools while staying
  cheap on every other dimension.
- The supervisor reports the running total as `agent.spent` on each reconcile,
  and refuses to restart an exhausted agent. An agent that spent its ceiling did
  not crash, it finished; restarting it would burn a fresh ceiling to reach the
  same state.

### Provider reachability is measured, not configured

An agent cannot work without a path to its provider, so reachability is a hard
placement constraint. It is also the most perishable node fact in the system: a
route, a credential, or a provider outage removes it between one placement and
the next, and unlike a pulled image it does not stay true once observed.

So `Node.Providers` holds a measurement rather than a flag. Each entry carries
what was found, when, and when it stops being trustworthy, and `Node.CanReach`
is the only correct way to read it. Three cases collapse to "not reachable":
measured as unreachable, never measured at all, and measured too long ago. The
scheduler requires positive current evidence, not an absence of bad news.

The node's `ProviderMonitor` measures egress on a timer and caches the result,
because the scheduler asks on every placement while the answer changes far more
slowly. It fails closed: a timeout, a refused connection, and a 5xx all produce
unreachable. A 401 does not — the question is whether this node has a working
path, and treating an auth failure as a network failure would misreport a
credential problem.

Readiness reads the cache rather than dialling, since a probe must not block on
a third party's response time. An expired entry reads as unreachable rather than
triggering a synchronous check.

The projection refuses an observation older than the one it holds. A stale
success overwriting a fresh failure is the direction that places agents onto a
node which has already lost its egress.

### Fits and Exhausts are different questions

`Budget.Fits` is inclusive and answers the reservation question: may a node
commit this much. A reservation exactly equal to remaining capacity is fine.

`Budget.Exhausts` answers the spending question and is deliberately not the
negation of `Fits`. An instance that consumed exactly its ceiling has nothing
left: a budget of five tool calls permits five and refuses the sixth. It is also
per dimension, since spending all of any one ceiling stops progress.

Using `!Fits` for consumption would grant one extra unit on every dimension to
every agent.

## The runtime contract

`a4s.agent/v1` is what an agent image implements. The node serves it on a Unix
socket; the image calls it. Everything an agent may do passes through this
surface.

It is a Unix socket rather than a port because an agent's authority is
per-instance. A TCP listener would be reachable by every workload on the node
and possibly off it, turning a per-instance credential into a cluster-wide
attack surface.

### Identity is issued, never asserted

Every budget ceiling and tool envelope is keyed by allocation. If a runtime
named its own allocation, any instance could spend another's budget or borrow
its capabilities by claiming to be it — which would make every gate in this
document decorative.

So the node mints a token when the allocation is created, and the request
handler resolves token to allocation before any handler runs. **No endpoint
accepts an allocation id.** There is no field to abuse, and unknown fields are
refused outright so a runtime built against a different contract fails loudly
rather than having its intent silently dropped.

The token is written owner-readable to a per-allocation file, treated like
secret material. It is deliberately not an environment variable, which would put
a live credential into process listings and crash dumps. Re-issuing on restart
invalidates the previous token, and deleting an allocation revokes it.

### Endpoints

| Endpoint | Purpose |
|---|---|
| `GET /v1/identity` | Who am I, what queue, what tools, what have I spent |
| `POST /v1/task/claim` | Take the next task, if permitted one |
| `POST /v1/task/ack` | Complete a task |
| `POST /v1/task/requeue` | Return work this instance cannot finish |
| `POST /v1/spend` | Report consumption; the reply says whether to continue |
| `POST /v1/tool/authorize` | Ask permission before invoking a tool |

The queue an instance pulls from is resolved by the node from what the control
plane authorized, never named in the request. An agent naming its own queue
could drain another workload's backlog.

### The loop an image runs

![A triage worker claims a stalled rollout from intake, requests permission for each read, reports spend and acknowledges or requeues the task. Its budget permits up to 60 tool calls.](assets/agent-task-loop.svg)

Draining and exhaustion come back as an empty claim with a reason rather than an
error, because they are ordinary lifecycle states: the agent should stop asking,
not retry.

A well-behaved runtime honors `continue: false` from a spend report. The node
does not depend on that — the tool gate refuses an exhausted instance regardless,
which is what makes the ceiling a property rather than a convention.

## Drain before stop

An agent instance holds task context that a stateless replica does not. Stopping
it mid-task destroys work that has already been paid for in tokens, rather than
merely shifting load to a sibling.

Retirement therefore borrows the volume-handoff shape: an evidenced step before
the destructive one.

![A rollout requests drain_allocation. While the issue is held the node reports agent.draining. After acknowledgment or requeue the slot is empty and the node reports allocation.drained. The worker can now stop and be deleted.](assets/agent-drain.svg)

The kernel refuses to stop an agent that holds a task unless it has been drained
and observed holding nothing. The node reports `agent.draining` while a task is
still held and `allocation.drained` only once the task slot is empty, so a drain
that never completes stalls the rollout instead of silently discarding work.

An exhausted agent is exempt. It cannot make progress on its task, so waiting
for it to finish would wait forever.

A draining instance stops counting toward goal satisfaction immediately. It is
on its way out and must not make a goal look satisfied.

## Work queues

A queue exists so agent replicas can be sized by observed demand rather than a
fixed count. It is an explicit object for the same reason a volume is: the thing
that determines how many workers are needed must be nameable independently of
the workers.

`Queue.Depth` comes from `queue.observed` evidence, never from an agent's report
of its own backlog. Depth older than 60 seconds does not drive scaling: queue
depth is the most perishable fact in the world view, because the workers are
consuming it as it is read.

`MaxWorkers` is mandatory and at least one. Demand-driven scaling without a
ceiling is how a queue spike becomes a spend incident. The goal's replica count
is the floor; `MaxWorkers` is the ceiling. The kernel recomputes that bound
itself in `authorizedReplicas` rather than trusting the placement agent's
arithmetic.

Demand counts waiting tasks and held tasks from the same observation. A
worker started since that measurement does not add another task to demand.
Ready workers within the ceiling can satisfy the goal after demand falls.

A queue serves exactly one workload, so a scaling decision has an unambiguous
subject and one workload's demand cannot scale another's replicas.

### Delivery is the node's job

The control plane observes depth and never sees a task's contents. Delivery
lives on the node, durably, for the same reason desired state does: an agent
that claimed work before a restart must not silently lose it, and enqueued work
must not disappear because a process exited.

Claims are leased rather than permanent. An instance that dies holding a task
would otherwise strand it forever, and the control plane cannot redeliver work
whose contents it never sees. The lease is deliberately longer than a typical
task, because reclaiming from an instance that is merely slow produces duplicate
execution — for an agent that means paying twice and possibly acting twice. The
wall-clock budget is the real bound on task length; the lease is the backstop
for a node that died.

A node out of contact for five minutes has its instances replaced on other nodes,
and the originals may still be running with their own budgets and tools. Abandoned
copies count toward the cluster spend ceiling. Set `workload.node_loss` to `wait`
for an agent that must never act twice at once; it then stays down until its node
returns.

Redelivery is bounded by an attempt count. Work that fails every instance it
touches would otherwise burn budget indefinitely. A task that exhausts its
attempts stops being delivered, stops counting toward depth so it cannot inflate
scaling, and is reported as stalled — a queue that silently stops draining is
worse than one that says so.

`QueueBroker` is the seam between the queue and the agent lifecycle. It enforces
the one rule spanning both: an instance may claim only if it is metered, funded,
not draining, and not already holding a task. That last condition matters
because the node tracks one task slot per instance and a drain waits on it being
empty; a second concurrent claim would make completion unobservable.

The broker serializes the eligibility check, durable claim and slot update
with drains on the same node. A repeated acknowledgment for a previous task
cannot clear a newer task's slot.

Authorization happens before the queue is touched. Claiming first and validating
after would consume an attempt on a task the instance was never eligible for,
which for a task near its limit means losing it to a worker that could not have
run it.

Draining is sticky. An instance that finished its task and then claimed another
would never actually drain, and the rollout waiting on it would stall behind an
agent that keeps finding work.

## Actions, checks, and evidence

New actions:

| Action | Meaning |
|---|---|
| `grant_tools` | Install an agent allocation's tool envelope before it starts |
| `drain_allocation` | Tell an instance to stop accepting work and finish its task |

New checks:

| Check | Satisfied when |
|---|---|
| `agent_ready` | Ready, not draining, not exhausted |
| `allocation_drained` | Draining and holding no task |

New evidence:

| Evidence | Source |
|---|---|
| `agent.tools_granted` | Node, reporting envelope size only |
| `agent.ready` | Agent probe: provider reachable, budget remaining |
| `agent.spent` | Node runtime; monotonic |
| `agent.draining` | Node; instance still holds a task |
| `allocation.drained` | Node; task slot empty |
| `queue.observed` | Queue measurement, with observation time |

Tool-grant evidence reports how many capabilities were installed, not which. The
authoritative envelope is the one the kernel authorized in the action; echoing
names back would invite trusting the node's copy over the kernel's.

## Policy grants

`grant_tools` belongs to the placement agent: installing an envelope is part of
preparing an allocation to run, alongside mounting its secrets.

`drain_allocation` belongs to the rollout agent: draining is how a rollout
retires an instance without destroying the task it holds.

Neither is granted to the storage agent, and no control agent may hold both
creation and destruction authority for agent workloads.

## Try it

```bash
go run ./cmd/a4s validate --file examples/agent-workload.json
go run ./cmd/a4s simulate --file examples/agent-workload.json
```

Expected reconciliation, per replica: `pull_image`, `create_allocation` with
budget reserved, `grant_tools`, `start_allocation`, then independent
`agent.ready` evidence before the verifier accepts the goal.

## What is not built yet

- The wiring. `a4s node` serves no `a4s.agent/v1` socket, measures no providers and
  keeps no queue, although the code for each is there.
- **Spend that is measured.** Consumption is what the runtime reports about itself.
  It can stay silent, and then a ceiling holds only for tool calls that ask first and
  for wall time. Calls to a model have to go through the node for the count to be worth
  something, and then the agent needs no key either.
- An agent image that implements the loop.
- A cluster-wide queue. Delivery is node-local, so two nodes running the same
  agent workload each serve their own tasks. Sharing one backlog needs a broker
  the node can reach, and nothing requires it yet.
- Per-instance credential derivation. Agents use the existing secret broker,
  which is not yet per-allocation-scoped for provider keys.
- Agent-to-agent messaging. Deliberately absent: it would need its own authority
  model, and nothing requires it yet.
