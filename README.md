# ![a4s](docs/assets/banner.svg)

[![ci](https://github.com/arcbjorn/a4s/actions/workflows/ci.yml/badge.svg)](https://github.com/arcbjorn/a4s/actions/workflows/ci.yml)
[![install](https://github.com/arcbjorn/a4s/actions/workflows/install.yml/badge.svg)](https://github.com/arcbjorn/a4s/actions/workflows/install.yml)
[![Release](https://img.shields.io/github/v/release/arcbjorn/a4s)](https://github.com/arcbjorn/a4s/releases)
[![License](https://img.shields.io/badge/license-Apache--2.0-blue.svg)](LICENSE)

**Run AI agents and local language models on your own Linux servers, isolated by default.**

a4s is a small container orchestrator for untrusted workloads. You declare each workload in one JSON file. A
deterministic policy engine authorizes every change, and a hash-chained event log records it.

<p align="center">
  <img src="docs/assets/local-agent.svg" alt="After the model download, the agent can call llama.cpp on TCP 8080. Only the model server has optional GPU access in this setup. External DNS and direct internet connections are blocked for both workloads." width="840">
</p>

> **Status: alpha.** The API is `v1alpha1` and can change. See [project status](docs/project-status.md) for what is
> supported, untested and missing.

## Features

- **Default-deny networking.** A workload reaches only the workloads and addresses that its network policy lists. The
  rules are active before the process starts and also cover DNS. Production mode requires a policy for every workload.
- **Local models.** Run llama.cpp or any other model server without internet access, on CPU or on
  [GPU](docs/gpus.md) (not yet verified on real hardware).
- **Approvals.** Exposing a workload to the internet and replacing or deleting data require a signed approval.
- **Verified state.** A goal is met when probes confirm it, not when a command has finished.
- **Audit log.** Every goal, plan, denial, approval, action and result is recorded and can be replayed.
- **GitOps.** The control plane follows a Git repository. A failed image update is rolled back automatically.
- **Production basics.** HTTPS, rolling and canary updates, volumes, [sops](https://getsops.io) secrets, scheduled
  jobs, backups and Prometheus metrics.
- **Small footprint.** One binary next to containerd and Caddy: about 160 MB of memory with 25 workloads.

## Quick start

You need a Linux server with systemd, 3 GB of memory, and ports 80 and 443 free.

```bash
# Install a4s
curl -fsSL https://github.com/arcbjorn/a4s/releases/latest/download/install.sh | sudo bash

# Run a language model that only the workload "agent" can call
a4s new model --image ghcr.io/ggml-org/llama.cpp:server-v1.1.0 --port 8080 --ready /health \
  --from agent --internet \
  --cpu 1000 --memory 1500 --user 10001:10001 --volume models:/models --env LLAMA_CACHE=/models \
  -- -hf ggml-org/Qwen3-0.6B-GGUF:Q4_0 --ctx-size 4096 --parallel 1 > model.json
sudo a4s submit model.json --wait

# Run an agent that can call the model and nothing else
a4s new agent --once --image docker.io/curlimages/curl:8.24.0 --to model:8080 -- https://example.com > agent.json
sudo a4s submit agent.json --wait || sudo a4s logs agent
```

```text
a4s: agent failed: allocation "agent-0" exited with code 6; 1 of 1 attempts failed. Output: a4s logs agent
curl: (6) Could not resolve host: example.com
```

Continue with the tutorial [Run a local model and an agent](docs/local-ai.md).

## How it works

<p align="center">
  <img src="docs/assets/architecture.svg" alt="The user submits a goal for the researcher. Control planners propose steps. The kernel checks each plan. A node applies network policy before starting the workload. Probes verify readiness. The researcher has memory and can call only the named model and search services." width="880">
</p>

1. You submit a **goal**: the workload, its limits, its network policy and its route.
2. **Planners** propose typed actions to reach the goal. They hold no credentials.
3. The **kernel** simulates the whole plan and authorizes or denies it, based on policy, capacity and approvals.
4. **Nodes** verify and execute the signed actions, each at most once.
5. **Probes** measure the result. The goal is met only when they confirm it.

No step depends on a language model. See [architecture](docs/architecture.md) and the [security
model](docs/security.md).

## Comparison

| | Scale | Isolation by default | Approvals and audit log |
| --- | --- | --- | --- |
| Docker Compose | One host | Open network | Not included |
| Kubernetes | Any | Open network until you add policies and a plugin that enforces them | RBAC, API audit log |
| a4s | A few hosts, one control plane | Denied unless listed, enforced by the node | Signed approvals, replayable event log |

Use Kubernetes if you need a highly available control plane, operators or more than a handful of servers. Use virtual
machines for code that you do not trust to share a kernel with the host.

## Documentation

- **Tutorials:** [Getting started](docs/getting-started.md), [Run a local model and an agent](docs/local-ai.md)
- **Guides:** [Agents](docs/agents.md), [GPUs](docs/gpus.md), [Workloads](docs/apps.md),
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
