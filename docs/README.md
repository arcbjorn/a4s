# Documentation

## Tutorials

| Page | Outcome |
| --- | --- |
| [Getting started](getting-started.md) | Install a4s and serve a web application over HTTPS, in 5 minutes |
| [Run an agent on a cloud model](cloud-ai.md) | Run an agent that uses Claude or another API without holding the key, with a budget, in 5 minutes |
| [Run a local model and an agent](local-ai.md) | Run a language model without internet access and an agent that can only call it, in 10 minutes |

## Guides

| Page | Tasks |
| --- | --- |
| [Workloads](apps.md) | Deploy from Git, update, roll back, serve routes, use secrets, run jobs, back up data |
| [Agents](agents.md) | Connect cloud and local models, set budgets, limit network access, schedule runs |
| [GPUs](gpus.md) | Prepare a host, request a GPU, share it between models |
| [Installation](install.md) | Settings, file layout, additional nodes, removal |
| [Operations](operations.md) | Monitoring, logs, maintenance, standby, failure response |
| [Upgrades](upgrading.md) | Automatic and manual upgrades, rollback, key rotation |
| [Recovery](recovery.md) | Archive the control plane and rebuild it on a new host |
| [Kubernetes API](kubernetes-api.md) | Use `kubectl` and Helm with a4s |
| [Kubernetes manifests](kubernetes.md) | Convert manifests to goals and back |

## Reference

| Page | Content |
| --- | --- |
| [Goal reference](goal-reference.md) | Every field of a goal, generated from the code. [JSON Schema](goal.schema.json) for editors |
| [Control protocol](control-protocol.md) | Semantics of goals, actions, evidence, events and signatures |
| [Support matrix](support-matrix.md) | Supported versions and platforms |
| [Glossary](glossary.md) | Terms |
| [Examples](../examples) | Complete goals |

`a4s help` lists all commands, and `a4s help COMMAND` describes one.

## Concepts

| Page | Content |
| --- | --- |
| [Architecture](architecture.md) | Components, data flow, failure behavior |
| [Security model](security.md) | Threat model, controls, known gaps |
| [Node runtime](node-runtime.md) | Containers, networking, volumes and gateway on a node |
| [Agent runtime](agent-workloads.md) | Design for tool grants, task queues and budgets per replica. Not enabled yet |
| [Decision records](decisions/README.md) | Architectural decisions and their reasons |

## Project

| Page | Content |
| --- | --- |
| [Project status](project-status.md) | Supported features, limitations |
| [Roadmap](roadmap.md) | Planned work |
| [Contributing](../CONTRIBUTING.md) | How to report issues and submit changes |
| [Development](development.md), [Codebase](codebase.md) | Build, test and navigate the code |
| [Releasing](releasing.md) | How releases are built, signed and verified |
| [Style guide](style-guide.md) | Rules for this documentation |

If two pages disagree, the code is authoritative, then the [goal reference](goal-reference.md), then the
[control protocol](control-protocol.md).
