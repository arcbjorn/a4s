# Documentation

## Agents and local models

| | |
| --- | --- |
| [A local model and an agent](local-ai.md) | Ten minutes, on a machine without a GPU: a model that nothing leaves, and an agent that reaches only that |
| [Running agents](agents.md) | Network, keys, memory, schedules, and agents that look after servers. What a4s holds, and what is left to you |
| [GPUs](gpus.md) | Giving a model a graphics processor, alone or together with others |
| [Budgets, tools and queues](agent-workloads.md) | The design for agents that spend tokens. It is not switched on yet |

## Use a4s

| | |
| --- | --- |
| [Getting started](getting-started.md) | From an empty machine to an app over HTTPS, in five minutes |
| [Installing](install.md) | Settings, what is where, several hosts, removing it |
| [Running apps](apps.md) | Goals, git, updates, routes, secrets, jobs, backups |
| [Goal reference](goal-reference.md) | Every field, made from the code. For editors there is a [JSON Schema](goal.schema.json) |
| [Examples](../examples) | Whole goals |
| [Glossary](glossary.md) | What the words mean here |

## Keep it running

| | |
| --- | --- |
| [Operations](operations.md) | Monitoring, maintenance, and what to do when something is broken |
| [Upgrading](upgrading.md) | How a4s updates itself, and goes back |
| [Recovery](recovery.md) | Archives of the controller, and rebuilding it on a new machine |
| [Support matrix](support-matrix.md) | Versions and platforms that work together |

## Come from Kubernetes

| | |
| --- | --- |
| [A Kubernetes API in front](kubernetes-api.md) | `kubectl` and Helm with a4s, and what does not work with them |
| [Goals and Kubernetes objects](kubernetes.md) | Turning manifests into goals, and back |

## Understand it

| | |
| --- | --- |
| [Architecture](architecture.md) | The parts, and why there are these |
| [Security model](security.md) | Who is trusted with what, what is enforced, and what is not |
| [Control protocol](control-protocol.md) | Objects, actions, events and signatures, exactly |
| [Node runtime](node-runtime.md) | What happens on a host: containers, networks, volumes, the gateway |
| [Decision records](decisions/README.md) | Why things are as they are |

## Take part

| | |
| --- | --- |
| [Contributing](../CONTRIBUTING.md) | How to report and change something |
| [Project status](project-status.md) and [roadmap](roadmap.md) | What works, what does not, and what comes next |
| [Development](development.md) and [codebase](codebase.md) | Tests, style, and where things are |
| [Releasing](releasing.md) | How a version is made, and why a host can believe it |

If two documents disagree, the code and its tests are right, then the [goal reference](goal-reference.md), then
the [control protocol](control-protocol.md). [Architecture](architecture.md) also describes where a4s is going.
