# ADR 0008: The original Kubernetes API, in front of a4s

- Status: Accepted
- Date: 2026-12-26
- Extends: [ADR 0007](0007-convert-goals-and-kubernetes-objects.md)

## Context

ADR 0007 converts files and left room for a program that answers `kubectl` for a fixed set of
kinds. Files are not how Kubernetes is used: people, tools and language models work with an
API. They apply, watch, wait and roll back.

Three ways to have one were compared:

- **Answering its requests ourselves.** Discovery, OpenAPI, server-side apply, watches, tables, defaulting and
  validation are what makes a client work, and they are the larger part of Kubernetes. Helm, for one,
  keeps its releases as objects that mean nothing to a4s.
- **Running a4s as an operator inside of a cluster.** It would reach every cluster and need one. What a4s
  is for, a few servers without a cluster, would be gone.
- **The original API server with a4s behind it.** Its behavior is not a copy, and what it takes is
  memory: about 300 MB with its store.

## Decision

`kube-apiserver` runs unmodified, as an add-on that a host can do without. `a4s-kube` is its only
controller for workloads.

- **a4s stays what it is.** The server knows goals and no objects. `a4s-kube` is a client with an operator key,
  and the kernel judges what it submits.
- **One owner for each app.** A goal that follows an object is marked, and `a4s-kube` touches no other.
- **Pods are shown and not run.** A copy of a4s is made by a plan. The pod is a view of it.
- **Names stay.** A workload can have further names below `cluster.local` and ports that lead to others, so
  nothing in a manifest has to be rewritten.
- **A refusal is an answer.** What cannot be done is in the events and conditions of its object. Nothing is
  left out in silence.
- **No shell.** `exec` is refused. A health check with a command is another matter: the command is part of what
  the copy was authorized as, and the node takes it from there and not from whoever asks.
- **Nothing of Kubernetes in `a4s`.** The programs are separate, and CI keeps it so.

What we promise is that a list of charts and apps works, tested with every change. We do not say
"Kubernetes-compatible" without saying what that means, and never "certified".

## Consequences

Benefits:

- Helm, `kubectl`, Argo CD and what models already know can be used as they are.
- Charts run without being edited, if they do not need Kubernetes itself.
- Fields that this needed are useful for goals written by hand: commands as probes, scratch that containers
  share, parts of volumes, jobs that run once.

Costs:

- Two sources of truth on one host, git and the API. Each app has one of them.
- A version of Kubernetes to follow: three minor versions a year, and their security fixes.
- A tag is resolved by `a4s-kube`, so it has to reach the registries.
- A second way to submit goals. Its key can be taken away without touching anything else.

## Revisit when

Operators that make their own pods, when an app that somebody runs needs one. That means pods as
something to run, tokens in containers, and the rights that go with them.
