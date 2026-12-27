# Roadmap

Planned work. The first two sections have the same priority. Dates are not promised. See [project
status](project-status.md) for what exists today, and [ADR 0011](decisions/0011-general-orchestrator-with-agents.md) for
the scope of the project.

## 1. Reliability of the orchestrator

| Deliverable | Exit criterion |
| --- | --- |
| Recovery with data | A lost host is restored with its volumes, in one automated test |
| Moving volumes | A volume moves to another node through a verified backup, and the previous writer stays fenced |
| Resilience | Behavior under load, slow disks and unstable networks is measured on several nodes |
| Clean-up | Unused images and logs are removed automatically |
| Supply chain | Signed images can be required without manual steps |
| Compatibility | Goals of one version are accepted by all later versions |
| Kubernetes workloads | Operators, DaemonSets and StatefulSets with several replicas run through the [add-on](kubernetes-api.md), see [ADR 0012](decisions/0012-pods-as-the-unit-of-the-add-on.md) |
| Scale | 2,000 workloads on 100 nodes, measured in CI. Goals without a change cost nothing, and a restart does not read the whole event log |
| Failover | A second control plane takes over without an operator |

## 2. Agents

| Deliverable | Exit criterion |
| --- | --- |
| Budget for all nodes together | A workload with replicas on two nodes stays within one limit |
| Readiness of models | An agent with an expired provider key is not ready, and an alert names the provider |
| Fallback between providers | A goal lists a second model that is used when the first one fails |
| [Tool grants and task queues](agent-workloads.md) | `examples/agent-workload.json` runs on a node |
| Sandboxes | A goal can require gVisor or a microVM. An agent can request a sandbox for one task |

## 3. Local models

| Deliverable | Exit criterion |
| --- | --- |
| [GPUs](gpus.md) verified on hardware | A model runs on an NVIDIA and on an AMD GPU, before and after a driver update |
| Model files by digest | Nodes download model files like images and mount them read-only. Several replicas share one file |
| `a4s diagnose` with a local model | A diagnosis works without external requests |

## 4. Agents that operate infrastructure

| Deliverable | Exit criterion |
| --- | --- |
| Read-only keys | An agent can read goals, events and diagnoses, and cannot submit |
| External proposals | An agent submits a goal that waits for approval, and the operator sees the resulting changes |

## Later

Distributed tracing, secret rotation without replacing replicas, and IPv6 in container networks.

## Proposing work

Open an issue that answers these questions before you write code:

1. Which failure or workload requires it?
2. Which new permission does it introduce, and how can the kernel verify it independently?
3. Which measurement proves that it works?
4. How is it repeated, interrupted and undone safely?
5. How is it tested on a disposable machine?
