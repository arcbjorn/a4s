# Agent budgets, tool grants and queues

> **Status: design, not enabled.** The kernel and the node library implement and test everything on this page, but `a4s
> server` and `a4s node` do not use it. A goal with a `runtime` can be simulated, not run. For what works today, see
> [Run agents](agents.md). The [roadmap](roadmap.md#1-enforced-agent-budgets) lists the remaining work.

The `runtime` field declares a workload whose cost is tokens. It adds a budget, a list of permitted tools, and a task
queue to the CPU, memory and network limits that every workload has.

## Goal fields

```json
"runtime": {
  "name": "a4s.agent/v1",
  "provider": "anthropic",
  "model": "claude-opus-5",
  "queue": "intake",
  "budget": {"tokens": 200000, "cost_millis": 4000, "wall_seconds": 900, "tool_calls": 60},
  "tools": [{"name": "repo.read", "scope": "github.com/example/shop"}]
}
```

| Rule | Reason |
| --- | --- |
| Every budget dimension must be positive | A missing value must not mean "unlimited" |
| The model version is pinned | A changed alias would change the workload without a change of the goal |
| Every tool has a scope | Without one, the credential alone would define the permission |
| `mutating` tools require the `agent-mutating-tools` approval | Their effects are outside of a4s and cannot be rolled back |
| `runtime` and `engine` are mutually exclusive | A workload is either an agent or a database |

## Budgets

- Nodes declare a `budget_capacity`. Placement reserves the budget of each replica there, like memory.
- The node agent meters each replica. It denies tool calls and restarts once any dimension is used up.
- An exhausted replica is not failed. It is no longer ready and is replaced.
- Consumption never decreases. Negative or older reports are ignored.

**Open issue:** the replica reports its own consumption. An agent that reports nothing is limited only by tool calls and
wall time. [ADR 0010](decisions/0010-models-through-the-node.md) proposes a gateway that measures consumption instead.

## Tool grants

The kernel authorizes the complete list of tools before the replica starts. The list cannot change while it runs. The
node agent stores it per replica and removes it with the replica.

## Runtime API

The node agent serves `a4s.agent/v1` on a Unix socket in the container:

| Endpoint | Purpose |
| --- | --- |
| `GET /v1/identity` | Queue, tools, budget and consumption of the caller |
| `POST /v1/task/claim` | Claim the next task |
| `POST /v1/task/ack` | Complete the task |
| `POST /v1/task/requeue` | Return the task to the queue |
| `POST /v1/spend` | Report consumption. The response states whether to continue |
| `POST /v1/tool/authorize` | Request permission for a tool call |

- The node agent issues a token per replica, in a file that only the owner can read. It identifies the caller, so no
  endpoint accepts an allocation ID.
- Requests with unknown fields are rejected, and request bodies are limited in size.
- An exhausted or draining replica receives an empty claim with a reason, not an error.

![Library design only. A worker claims one issue from intake, requests a read-only tool call, reports spend, then acknowledges or requeues the issue. The server and node do not enforce tool budgets today.](assets/agent-task-loop.svg)

## Queues

- A queue belongs to one workload. Its depth is measured by the node and is valid for 60 seconds.
- The number of replicas follows the depth, between `replicas` in the goal and `max_workers` of the queue.
- Tasks are stored on the node. They survive a restart of the replica and of the node agent.
- A replica holds one task at a time, with a lease. A task returns to the queue when its lease expires.
- A task that fails repeatedly is no longer delivered and is reported as stalled.
- Queues are local to a node.

## Draining

A replica that holds a task is drained before it stops, so that completed work is not lost:

1. The rollout planner proposes `drain_allocation`. The replica receives no new tasks.
2. The node reports `agent.draining` until the task is acknowledged or returned, then `allocation.drained`.
3. The kernel authorizes the stop. An exhausted replica can be stopped without draining.

![Library design only. A drain request prevents new task claims. An agent holding a task returns it or completes it before the node reports allocation.drained. Only then can the worker retire normally.](assets/agent-drain.svg)

## Provider reachability

Nodes measure whether they can reach a model provider and report it with an expiry time. The kernel places an agent only
on a node with a current, positive measurement. Timeouts, refused connections and 5xx responses count as unreachable. A
401 response counts as reachable.

## Actions and evidence

| Name | Type | Meaning |
| --- | --- | --- |
| `grant_tools` | Action | Install the tool list before the start |
| `drain_allocation` | Action | Stop accepting tasks |
| `agent_ready` | Check | Ready, not draining, not exhausted |
| `allocation_drained` | Check | Draining, without a task |
| `agent.tools_granted` | Evidence | Number of installed grants |
| `agent.ready` | Evidence | Provider reachable and budget remaining |
| `agent.spent` | Evidence | Consumption so far |
| `agent.draining`, `allocation.drained` | Evidence | Progress of a drain |
| `queue.observed` | Evidence | Queue depth with the time of the measurement |

## Simulate

```bash
go run ./cmd/a4s simulate examples/agent-workload.json
```

## Remaining work

- Enable the runtime API, the meters, the queues and the provider checks in `a4s node`
- Measure consumption outside of the agent
- Publish a reference image that implements the runtime API
- Issue provider credentials per replica
- Share a queue between nodes
