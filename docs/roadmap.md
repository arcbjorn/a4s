# Roadmap

What comes next, in the order in which it reduces risk. This is a direction and no
promise. [Project status](project-status.md) says what exists today.

## Goal

A control plane for a few Linux servers that is small enough to understand, that keeps
running what it was told to run, and that can always say why. It keeps proven parts for
the data plane: containerd, runc, CNI plugins, nftables, Caddy and the file system.

## To beta

| Area | Exit criterion |
| --- | --- |
| Sandbox | Containers are not root by default, with an AppArmor profile and a read-only root |
| Recovery | A lost host comes back with its data as well, from the archive and the backups, as one rehearsed test. For the controller CI does that already |
| Data | A volume moves to another node through a verified backup, and its former writer stays fenced after it reconnects |
| Failures | Behavior under sustained load, slow disks and a network that comes and goes is measured on several nodes |
| Supply chain | Images can be required to be signed without extra work. Releases are signed and reproducible already |
| Compatibility | A goal of one version is read by the next for good. For the event log, and for the way back, that is tested already |

## After that

- Tracing across server and nodes.
- Rotating a secret without replacing the copies that use it.
- Moving data from node to node without a shared backup store.
- IPv6 inside the network of the containers.
- Automatic failover of the controller, once recovering a single one is routine.
- Operators behind the [Kubernetes API](kubernetes-api.md), which means pods that somebody else asks for and
  tokens in containers, see [ADR 0008](decisions/0008-original-kubernetes-api-in-front.md).

## What a4s will not become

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
