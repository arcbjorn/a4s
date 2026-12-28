# Project status

API `v1alpha1`. This page describes the `master` branch. The [changelog](../CHANGELOG.md) lists what each release
contains.

a4s is **alpha** software with one maintainer. "Supported" means that a feature is complete and tested as described in
the last column. Cloud models, budgets and rules for host names are new and have not run in production. Formats can
change between minor versions. [Upgrades](upgrading.md) migrate existing data.

## Features

| Feature | Status | Verified by |
| --- | --- | --- |
| **Workloads** | | |
| Services, jobs, init steps, probes, resource limits | Supported | CI, with containers |
| HTTPS, routes, logins, certificates | Supported | CI, with Caddy. Logins and public certificates manually |
| Network policies by workload, host name and address | Supported | CI, with packets through the kernel and on a new machine |
| [Several replicas](apps.md#run-several-replicas) with a volume and a name each, one replica on each node | Supported. Not yet used on several real hosts | CI, with a PostgreSQL primary and two replicas on one node, and with simulated nodes that fail |
| Volumes, [backup jobs](apps.md#back-up-data) | Supported | CI, volumes with containers. Backup jobs with unit tests, and manually |
| Secrets with sops | Supported | CI, with containers |
| Deployment from Git, automatic image updates | Supported | CI, with a repository and a registry |
| [GPUs](gpus.md), exclusive and shared | Untested on real GPUs | CI, with substitute devices |
| **Agents** | | |
| [Cloud models](agents.md#choose-a-model) through the model gateway | Supported. Not yet tested with a valid key | CI, against Anthropic with a rejected key, and with simulated providers of both API formats. Manually up to authentication for all providers, and with the Python SDKs |
| [Local models](local-ai.md) on CPU | Supported | CI, with llama.cpp and a real model |
| [Budgets](agents.md#set-a-budget) for tokens and cost | Supported, per node. Not yet compared with an invoice | CI, with a real local model and simulated providers |
| Tool grants, task queues | [Designed](agent-workloads.md), not enabled | Unit tests |
| Sandbox with a separate kernel | Not supported | |
| **Operation** | | |
| [Installation](install.md) | Supported | CI, on new machines |
| [Upgrade, rollback](upgrading.md) | Supported | CI, on a simulated host with interruptions at every step. Manually on hosts |
| [Recovery of the control plane](recovery.md) | Supported | CI, on a wiped machine |
| [Read-only access](operations.md#read-only-access) for dashboards and agents | Supported | Unit tests |
| Several nodes | Supported, limited production use | Integration tests, manually on hosts |
| [Standby](operations.md#run-a-standby) | Supported, manual promotion | Integration tests |
| [`kubectl`, Helm and operators](kubernetes-api.md) | Supported on one node | CI, with published charts, cert-manager and CloudNativePG |
| Database workloads (`engine`), volume snapshots | Not enabled | Unit tests |

## Not supported

- High availability: there is one control plane and no automatic failover
- Moving a volume to another node
- IPv6 inside container networks
- Rotating a secret without replacing replicas
- Distributed tracing
- `kubectl exec`, and Kubernetes operators that need it
- Autoscaling, quotas and priorities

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

- **Scale:** measured with simulated nodes on one CPU core, one check of all workloads takes 0.4 seconds for 100
  workloads on 10 nodes, and 9 seconds for 500 on 30 nodes. a4s starts it every 5 seconds, so failures are noticed later
  with more than about 300 workloads. Submitted changes are always processed immediately. Real clusters of this size
  have not been tested.
- Decisions about goals are serialized. An unresponsive node can delay them for up to 2 minutes.
- Container DNS is unavailable for 1 to 2 seconds while the node agent restarts.
- Unused images and logs of deleted replicas are not removed automatically.
- A container that ignores `SIGTERM` delays a host reboot by 90 seconds.

## Testing

Every change runs unit tests with the race detector, linters, a vulnerability scan, firewall tests against a real
kernel, and a compatibility check with the event log of the previous release. CI also executes the tutorials, a recovery
and a GPU scenario on new machines, and installs public Helm charts. See [development](development.md).
