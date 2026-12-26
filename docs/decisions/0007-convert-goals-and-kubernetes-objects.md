# ADR 0007: Convert between goals and Kubernetes objects

- Status: Accepted, extended by [ADR 0008](0008-original-kubernetes-api-in-front.md)
- Date: 2026-12-26
- Supersedes: [ADR 0003](0003-no-kubernetes-api-compatibility.md)

## Context

ADR 0003 refused the Kubernetes API and allowed a one-way importer as a tool for
moving once. Its reason still holds: watches, controllers, status ownership,
admission and an open set of resource kinds are Kubernetes, and whoever builds
them has built it again.

What it did not weigh is that Kubernetes is also the format most people, tools
and models already write. Two situations came up that a one-way importer does
not help with:

- An app runs in both places for a while, with one as the standby of the other.
  Two descriptions kept by hand drift apart, and nobody notices before the
  standby is needed.
- Somebody tries a4s with an app and wants to be able to go back.

Both need the way there and the way back, more than once.

## Decision

a4s converts goals to Kubernetes objects and Kubernetes objects to goals, and
supports that for good.

- **Goals stay the native contract.** The server, the kernel and the nodes know
  goals and nothing else. `kubernetes` in a goal is kept for the way back and
  decides nothing.
- **A fixed set of kinds.** Deployment, StatefulSet, CronJob, Service, ConfigMap,
  Secret (names only), PersistentVolumeClaim, NetworkPolicy, Ingress and Namespace, in
  their stable versions.
- **Refuse what cannot be said, by name.** Every field that is neither translated nor
  known to be harmless is an error with its path. A difference in behavior is a
  warning. Nothing is dropped without a word.
- **One owner.** Each app is written on one side. The other side is made from it and
  carries it along, so that a change made there can be put back into the original.
  What both sides have changed is refused.
- **The types of Kubernetes, and none of them on a node.** The conversion uses
  `k8s.io/api` and the merge rules of `k8s.io/apimachinery` instead of a copy of
  them. They are linked into a program of their own, `a4s-convert`, which
  `a4s convert` starts. A test in CI keeps them out of `a4s`, which runs as root.

A program outside of the server may also answer requests of the Kubernetes API for
these kinds, so that `kubectl` can be used. It would hold an operator key like any
other client, and a write would become a goal that the kernel judges. There is none
yet.

Not part of this, and still refused: custom resources, operators, admission webhooks,
serving that API from the a4s server, and the name "Kubernetes-compatible". a4s
converts a subset.

## Consequences

Benefits:

- Existing manifests, and what Kustomize and Helm render, are a starting point.
- A standby on the other side can be generated instead of maintained.
- Leaving a4s is possible for every app that Kubernetes can describe.

Costs:

- A new field of a goal needs a decision about its place in Kubernetes. The random goals
  of the tests have to learn it as well.
- The libraries are updated with Kubernetes. A test sets every field of every kind that
  is read, so a new one cannot slip through.
- Approvals, canaries, image trials, job chains, logins and agent budgets have no
  counterpart. They survive a round trip, and nobody in Kubernetes acts on them.
- A goal that keeps its objects is larger, and an older build does not read it.

## Revisit when

Revisit the set of kinds when an app that somebody wants to move needs another one. Revisit
the refusal of custom resources only if the core objective of the project changes.
