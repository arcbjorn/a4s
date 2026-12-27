# a4s

[![ci](https://github.com/arcbjorn/a4s/actions/workflows/ci.yml/badge.svg)](https://github.com/arcbjorn/a4s/actions/workflows/ci.yml)
[![install](https://github.com/arcbjorn/a4s/actions/workflows/install.yml/badge.svg)](https://github.com/arcbjorn/a4s/actions/workflows/install.yml)
[![Release](https://img.shields.io/github/v/release/arcbjorn/a4s)](https://github.com/arcbjorn/a4s/releases)
[![License](https://img.shields.io/badge/license-Apache--2.0-blue.svg)](LICENSE)

**Run containers on your own Linux servers, and always know why something runs.**

You write down what should run. Agents propose how to get there, a deterministic kernel checks every step before it
happens, and nothing counts as done until it was measured. It covers the ground of a small Kubernetes installation:
placement, rollouts, networking, HTTPS, secrets, volumes, scheduled jobs and recovery. It is one binary beside
containerd and Caddy: together they take about 160 MB of memory with 25 apps.

```console
$ curl -fsSL https://github.com/arcbjorn/a4s/releases/latest/download/install.sh | sudo bash
$ a4s new hello --image ghcr.io/stefanprodan/podinfo:6.17.0 --port 9898 --host hello.localhost > hello.json
$ sudo a4s submit hello.json --wait
submitted goal hello
hello is met: https://hello.localhost
$ sudo a4s status
GOAL    STATE   COPIES   NODE    SERVES
hello   met     1/1      vm-1    https://hello.localhost
```

[Getting started](docs/getting-started.md) goes on from there. CI runs that page on new machines, for every change.

> **Alpha.** The API is `v1alpha1` and can change. Read [what works and what does not](docs/project-status.md)
> before you give it anything that matters.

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

## A goal

```json
{
  "api_version": "a4s.io/v1alpha1",
  "id": "shop",
  "objective": "Keep the shop reachable.",
  "workload": {
    "name": "shop",
    "image": "ghcr.io/example/shop:2.4@sha256:<64 hex digits>",
    "replicas": 2,
    "port": 8080,
    "resources": {"cpu_millis": 250, "memory_mb": 128},
    "user": "10001:10001",
    "policy": {"ingress": [], "egress": [{"to_workload": "shop-db", "port": 5432}]}
  },
  "route": {"host": "shop.example.com", "port": 443, "exposure": "public"}
}
```

One file has all of an app. `a4s new` writes the first version, a [JSON Schema](docs/goal.schema.json) completes it in
your editor, and [every field](docs/goal-reference.md) is explained. Submit it, or let the server read a Git repository:
then a push is a deployment, and `git revert` the way back. There are more [examples](examples).

**If you know `kubectl` and Helm**, use them: an add-on puts an [original Kubernetes API](docs/kubernetes-api.md) in
front, and [`a4s convert`](docs/kubernetes.md) turns manifests into goals and back.

**To look at it without a server**, run the real kernel against servers in memory:

```bash
git clone https://github.com/arcbjorn/a4s && cd a4s
go run ./cmd/a4s simulate examples/web-service.json
```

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

**Take something else** if you need operators, a highly available control plane or more than a handful of servers:
Kubernetes, or K3s for a small one. For a few containers on one machine that never change, Docker Compose or Podman
with systemd is less to learn.

## Documentation

| | |
| --- | --- |
| Use it | [Getting started](docs/getting-started.md), [installing](docs/install.md), [running apps](docs/apps.md), [every field of a goal](docs/goal-reference.md) |
| Keep it running | [Operations](docs/operations.md), [upgrading](docs/upgrading.md), [recovery](docs/recovery.md) |
| Kubernetes | [`kubectl` and Helm](docs/kubernetes-api.md), [converting manifests](docs/kubernetes.md) |
| Understand it | [Architecture](docs/architecture.md), [security model](docs/security.md), [control protocol](docs/control-protocol.md), [decisions](docs/decisions/README.md) |
| Where it stands | [Project status](docs/project-status.md), [roadmap](docs/roadmap.md), [changelog](CHANGELOG.md) |

## Trust

- **Releases are signed and reproducible.** A maintainer signs, GitHub builds the same commit again, and it is only
  published if both are the same byte for byte. [How](docs/releasing.md)
- **Updates go back by themselves** if anything that worked does not work after. [How](docs/upgrading.md#what-an-update-does)
- **Security holes** are reported as [SECURITY.md](SECURITY.md) says, and not in an issue.

## Contributing

Bug reports, questions and patches are welcome. [CONTRIBUTING.md](CONTRIBUTING.md) has how, and `make check` runs what
a change has to pass.

## License

[Apache-2.0](LICENSE)
