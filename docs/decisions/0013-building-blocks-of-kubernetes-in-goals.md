# ADR 0013: The building blocks of Kubernetes, in goals

- Status: Accepted
- Date: 2026-12-27
- Replaces the proposal: [ADR 0012](0012-pods-as-the-unit-of-the-add-on.md)

## Context

Several building blocks of Kubernetes are missing in a4s: one replica on each node, a volume for each replica,
autoscaling, teams with quotas, and failover of the control plane. Users of Kubernetes expect them, and agents need some
of them too.

[ADR 0012](0012-pods-as-the-unit-of-the-add-on.md) proposed to run the original controllers of Kubernetes and to treat
each pod as a goal. Then only workloads from Kubernetes would get these features, next to a second system that decides
about rollouts. Goals would not improve.

## Decision

a4s implements the building blocks itself, as fields of a goal. The [add-on](../kubernetes-api.md) translates
DaemonSets, StatefulSets, autoscalers and quotas to these fields. There is one implementation and two ways to write it.

A block is only added if it solves the whole task, without a second product:

| Block | In Kubernetes | In a4s | State |
| --- | --- | --- | --- |
| Rolling update | Deployment. A failed update stops and waits for an operator | The old version serves until probes confirm the new one. An automatic image update returns to the previous image by itself | Exists |
| Job | Job, CronJob | `schedule`, with a deadline and retries | Exists |
| Name and traffic | Service. Encryption between nodes needs a network plugin or a service mesh | `NAME.a4s.internal`, with mutual TLS between nodes | Exists for TCP |
| Network access | NetworkPolicy. Needs a network plugin that enforces it, and has no host names | `policy`, enforced by the node, with host names | Exists |
| Disruption budget | PodDisruptionBudget, a separate object | All replicas but one stay ready. A single replica stops only after its replacement is ready, if a node has room for both | Exists without a volume |
| Volume for each replica | StatefulSet | A stable name and an own volume for each replica, updated one after the other. A workload keeps its data when it grows from one replica to several | Exists |
| One replica on each node | DaemonSet | A setting in `placement`. A new node gets its replica without a change, and a failed one does not block updates | Exists |
| Autoscaling | HorizontalPodAutoscaler, with a metrics server | A minimum and a maximum in the goal, based on CPU and requests, which nodes have to measure first. Zero replicas until the first request, for agents and models | To build |
| Teams | Namespace, Role, RoleBinding, ResourceQuota, LimitRange | One object: who may submit, on which nodes, with how much CPU, memory, GPU and model budget | To build |
| Priority | PriorityClass | A number in the goal. A lower one makes room if a node fails | To build |
| Failover | Several API servers and etcd members | A second control plane that takes over by itself. See [ADR 0005](0005-single-server-event-log-first.md) | To build |

## Order

| Step | Exit criterion |
| --- | --- |
| 1. One replica on each node, a volume for each replica. Done | A monitoring agent on each node. A database with three replicas survives the loss of one |
| 2. Autoscaling | A service grows under load and shrinks after it. A model without requests uses no GPU |
| 3. Teams | Two operators cannot see or exhaust the workloads of the other |
| 4. Failover | The control plane loses its host, and goals are met again without an operator |
| 5. UDP and fixed addresses | A DNS server and a game server run |

## What stays out

- **Custom resources and operators.** Charts that install an operator do not work in the add-on. Their purpose, such as
  a database with backups, has to be possible with goals.
- **`exec`**, which contradicts the [invariants](../architecture.md#invariants), and **privileged containers**, which
  the [sandbox](../security.md#container-sandbox) rejects.
- **Interchangeable plugins** for networks, storage and runtimes. a4s has one tested set.
- **Several thousand nodes.** The target is 100 nodes and 2,000 workloads.

## Consequences

Benefits:

- Approvals, the event log, budgets and automatic rollback apply to every workload, also to those from Kubernetes.
- The add-on supports more kinds, and gets no new components.

Costs:

- Behavior is similar to Kubernetes and not identical. The add-on has to report every difference.
- Each block is work in the planners, the kernel and the node agent, and has to pass `make replay` for good.

## Revisit when

An operator that many users need has no equivalent in goals. ADR 0012 describes how it could run.
