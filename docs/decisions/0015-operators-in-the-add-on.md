# ADR 0015: Operators in the Kubernetes add-on

- Status: Accepted
- Date: 2026-12-27
- Changes: [ADR 0013](0013-building-blocks-of-kubernetes-in-goals.md), which left operators out
- Fulfills the condition in: [ADR 0008](0008-original-kubernetes-api-in-front.md)

## Context

Many charts bring an operator: a program that watches its own kinds of objects in the Kubernetes API and creates
workloads for them. The add-on already runs the original API server and accepts these objects. The operators could not
work, because containers got no token, could not connect to the API, and were not reachable for its webhooks.

## Decision

The add-on supports operators in two steps. Each has a published chart as its test, installed unchanged.

| Step | Adds | Test |
| --- | --- | --- |
| 1 | Tokens for service accounts, a way to the API, webhooks | [cert-manager](https://cert-manager.io) issues a certificate |
| 2 | Pods that are created directly, Services that follow the labels of running pods | [CloudNativePG](https://cloudnative-pg.io) runs a PostgreSQL cluster with two instances |

### Step 1

- **Only a pod that names a service account of its own gets a token.** In Kubernetes every pod gets one. The `default`
  account has no permissions, so nothing is lost.
- The token is an encrypted secret of the goal, like any other. It is valid for one year. The add-on replaces it, and
  with it the replicas, 60 days before it expires.
- Containers connect to port 6443 of their bridge. `a4s-kube` forwards the connection to the API, encrypted from end to
  end. The network policy of the goal has a rule for it, which other goals do not have.
- The API server calls webhooks at the address of a ready pod. The original endpoint controller maintains these
  addresses. There are still no cluster IPs.
- Permissions are those of the API server (RBAC). What an operator creates becomes a goal, and the kernel of a4s decides
  about it with the same grants and approvals.

### Step 2

Each directly created pod becomes one goal with one replica. Facts from the source of CloudNativePG 1.31 that the design
has to respect:

- The operator changes labels and removes an annotation of running pods. This must not restart them, and Services such as
  `CLUSTER-rw` have to follow the labels.
- It deletes a pod and creates one with the same name and claim. The API must not report the pod as gone before its
  container has stopped. Otherwise two databases could write to one directory.
- A repeated init container must see the current annotations. With an outdated one, it would initialize the database
  again.

## What stays out

- `kubectl exec` and operators that need it. CloudNativePG uses it only for one kind of backup.
- Network and storage plugins, which need privileged containers.
- Operators on several nodes. The add-on uses the node of its host.

## Consequences

Benefits:

- Charts with operators work without changes, and what they create is still authorized and recorded by a4s.

Costs:

- A container that is taken over can use the API with the permissions of its service account, as in Kubernetes.
- Two more controllers run in `kube-controller-manager`.
