# Glossary

## Action

A typed, bounded capability proposed by an agent, authorized by the kernel, and
executed by a trusted adapter. Examples are `pull_image` and
`create_allocation`. An action is not an arbitrary command.

## Agent

One word for two things that never share any rights:

- **The agent that you run:** a program that lets a model decide what it does next. It is a
  workload in a container, and trusted with nothing. [Running agents](agents.md) is about those.
- **A control agent:** a part of a4s that plans, for placement, rollout, networking and so on. It
  observes a bounded context and returns a proposal, and has no credentials to change anything. The
  ones that come with a4s are ordinary code.

## Agentic control plane

The control agents together: planners for each domain, while deterministic policy and typed
executors keep the authority.

## Allocation

One placed replica of a workload on a node. In the current runtime, it maps to
one containerd container, or to several that share an address and volumes. Its
id is that of a slot; see [copy](#copy).

## Approval

A separately authenticated operator decision granting a specific risk scope to
a goal. It cannot be asserted by an agent or embedded as trusted goal state.

## Capability grant

Kernel-owned permission allowing one authenticated agent ID to propose one
action kind. A grant permits proposal, not direct execution.

## Compensation

A bounded action sequence that returns the system to a safe state after partial
failure. Rollback to a known-good image is implemented as an operator-approved
compensation; a general per-action compensation vocabulary is not.

## Control kernel

The small deterministic trusted core that authenticates agent identity, checks
grants and policy, rejects stale state, simulates complete proposals, and
authorizes action issuance.

## Copy

What is in the slot of an allocation now. Each has a `uid` of its own, while the
allocation id passes on to the copy that replaces it.

## Data plane

The mechanisms that perform work: containerd, runc, CNI, nftables, volumes,
gateways, and probes. a4s intends to orchestrate these tools, not replace them.

## Dispatch result

The node's successful response containing the envelope digest and action
evidence. It is stored under the action's idempotency key.

## Epoch

Which controller writes a history. A restored backup and a promoted standby begin the next one,
and a node that has served it refuses the one before.

## Evidence

Structured observations produced by an executor or independent probe. Evidence
is used to decide whether an action or goal succeeded. Agent reasoning is not
evidence.

## Generation

The version of a goal, counted by the server. Every change of the document is a
new one. An approval is for one generation.

The generation of a job run is something else: the scheduled time of the first job of its chain,
which every copy finds in `A4S_JOB_GENERATION`.

## Goal

A structured desired outcome containing workload intent, optional route,
constraints, and a human-readable objective.

## Idempotency key

A stable identity for one semantic action. Repeating the same key and envelope
returns the prior result; using the key for different content is rejected.

## Lease

Exclusive, time-bounded ownership of a mutation target. The kernel acquires a
lease before the first mutation and releases it on every exit path, and the node
refuses an envelope whose target is held under a different lease. Leases expire
so an abandoned holder cannot block a target indefinitely.

## Materialized world

The current state projection built from observations, approvals, and accepted
events. The simulation receives it directly; the server rebuilds it from durable
history on every start.

## Node

A Linux host running the a4s node executor and data-plane tools. The node
reports facts and executes signed actions but does not make cluster-wide
decisions.

## Observation

An immutable, sourced, time-bounded fact such as node capacity, container state,
probe result, or image presence. Nodes report observations as evidence over the
enrolled transport, signed with the reporting node's identity key and verified
against the enrolled identity before they advance the world.

## Policy

Deterministic constraints outside agent reasoning. Policy covers capabilities,
capacity, image identity, privilege, exposure, approval, volume ownership,
secret references, and network intent.

## Proposal

An agent's revision-bound ordered plan containing reasoning, actions,
dependencies, and expected evidence.

## Readiness

Independent evidence that an application can perform its intended service.
Starting a process establishes running state but not readiness.

## Recipe

A planned package that compiles higher-level service intent into native a4s
goals. It is not implemented and is not a Helm compatibility layer.

## Reconciliation

Repeatedly observing the world, proposing bounded changes, authorizing,
executing, and verifying until the goal is achieved or safely blocked.

## Revision

A monotonically changing world version. Proposals are valid only against the
exact revision they observed.

## Stream harness

The `a4s node` stdin/stdout JSON interface, used to exercise signed dispatch
against the runtime adapter in isolation. Normal operation uses the enrolled
network transport instead.

## World

The revisioned snapshot of nodes, allocations, routes, and approvals supplied
to control agents and the kernel.
