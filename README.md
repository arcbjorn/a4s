# ![a4s](docs/assets/banner.svg)

[![ci](https://github.com/arcbjorn/a4s/actions/workflows/ci.yml/badge.svg)](https://github.com/arcbjorn/a4s/actions/workflows/ci.yml)
[![install](https://github.com/arcbjorn/a4s/actions/workflows/install.yml/badge.svg)](https://github.com/arcbjorn/a4s/actions/workflows/install.yml)
[![Release](https://img.shields.io/github/v/release/arcbjorn/a4s)](https://github.com/arcbjorn/a4s/releases)
[![License](https://img.shields.io/badge/license-Apache--2.0-blue.svg)](LICENSE)

**A simplified alternative to Kubernetes for your own Linux servers, with built-in support for AI agents.**

a4s runs services, databases, websites, scheduled jobs and AI agents in containers, on one or a few servers. You declare
each workload in one JSON file. a4s starts it, checks that it works, restarts it after a crash or a reboot, and updates
it when you submit a new version of the file or push it to Git.

A workload from `a4s new` can use the internet, and nothing in your own network that you do not name. For agents, a4s
adds a gateway to cloud and local models that holds the API keys and enforces a daily budget.

<p align="center">
  <img src="docs/assets/workloads.svg" alt="Six types of workload run side by side: websites and APIs, AI agents, local models, databases, scheduled jobs and one-time tasks. With the network policy that a4s new writes, each can reach the internet, or only the hosts that you name, and nothing in your own network that you do not name." width="840">
</p>

> **Status: alpha,** with one maintainer and one control plane without failover. [Project
> status](docs/project-status.md) lists what is supported, untested and missing.

## Features

**Orchestration**

- **Services, jobs and databases** with health checks, resource limits, volumes and init steps, with several
  [replicas](docs/apps.md#run-several-replicas) that have a volume each, or one replica on each node.
  [GPUs](docs/gpus.md) are supported, but not yet tested on real hardware.
- **HTTPS routes** with certificates from Let's Encrypt, logins, and rolling or canary updates.
- **Deployment from Git.** The control plane follows a repository. It can also follow image tags. For workloads without
  a volume, it returns to the previous image if the new one does not become ready.
- **Operations.** [sops](https://getsops.io) secrets, Prometheus metrics, backup jobs that report the last verified
  restore, recovery of the control plane from an archive, and signed upgrades with rollback.
- **Kubernetes tools.** Convert manifests to goals and back. An optional [API server](docs/kubernetes-api.md) accepts
  `kubectl`, Helm charts and operators, on one node.
- **Small footprint.** One binary next to containerd and Caddy. The installer limits all of them together to 400 MB of
  memory.

**AI agents**

<p align="center">
  <img src="docs/assets/model-gateway.svg" alt="An agent, app or job without a key sends a request to the model gateway on its node. The gateway checks the model and the budget, adds the key and forwards the request to a cloud provider or a local model. For everything else the workload uses the internet, or only the hosts that you name." width="840">
</p>

- **Cloud models.** Claude, OpenAI, Gemini, Grok, Mistral, DeepSeek, Qwen, Kimi, GLM, MiniMax, Groq, OpenRouter, and any
  other OpenAI- or Anthropic-compatible API. The container gets no API key, and the SDKs of OpenAI and Anthropic find
  the gateway without configuration. Not yet tested with a valid key: addresses and authentication are verified,
  responses and token counts only with simulated providers and a local model.
- **Local models.** llama.cpp or any other server with a compatible API, through the same gateway.
- **Budgets.** A daily limit on tokens or cost, enforced by the node and not by the agent. Each node counts separately.
- **Network access.** The policy of `a4s new` is open to the internet and closed to your own network: other workloads,
  private addresses, cloud metadata and the server. `--to api.github.com` limits an agent to single hosts, and
  `--offline` to none.

**Control**

- **Authorized changes.** A deterministic kernel checks every plan before it runs. Public exposure and the replacement
  of stateful workloads require a signed approval.
- **Event log.** Goals, plans, decisions and results are recorded in a hash chain and can be replayed.

## Quick start

You need a Linux server with systemd, 2 GB of memory, and ports 80 and 443 free.

```bash
# Install a4s
curl -fsSL https://github.com/arcbjorn/a4s/releases/latest/download/install.sh | sudo bash

# Run a web application over HTTPS
a4s new hello --image ghcr.io/stefanprodan/podinfo:6.17.0 --port 9898 --host hello.localhost > hello.json
sudo a4s submit hello.json --wait
curl -k https://hello.localhost
```

An agent needs an API key and an image of your own. This one can use one model and spend 2 million tokens per day. Since
a4s 0.7 it can also use the internet:

```bash
sudo a4s secret keys.enc.yaml --set ANTHROPIC_API_KEY
a4s new agent --image IMAGE --memory 512 --user 10001:10001 --model anthropic/claude-opus-5-6 --keys keys.enc.yaml \
  --tokens-per-day 2000000 > agent.json
sudo a4s submit agent.json --wait
sudo a4s usage
```

The tutorials explain each step: [Getting started](docs/getting-started.md), [Run an agent on a cloud
model](docs/cloud-ai.md), [Run a local model and an agent](docs/local-ai.md).

## How it works

<p align="center">
  <img src="docs/assets/architecture.svg" alt="You submit a goal for a service, job, database or agent. Control planners propose steps. The kernel checks each plan. The node applies the network policy before it starts the container. Probes verify readiness. One node runs a website, an agent, a local model, a database and a nightly job." width="880">
</p>

1. You submit a **goal**: the workload, its limits, its network policy and its route.
2. **Planners** propose typed actions to reach the goal. They hold no credentials.
3. The **kernel** simulates the whole plan and authorizes or denies it, based on policy, capacity and approvals.
4. **Nodes** verify and execute the signed actions.
5. **Probes** measure the result. The goal is met only when they confirm it.

No step depends on a language model. See [architecture](docs/architecture.md) and the [security
model](docs/security.md).

## Comparison

| | Docker Compose | Kubernetes | a4s |
| --- | --- | --- | --- |
| Servers | One | Any number | One to a few |
| Failover of the control plane | Not applicable | Yes, with several control plane servers | No |
| Autoscaling | No | Yes | No |
| Ecosystem | Large | Largest: operators, charts, managed services | Small. Runs many Helm charts and some operators through the add-on |
| Maturity | Stable | Stable | Alpha |
| Deployment from Git | Separate tool | Separate tool, such as Argo CD | Included |
| HTTPS and certificates | Separate proxy | Separate controller | Included |
| Outbound connections by default | Open, also to the server and private networks | Open until you add network policies | With `a4s new`, open to the internet and closed to your own network. Without a network policy, open. The `production` environment requires a policy |
| Outbound access by host name | No | With some network plugins | Included |
| Model gateway with budgets | Separate tool | Separate tool | Included |

Use Kubernetes if you need a highly available control plane, autoscaling, its whole ecosystem or more than a handful of
servers. Use virtual machines for code that you do not trust to share a kernel with the host.

## Documentation

- **Tutorials:** [Getting started](docs/getting-started.md), [Run an agent on a cloud model](docs/cloud-ai.md),
  [Run a local model and an agent](docs/local-ai.md)
- **Guides:** [Workloads](docs/apps.md), [Agents](docs/agents.md), [GPUs](docs/gpus.md),
  [Installation](docs/install.md), [Operations](docs/operations.md), [Kubernetes API](docs/kubernetes-api.md)
- **Reference:** [Goal fields](docs/goal-reference.md), [Control protocol](docs/control-protocol.md),
  [Support matrix](docs/support-matrix.md)
- **Project:** [Status](docs/project-status.md), [Roadmap](docs/roadmap.md), [Changelog](CHANGELOG.md)

The [documentation index](docs/README.md) lists every page.

## Security

Releases are signed and [reproducible](docs/releasing.md). Report vulnerabilities as described in
[SECURITY.md](SECURITY.md), not in a public issue.

## Contributing

See [CONTRIBUTING.md](CONTRIBUTING.md). Run `make check` before you open a pull request.

## License

[Apache-2.0](LICENSE)
