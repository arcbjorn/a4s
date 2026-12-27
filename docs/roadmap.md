# Roadmap

What comes next, in the order in which it reduces risk. This is a direction and no
promise. [Project status](project-status.md) says what exists today.

## Goal

A place for AI agents and local models on a few Linux servers: it lets them do their work and nothing else, keeps
running what it was told to run, and can always say why. It is small enough to understand, and keeps proven parts for the
data plane: containerd, runc, CNI plugins, nftables, Caddy and the file system.
[ADR 0009](decisions/0009-agents-and-local-models-first.md) says why agents come first.

## 1. Agents that cannot overspend

The [design](agent-workloads.md) exists and is tested as a library. What an agent spends is what it says about itself there, so
the first step is to count it somewhere else, see [ADR 0010](decisions/0010-models-through-the-node.md).

| Step | Exit criterion |
| --- | --- |
| A gateway for models on each node | An agent that says nothing about its spending, or lies, is stopped at its ceiling. It never sees the key of the provider. CI shows both with a local model |
| Budgets, tools and queues in `a4s server` and `a4s node` | `examples/agent-workload.json` runs, and does not just simulate |
| An agent image to start from | One command has an agent with a budget at work |
| Readiness that asks the model | An agent whose key has expired is not "met" |

## 2. Local models as they should be

| Step | Exit criterion |
| --- | --- |
| GPUs, through the [Container Device Interface](https://github.com/cncf-tags/container-device-interface) | A model server runs on a GPU that the goal names, nobody else sees it, and the kernel knows when it is taken |
| Model files by digest | The node fetches them like an image and mounts them read-only. A model server never needs the internet, and two of them share one file |
| `a4s diagnose` with a model of your own | It explains a goal without sending anything away |

## 3. Walls for code that an agent wrote

| Step | Exit criterion |
| --- | --- |
| A tighter default | Containers are not root by default, with an AppArmor profile and a read-only root |
| A second kernel | A goal can ask for a sandbox such as gVisor or a small virtual machine, and is refused where the node has none |
| Sandboxes for one task | An agent asks for a place to run code in, within what its goal allows, and it is gone afterwards |

## 4. Agents that look after servers

| Step | Exit criterion |
| --- | --- |
| A key that may only read | An agent sees goals, events and reasons, and can submit nothing |
| Proposals from outside | An agent hands in a goal that waits for a person, and the person sees what would change |

## For everything that runs here

| Area | Exit criterion |
| --- | --- |
| Recovery | A lost host comes back with its data as well, from the archive and the backups, as one rehearsed test. For the controller CI does that already |
| Data | A volume moves to another node through a verified backup, and its former writer stays fenced after it reconnects |
| Failures | Behavior under sustained load, slow disks and a network that comes and goes is measured on several nodes |
| Supply chain | Images can be required to be signed without extra work. Releases are signed and reproducible already |
| Compatibility | A goal of one version is read by the next for good. For the event log, and for the way back, that is tested already |

These, and the first of the lists above, are what beta means.

## After that

- Tracing across server and nodes.
- Rotating a secret without replacing the copies that use it.
- Moving data from node to node without a shared backup store.
- IPv6 inside the network of the containers.
- Automatic failover of the controller, once recovering a single one is routine.
- Operators behind the [Kubernetes API](kubernetes-api.md), which means pods that somebody else asks for and
  tokens in containers, see [ADR 0008](decisions/0008-original-kubernetes-api-in-front.md).

## What a4s will not become

- A framework for agents. An agent is an image, written with whatever its author likes.
- A place to train models.
- A Kubernetes distribution. The API can be put in front, and a4s stays behind it.
- A replacement for container runtimes, file systems, VPNs or TLS libraries.
- A way to run any command on a host.
- Something that needs a language model to start, converge or recover.
- A tool that moves data on its own because a node has been silent.

## Before a milestone starts

1. Which failure or workload needs it?
2. Which new authority enters the system?
3. Can the kernel check it without trusting whoever asked?
4. Which measurement proves that it worked?
5. What makes a repetition harmless, and what is left after a crash?
6. How is it undone, or how does it stay safely blocked?
7. How is it tested on a machine that can be lost?
8. Does everything still work without a model provider?

An idea without these answers belongs into an issue before it belongs into code.
