# ADR 0008: The original Kubernetes API, in front of a4s

- Status: Accepted
- Date: 2026-12-26
- Extends: [ADR 0007](0007-convert-goals-and-kubernetes-objects.md)

## Context

ADR 0007 converts files and left room for a program that answers `kubectl` for a fixed set of
kinds. Files are not how Kubernetes is used: people, tools and language models work with an
API. They apply, watch, wait and roll back.

Three options were compared:

- **Implementing the API in a4s.** Clients depend on discovery, OpenAPI, server-side apply, watches, tables,
  defaulting and validation, which are the larger part of Kubernetes. Helm, for example, stores its releases as
  objects that have no meaning in a4s.
- **Running a4s as an operator inside a cluster.** It would work with every cluster and require one. This
  contradicts the purpose of a4s: a few servers without a cluster.
- **The original API server with a4s behind it.** Its behavior is the original, at the cost of memory: about
  200 MB with its store.

## Decision

`kube-apiserver` runs unmodified, as an optional add-on. `a4s-kube` is its only controller for workloads.

- **The a4s server does not change.** It knows goals and no objects. `a4s-kube` is a client with an operator key,
  and the kernel checks what it submits.
- **One owner for each app.** A goal that follows an object is marked, and `a4s-kube` changes no other goal.
- **Pods are a view.** A plan of a4s creates the replica. The pod only represents it.
- **Names stay.** A workload can have additional names below `cluster.local` and ports that map to others, so
  a manifest needs no changes.
- **Rejections are visible.** What cannot be done appears in the events and conditions of its object. Nothing is
  dropped silently.
- **No shell.** `exec` is rejected. A health check with a command is allowed: the command is part of what was
  authorized for the replica, and the node reads it from there and not from the request.
- **No Kubernetes code in `a4s`.** The programs are separate, and CI enforces this.

The commitment is that a list of charts and apps works, tested with every change. The documentation does not say
"Kubernetes-compatible" without defining it, and never "certified".

## Consequences

Benefits:

- Helm, `kubectl`, Argo CD and existing model knowledge can be used unchanged.
- Charts run without edits, unless they need Kubernetes itself.
- Fields that this needed are useful for goals written by hand: commands as probes, scratch that containers
  share, parts of volumes, jobs that run once.

Costs:

- Two sources of truth on one host, git and the API. Each app has one of them.
- A version of Kubernetes to follow: three minor versions a year, and their security fixes.
- `a4s-kube` resolves image tags, so it has to reach the registries.
- A second way to submit goals. Its key can be revoked without affecting anything else.

## Revisit when

Revisit when an app that a user runs needs an operator that creates its own pods. That requires pods that run,
tokens in containers, and the permissions that go with them.
