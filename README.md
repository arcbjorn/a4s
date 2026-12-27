# ![a4s](docs/assets/banner.svg)

[![ci](https://github.com/arcbjorn/a4s/actions/workflows/ci.yml/badge.svg)](https://github.com/arcbjorn/a4s/actions/workflows/ci.yml)
[![install](https://github.com/arcbjorn/a4s/actions/workflows/install.yml/badge.svg)](https://github.com/arcbjorn/a4s/actions/workflows/install.yml)
[![Release](https://img.shields.io/github/v/release/arcbjorn/a4s)](https://github.com/arcbjorn/a4s/releases)
[![License](https://img.shields.io/badge/license-Apache--2.0-blue.svg)](LICENSE)

**Run AI agents and local models on your own servers, without having to trust them.**

An agent reads what strangers write, holds keys, and acts on its own. Sooner or later somebody talks it into something.
a4s runs it in a container that reaches only what you listed, asks a person before anything goes public or data is at
stake, and keeps a log of who allowed what. The model it talks to can run beside it, on a machine that nothing leaves.

<p align="center">
  <img src="docs/assets/local-agent.svg" alt="After the model download, the agent can call llama.cpp on TCP 8080. Only the model server has optional GPU access in this setup. External DNS and direct internet connections are blocked for both workloads." width="840">
</p>

```console
$ curl -fsSL https://github.com/arcbjorn/a4s/releases/latest/download/install.sh | sudo bash

$ a4s new model --image ghcr.io/ggml-org/llama.cpp:server-v1.1.0 --port 8080 --from agent ... > model.json
$ sudo a4s submit model.json --wait
model is met: model.a4s.internal:8080

$ a4s new agent --once --image docker.io/curlimages/curl:8.24.0 --to model:8080 -- https://example.com > agent.json
$ sudo a4s submit agent.json --wait || sudo a4s logs agent
a4s: agent failed: allocation "agent-0" exited with code 6; 1 of 1 attempts failed; a4s logs agent has what it printed
curl: (6) Could not resolve host: example.com
```

[A local model and an agent](docs/local-ai.md) has all of it, in ten minutes on a machine without a GPU. CI runs that page
on a new machine, for every change.

> **Alpha.** The API is `v1alpha1` and can change. Budgets in tokens are [not there yet](#what-is-next), and GPUs were
> tried [without a real one](docs/gpus.md). Read [what works and what does not](docs/project-status.md) before you
> give it anything that matters.

## What an agent gets here

| What can go wrong | What a4s does about it |
| --- | --- |
| It is told to send your data away | It reaches the workloads and addresses in its goal, and no others. The rules are in the kernel before its process starts. One that may not reach the internet cannot look up names there either |
| It is told to take over the server | No capabilities, no new privileges, a seccomp filter, limits for processor, memory and processes, and no way to ask a4s for anything |
| It leaks its keys | Secrets are encrypted in Git and opened on the node that needs them. An agent need not hold the key of its model provider: [a gateway beside it](docs/agents.md#keep-the-key-of-the-provider-away-from-it) can |
| It runs forever | A job has a deadline, and one run at a time |
| Its image changes under it | Images are named by digest. A new version is tried, and undone if it does not work |
| Nobody knows what happened | What was decided, by whom, and what was measured is in a hash-chained log |

[Running agents](docs/agents.md) goes through each of these, and says what is left to you.

## Local AI

- **Any model server that runs in a container**, such as llama.cpp. It gets a name that agents call,
  and a volume for its models.
- **Closed once it has its files.** Let it fetch a model, then take the internet away. It goes on running.
- **No provider needed**, for your agents or for a4s. It starts, repairs and updates without asking a model.
- **On the processor or on a GPU.** A goal says how many and how much memory, for itself or
  [shared with other models](docs/gpus.md#several-models-on-one-card). The kernel decides who gets which.

## The rest of the stack

Agents need a database, a search engine, a dashboard, a site. These run on the same servers in the same way:

| Area | |
| --- | --- |
| Workloads | One or several containers per copy, init steps, configs, health checks, limits, jobs on a schedule or after one another |
| Updates | The new version serves before the old one stops, gradual rollouts, images that update themselves |
| Traffic | HTTPS through Caddy with automatic certificates, several names and paths per app, logins, a request log |
| Data | Volumes with one owner at a time. Replacing or removing data waits for an approval |
| Recovery | Crashes and reboots are handled without the server. The controller is backed up encrypted and can be rebuilt |
| Operations | Goals from Git, where a push is a deployment. Prometheus metrics, `a4s logs`, `a4s diagnose` |
| Kubernetes | [`kubectl` and Helm](docs/kubernetes-api.md) with an original Kubernetes API in front, as an add-on |

It is one binary beside containerd and Caddy. Together they take about 160 MB of memory with 25 apps, which leaves
the rest for your model.

## How it works

<p align="center">
  <img src="docs/assets/architecture.svg" alt="The user submits a goal for the researcher. Control planners propose steps. The kernel checks each plan. A node applies network policy before starting the workload. Probes verify readiness. The researcher has memory and can call only the named model and search services." width="880">
</p>

**Whatever thinks may only propose.** a4s is built the way it treats your agents:

1. You or a Git repository submit a **goal**: what should run, with which limits, and who may reach it.
2. **Planners** for placement, rollout, networking, storage and repair propose typed steps. They never touch a server.
   They are ordinary code, and a language model in their place would be held to the same checks.
3. The **kernel** simulates each plan against what was last observed, and checks it against policy, capacity and
   approvals. No model is involved.
4. **Nodes** carry out signed actions, each at most once.
5. **Probes** measure the result. A goal is met when a measurement says so, and never because a plan ran to its end.

So an agent can look after your servers as well: it proposes a commit, `a4s check` judges it, and a person keeps the
approvals. [How](docs/agents.md#let-an-agent-look-after-the-servers)

## A goal

One file has all of an app. This is an agent that thinks with a local model, remembers on a volume, and may reach
one search engine:

```json
{
  "api_version": "a4s.io/v1alpha1",
  "id": "researcher",
  "objective": "Answer questions from what is written.",
  "workload": {
    "name": "researcher",
    "replicas": 1,
    "stateful": true,
    "volumes": [{"name": "researcher-memory"}],
    "policy": {"egress": [
      {"to_workload": "model", "port": 8080},
      {"to_workload": "search", "port": 8888}
    ]},
    "containers": [{
      "name": "researcher",
      "image": "ghcr.io/example/researcher:1.4@sha256:<64 hex digits>",
      "env": [{"name": "OPENAI_BASE_URL", "value": "http://model.a4s.internal:8080/v1"}],
      "user": {"uid": 10001, "gid": 10001},
      "mounts": [{"volume": "researcher-memory", "path": "/memory"}],
      "requests": {"cpu_millis": 250, "memory_mb": 512}
    }]
  }
}
```

`a4s new` writes the first version, a [JSON Schema](docs/goal.schema.json) completes it in your editor, and
[every field](docs/goal-reference.md) is explained. There are more [examples](examples).

**To look at it without a server**, run the real kernel against servers in memory:

```bash
git clone https://github.com/arcbjorn/a4s && cd a4s
go run ./cmd/a4s simulate examples/local-agent.json
```

## What is next

What agents need and a4s does not do yet, in this order. The [roadmap](docs/roadmap.md) has the details.

1. **Budgets that hold.** A gateway for models on each node, which counts tokens itself, stops an agent at its ceiling, and
   holds the key so that the agent never sees it. The [rules for this](docs/agent-workloads.md) are written and
   tested as a library, and no server turns them on yet.
2. **A tighter sandbox** for agents that run code they wrote themselves.
3. **Model files by digest**, which a node fetches like an image, so that a model server never needs the internet.

## Compared with other ways

| | Good at | For agents you add |
| --- | --- | --- |
| Docker Compose, Podman | A few containers on one machine | Rules for outgoing traffic, approvals, a record of what happened |
| Kubernetes | Any size, highly available, a vast ecosystem | A network plugin and policies, a secrets operator, GitOps, and somebody who looks after them |
| A gateway for models | Budgets in tokens, one key for many providers | Whatever keeps the agent from going around it. It runs [well beside an agent on a4s](docs/agents.md#keep-the-key-of-the-provider-away-from-it) |
| **a4s** | A few servers, untrusted programs, knowing why | [What is next](#what-is-next) |

**Take something else** if you need a highly available control plane, Kubernetes operators or more than a handful of
servers: Kubernetes, or K3s for a small one. If your agents have to run code from strangers today, give them virtual
machines.

## Documentation

| | |
| --- | --- |
| AI | [A local model and an agent](docs/local-ai.md), [running agents](docs/agents.md), [GPUs](docs/gpus.md) |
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
