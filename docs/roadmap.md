# Roadmap

Planned work in order of priority. Dates are not promised. See [project status](project-status.md) for what exists
today, and [ADR 0009](decisions/0009-agents-and-local-models-first.md) for the reasons behind this order.

## 1. Enforced agent budgets

The [design](agent-workloads.md) exists, but agents report their own consumption. Consumption must be measured outside
of the agent first, see [ADR 0010](decisions/0010-models-through-the-node.md).

| Deliverable | Exit criterion |
| --- | --- |
| Model gateway on each node | An agent that reports nothing is stopped at its limit and never receives the provider key. Verified in CI with a local model |
| Budgets, tool grants and queues in the server and the node agent | `examples/agent-workload.json` runs on a node |
| Reference agent image | One command starts an agent with a budget |
| Model-aware readiness | An agent with an expired provider key is not ready |

## 2. Local models

| Deliverable | Exit criterion |
| --- | --- |
| [GPUs](gpus.md) verified on hardware | A model runs on an NVIDIA and on an AMD GPU, before and after a driver update |
| Model files by digest | Nodes download model files like images and mount them read-only. Several replicas share one file |
| `a4s diagnose` with a local model | A diagnosis works without external requests |

## 3. Sandboxing for generated code

| Deliverable | Exit criterion |
| --- | --- |
| Stricter defaults | Non-root user, read-only root file system and an AppArmor profile by default |
| Separate kernel | A goal can require gVisor or a microVM, and is rejected on nodes without support |
| Ephemeral sandboxes | An agent can request a sandbox for one task, within limits of its goal |

## 4. Agents that operate infrastructure

| Deliverable | Exit criterion |
| --- | --- |
| Read-only keys | An agent can read goals, events and diagnoses, and cannot submit |
| External proposals | An agent submits a goal that waits for approval, and the operator sees the resulting changes |

## 5. Beta requirements

| Area | Exit criterion |
| --- | --- |
| Recovery | A lost host is restored with its data, in one automated test |
| Data | A volume moves to another node through a verified backup, and the previous writer stays fenced |
| Resilience | Behavior under load, slow disks and unstable networks is measured on several nodes |
| Supply chain | Signed images can be required without manual steps |
| Compatibility | Goals of one version are accepted by all later versions |

## Later

Distributed tracing, secret rotation without replacing replicas, IPv6 in container networks, automatic failover, and
operators behind the [Kubernetes API](kubernetes-api.md).

## Proposing work

Open an issue that answers these questions before you write code:

1. Which failure or workload requires it?
2. Which new permission does it introduce, and how can the kernel verify it independently?
3. Which measurement proves that it works?
4. How is it repeated, interrupted and undone safely?
5. How is it tested on a disposable machine?
