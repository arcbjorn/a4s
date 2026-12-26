# a4s

[![ci](https://github.com/arcbjorn/a4s/actions/workflows/ci.yml/badge.svg)](https://github.com/arcbjorn/a4s/actions/workflows/ci.yml)
[![License](https://img.shields.io/badge/license-Apache--2.0-blue.svg)](LICENSE)

a4s runs containers on your own Linux servers. You say what should run, agents
propose how to get there, and a deterministic kernel checks every step before
it happens.

It covers the ground of a small Kubernetes installation: placement, rollouts,
networking, HTTPS, secrets, volumes, scheduled jobs and recovery. It is one binary
beside containerd and Caddy.

**`kubectl` and Helm work with it**, if you want them to: an add-on puts an
[original Kubernetes API in front](docs/kubernetes-api.md). Without it,
[`a4s convert`](docs/kubernetes.md) turns manifests into goals and goals into manifests.

> **Status: alpha.** The API is `v1alpha1` and can change. Read
> [project status](docs/project-status.md) and the
> [security model](docs/security.md) before you give it anything that matters.

## How it works

<p align="center">
  <img src="docs/assets/architecture.svg" alt="a4s control flow: goal, policies, and observations feed control agents that propose bounded plans; a deterministic policy kernel simulates and checks them; approved plans become typed node capabilities executed against containerd, CNI, volumes, and the gateway; external evidence flows back into observations, and every transition is appended to a hash-chained event log." width="880">
</p>

1. An operator or a Git repository submits a **goal**: a workload, its route, its
   limits, and who may reach it.
2. **Control agents** for placement, rollout, networking, storage and repair propose
   typed plans. They never touch a server themselves.
3. The **kernel** simulates each plan against what was last observed, and checks it
   against policy, capacity and approvals. No model is involved.
4. **Nodes** carry out signed actions, each at most once.
5. **Probes** measure the result. A goal is met when a measurement says so, and never
   because a plan ran to its end.

Every step is an entry in a hash-chained event log, so there is always an answer to
"why is this running" and "who allowed it".

The agents that come with a4s are ordinary code. A language model can propose plans
too, is held to the same checks, and is never needed to start, converge or recover.

## What it does

| Area | |
| --- | --- |
| Workloads | One or several containers per copy, init steps, configs, health checks, resource limits, jobs on a schedule or after one another |
| Updates | The new version serves before the old one stops, gradual rollouts, images that update themselves and are undone if they fail |
| Traffic | HTTPS through Caddy with automatic certificates, several names and paths per app, logins, blocked requests, a request log |
| Network | A policy for each workload that denies what it does not list, enforced with nftables before its process starts. Services find each other by name across servers |
| Secrets | Files encrypted with [sops](https://getsops.io) that only the right node can open |
| Data | Volumes with one owner at a time. Replacing or removing data waits for an approval |
| Recovery | Crashes and reboots are handled without the server. The controller is backed up encrypted and can be rebuilt |
| Operations | Goals from Git, Prometheus metrics, `a4s diagnose` and `a4s explain` |

## Try it

You need Go 1.26.12 or later. Nothing here touches your machine: the simulator runs the
real kernel against servers in memory.

```bash
git clone https://github.com/arcbjorn/a4s && cd a4s
go run ./cmd/a4s validate --file examples/web-service.json
go run ./cmd/a4s simulate --file examples/web-service.json
```

To run containers, take a Linux machine that you can lose, with cgroup v2 and
containerd 2.x, and follow [getting started](docs/getting-started.md).
Or install a [release](https://github.com/arcbjorn/a4s/releases) with everything it needs,
[in four commands](docs/operations.md#install-beside-something-else). It
[updates itself](docs/upgrading.md#a4s-updates-itself), and goes back if something that worked
before does not work after.

A goal looks like this:

```json
{
  "api_version": "a4s.io/v1alpha1",
  "id": "shop",
  "objective": "Keep the shop reachable.",
  "workload": {
    "name": "shop",
    "image": "ghcr.io/example/shop@sha256:<64 hex digits>",
    "replicas": 2,
    "port": 8080,
    "resources": {"cpu_millis": 250, "memory_mb": 128},
    "user": "10001:10001",
    "policy": {"ingress": [], "egress": [{"to_workload": "shop-db", "port": 5432}]}
  },
  "route": {"host": "shop.example.com", "port": 443, "exposure": "public"}
}
```

More are in [examples](examples).

## Compared with Kubernetes

| | Kubernetes | a4s |
| --- | --- | --- |
| Unit of intent | Many objects, joined by labels | One goal for each app |
| Who decides | Controllers, each for its own kind | Agents propose, one kernel authorizes the whole plan |
| "Done" | The controller has finished | An independent measurement confirms it |
| Dangerous changes | Role-based access | A signed approval for this version of this goal |
| History | Events that expire | A hash-chained log that can be replayed |
| Size | Any | A few servers, with one controller and no consensus |
| Ecosystem | Vast | [Helm charts and `kubectl`](docs/kubernetes-api.md), for apps that do not need Kubernetes itself. No operators |

Choose Kubernetes if you need operators, a highly available control plane or more than a
handful of servers.

## Documentation

- [Getting started](docs/getting-started.md) and [operations](docs/operations.md)
- [Control protocol](docs/control-protocol.md): every field of a goal
- [Architecture](docs/architecture.md) and [decision records](docs/decisions/README.md)
- [Security model](docs/security.md) and [recovery](docs/recovery.md)
- [Upgrading](docs/upgrading.md) and [releasing](docs/releasing.md)
- [Kubernetes API](docs/kubernetes-api.md) and [converting manifests](docs/kubernetes.md)
- [Project status](docs/project-status.md), [roadmap](docs/roadmap.md) and
  [support matrix](docs/support-matrix.md)
- [All documents](docs/index.md)

## Contributing

Bug reports, questions and patches are welcome. Start with
[CONTRIBUTING.md](CONTRIBUTING.md). Report vulnerabilities as
[SECURITY.md](SECURITY.md) says and not in an issue.

## License

[Apache-2.0](LICENSE)
