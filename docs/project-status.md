# Project status

Version `0.5.0-dev`, API `v1alpha1`. This page describes the `master` branch.

a4s is **alpha** software with one maintainer. Supported features run production workloads and are tested on every
change. Formats can change between minor versions. [Upgrades](upgrading.md) migrate existing data.

## Features

| Feature | Status | Verified by |
| --- | --- | --- |
| **AI workloads** | | |
| Network isolation of agents, including DNS | Supported | CI, on a new machine |
| Local models on CPU | Supported | CI, with llama.cpp and a real model |
| [GPUs](gpus.md), exclusive and shared | Untested on real GPUs | CI, with substitute devices |
| Token budgets, tool grants, task queues | [Designed](agent-workloads.md), not enabled | Unit tests |
| Sandbox with a separate kernel | Not supported | |
| **Workloads** | | |
| Services, jobs, init steps, probes, resource limits | Supported | CI, with containers |
| HTTPS, routes, logins, certificates | Supported | CI, with Caddy. Public certificates manually |
| Network policies | Supported | CI, with packets through the kernel |
| Volumes, [backup jobs](apps.md#back-up-data) | Supported | CI, with containers |
| Secrets with sops | Supported | CI, with containers |
| Deployment from Git, automatic image updates | Supported | CI, with a repository and a registry |
| **Operation** | | |
| [Installation](install.md), [upgrade, rollback](upgrading.md) | Supported | CI, on new machines and with interruptions at every step |
| [Recovery of the control plane](recovery.md) | Supported | CI, on a wiped machine |
| Several nodes | Supported, limited production use | Integration tests, manually on hosts |
| [Standby](operations.md#run-a-standby) | Supported, manual promotion | Integration tests |
| [`kubectl` and Helm](kubernetes-api.md) | Supported on one node | CI, with published charts |
| Database workloads (`engine`), volume snapshots | Not enabled | Unit tests |

## Not supported

- High availability: there is one control plane and no automatic failover
- Moving a volume to another node
- Domain names in network policies
- Read-only operator keys
- IPv6 inside container networks
- Rotating a secret without replacing replicas
- Distributed tracing
- Kubernetes operators, DaemonSets and `kubectl exec`

See the [roadmap](roadmap.md) for planned work and the [security model](security.md#known-gaps) for security gaps.

## Limitations

### Workloads

- In the `test` environment, a workload without a network policy is not isolated. `production` rejects such goals.
- A single replica with a volume, with `node_loss: "wait"`, or without capacity for a second replica is stopped before
  its update starts.
- A stateful replica that hangs is restarted twice and never replaced.
- Automatic image updates verify readiness and the `expect` rules of the route, nothing else.
- Open connections are closed when a replica stops, unless the process drains them on `SIGTERM`.
- Secrets in environment variables are readable by every process of the container.

### Routes

- A new route or a canary step reloads Caddy. A connection that arrives within these milliseconds can be closed.
- Canary weights apply to requests through the route, not to requests to the service name.
- A route without a `node` moves away from a lost node and does not move back.

### Control plane and nodes

- Decisions about goals are serialized. An unresponsive node can delay them for up to 2 minutes.
- Container DNS is unavailable for 1 to 2 seconds while the node agent restarts.
- Unused images and logs of deleted replicas are not removed automatically.
- A container that ignores `SIGTERM` delays a host reboot by 90 seconds.

## Testing

Every change runs unit tests with the race detector, linters, a vulnerability scan, firewall tests against a real
kernel, and a compatibility check with the event log of the previous release. CI also executes the tutorials, a recovery
and a GPU scenario on new machines, and installs public Helm charts. See [development](development.md).
