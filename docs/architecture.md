# Architecture

a4s separates proposing a change from authorizing and executing it. Planners propose, a deterministic kernel authorizes,
nodes execute, and probes verify. This page describes the components, the data flow and the behavior on failure.

![The server sends signed actions to two enrolled nodes and receives evidence. Node A runs an agent, a website and a backup job. Node B has a GPU and runs a local model and a database. Workloads call each other across the nodes over mutual TLS.](assets/server-and-nodes.svg)

## Design goals

- **Run everything that a few servers need.** Services, databases, jobs and agents use the same goals, kernel and node
  runtime.
- **Recover from failures.** After a crash or a reboot, the system returns to the declared state without an operator.
- **Explain every state.** For any workload, the event log shows who requested it, what was authorized, and what was
  measured.
- **Limit agents from the outside.** An AI agent can be controlled through its input. What it can reach, hold and spend
  is therefore decided before it starts and enforced outside of it.
- **Operate without a model.** No language model is required to start, converge or recover.
- **Stay small.** One control plane, a few nodes, and proven components for the data plane.

## Components

| Component | Responsibility |
| --- | --- |
| Control plane, `a4s server` | Accepts goals, runs planners and kernel, signs actions, stores the event log |
| Planners | Propose plans for placement, rollout, networking, storage and repair. Deterministic Go code without credentials |
| Kernel | Simulates and authorizes plans. Uses only the Go standard library |
| Event log | Append-only, hash-chained SQLite database. The only authoritative state |
| Node agent, `a4s node` | Verifies and executes signed actions, supervises containers, reports evidence |
| Model gateway, part of the node agent | Forwards requests of workloads to cloud and local models, holds the keys, enforces budgets |
| containerd and runc | Run containers |
| Caddy | Terminates HTTPS and routes requests on each gateway node |
| Probes | Measure readiness and routes, independent of planners |

## Two meanings of "agent"

| | Planner | Agent workload |
| --- | --- | --- |
| Purpose | Proposes infrastructure plans | Performs the work that you deploy it for |
| Runs in | The control plane | A container on a node |
| Permissions | Action kinds that it may propose | Network policy, models, budget and secrets from its goal |
| Can change infrastructure | No, only the kernel authorizes | No |

The code and the control protocol call planners *control agents*. The two types never share permissions.

## Control loop

1. An operator or a Git repository submits a **goal**.
2. The control plane builds its view of the world from the event log.
3. A planner submits a **proposal**: ordered, typed actions with the world revision they are based on and the evidence
   they expect.
4. The kernel simulates the complete plan and authorizes or denies it.
5. The control plane signs each action and sends it to the node.
6. The node verifies signature, target, expiry and lease, then executes the action at most once and returns
   **evidence**.
7. Probes measure the result. The goal is **met** when the evidence satisfies it. Otherwise the loop repeats.

## Invariants

1. Planners propose and never execute.
2. A plan is authorized as a whole, before its first action.
3. A proposal is valid only for the exact world revision it was based on.
4. Actions are typed and idempotent. The protocol has no generic shell.
5. Policy is code and data outside of any model.
6. The kernel limits how many replicas can be disrupted at the same time.
7. Verification relies on measurements, not on statements by planners or workloads.
8. All decisions and results are recorded. Secret values are never recorded.
9. Control plane and node agent are static binaries started by systemd. They do not depend on a4s workloads.

## Placement

1. The kernel determines the feasible nodes: health, labels, CPU, memory, GPUs, volumes, failure domains, policy.
2. The placement planner ranks them, by default by free memory.
3. The kernel checks feasibility again before it authorizes the plan.

## Networking

Each node has its own container subnet, managed with CNI plugins. There is no cluster-wide overlay network.

- A network policy is compiled to nftables rules in the network namespace of each replica.
- Workloads find each other by name, `NAME.a4s.internal`, through a DNS server in the node agent.
- A connection to a workload on another node goes through a proxy on both nodes, over mutual TLS.

![When search has no local replica, node A accepts the researcher’s connection on its service address. It carries the stream over mutual TLS to node B, which checks access before forwarding to search on TCP 8888.](assets/allocation-routing.svg)

See [node runtime](node-runtime.md) for details.

## Storage and secrets

- A volume is a directory on one node with one writer at a time. a4s never moves or deletes a volume without approval.
- Secrets are files encrypted with sops for individual nodes. The control plane cannot decrypt them. See
  [secrets](security.md#secrets).

## Failure behavior

| Failure | Behavior |
| --- | --- |
| Control plane unavailable | Workloads and routes keep running. Nodes restart crashed containers. No new decisions |
| Node unavailable | After 5 minutes, stateless replicas are replaced on other nodes. Stateful workloads wait for the node |
| Node returns | Replaced replicas are removed from it |
| Action fails | Dependent actions stop. The planner proposes again with a backoff |
| New version not ready | The old version keeps serving. An automatic image update is rolled back |
| Host reboot | The node agent restores its workloads without the control plane |
| Control plane lost | [Rebuild it from an archive](recovery.md) |

There is one control plane without automatic failover. A [standby](operations.md#run-a-standby) can be promoted
manually.

## Relationship to Kubernetes

| Kubernetes | a4s |
| --- | --- |
| API objects joined by labels | One goal per workload |
| Controllers and operators | Planners that propose, one kernel that authorizes |
| Scheduler | Kernel feasibility and placement planner |
| kubelet | Node agent |
| CoreDNS, kube-proxy, CNI overlay | DNS server and service proxy in the node agent |
| Ingress controller, cert-manager | Caddy, configured by the node agent |
| NetworkPolicy | `policy` in the goal |
| Secrets | sops files encrypted for single nodes |
| Argo CD, Flux | Built-in Git source |
| etcd | Event log in SQLite |

The Kubernetes API is not implemented by a4s. An optional add-on runs the original API server in front of it, see
[Kubernetes API](kubernetes-api.md).

## Non-goals

- A Kubernetes distribution, custom resources or operators
- A framework for writing agents, or an agent loop
- Consensus between several control planes
- Automatic relocation of stateful workloads
- A generic way to run commands on hosts
- Any dependency on a model for bootstrap, convergence or recovery
