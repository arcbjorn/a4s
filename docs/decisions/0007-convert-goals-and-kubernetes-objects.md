# ADR 0007: Convert between goals and Kubernetes objects

- Status: Accepted, extended by [ADR 0008](0008-original-kubernetes-api-in-front.md)
- Date: 2026-12-26
- Supersedes: [ADR 0003](0003-no-kubernetes-api-compatibility.md)

## Context

ADR 0003 rejected the Kubernetes API and allowed a one-way importer for a single
migration. Its reason still holds: implementing watches, controllers, status
ownership, admission and an open set of resource kinds means building Kubernetes
again.

It did not consider that Kubernetes is also the format that most people, tools
and models already write. A one-way importer does not help in two situations:

- An app runs in both places for a while, with one as the standby of the other.
  Two descriptions maintained by hand diverge, which is noticed only when the
  standby is needed.
- A user tries a4s with an app and wants to be able to return to Kubernetes.

Both need repeated conversion in both directions.

## Decision

a4s converts goals to Kubernetes objects and Kubernetes objects to goals, as a
permanent feature.

- **Goals stay the native contract.** The server, the kernel and the nodes know
  only goals. The field `kubernetes` of a goal is kept for the conversion back and
  has no effect.
- **A fixed set of kinds.** Deployment, StatefulSet, CronJob, Service, ConfigMap,
  Secret (names only), PersistentVolumeClaim, NetworkPolicy, Ingress and Namespace, in
  their stable versions.
- **Reject what cannot be expressed, by name.** Every field that is neither translated
  nor known to be harmless is an error with its path. A difference in behavior is a
  warning. Nothing is dropped silently.
- **One owner.** Each app is written on one side. The other side is generated from it
  and contains the original, so that a change made there can be merged back. A field
  changed on both sides is rejected.
- **The Kubernetes types, but not on a node.** The conversion uses `k8s.io/api` and
  the merge rules of `k8s.io/apimachinery` instead of a copy of them. They are linked
  into a separate program, `a4s-convert`, which `a4s convert` starts. A test in CI
  keeps them out of `a4s`, which runs as root.

A program outside of the server may also answer requests of the Kubernetes API for
these kinds, so that `kubectl` can be used. It would hold an operator key like any
other client, and a write would become a goal that the kernel checks. No such program
exists yet.

Still rejected: custom resources, operators, admission webhooks, serving that API from
the a4s server, and the name "Kubernetes-compatible". a4s converts a subset.

## Consequences

Benefits:

- Existing manifests, and what Kustomize and Helm render, are a starting point.
- A standby on the other side can be generated instead of maintained.
- Leaving a4s is possible for every app that Kubernetes can describe.

Costs:

- A new field of a goal needs a decision about its place in Kubernetes, and an entry in
  the random goals of the tests.
- The libraries are updated with Kubernetes. A test sets every field of every supported
  kind, so that a new field is not missed.
- Approvals, canaries, image trials, job chains, logins and agent budgets have no
  counterpart. They survive a round trip but have no effect in Kubernetes.
- A goal that keeps its objects is larger, and an older build does not read it.

## Revisit when

Revisit the set of kinds when an app that a user wants to move needs another one. Revisit
the rejection of custom resources only if the core objective of the project changes.
