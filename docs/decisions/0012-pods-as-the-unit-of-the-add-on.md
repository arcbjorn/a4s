# ADR 0012: Pods as the unit of the Kubernetes add-on

- Status: Rejected, see [ADR 0013](0013-building-blocks-of-kubernetes-in-goals.md)
- Date: 2026-12-27
- Would have extended: [ADR 0008](0008-original-kubernetes-api-in-front.md)

## Context

The add-on already runs the original `kube-apiserver`, so every client and every manifest is accepted. What is missing
is behind the API. `a4s-kube` replaces the workload controllers of Kubernetes: it turns a Deployment, StatefulSet, Job
or CronJob into one goal, and shows pods that nobody can create or change.

This is the reason for most of the [unsupported features](../kubernetes-api.md#unsupported-features). A DaemonSet, a
ReplicaSet, a StatefulSet with claims, an autoscaler and every operator work by creating pods. Supporting each of them
in `a4s-kube` means writing the controllers of Kubernetes again.

## Decision

The add-on moves one level down. The original controllers create the pods, and a4s runs them.

| Part | Today | Proposed |
| --- | --- | --- |
| Workload controllers | `a4s-kube`, one goal for each workload | `kube-controller-manager`, unmodified |
| Pod | A view | One goal with one replica, submitted by `a4s-kube` |
| Placement | a4s | a4s, which reports the node as the binding of the pod |
| Service | A DNS name for one workload | A cluster IP that the node agent forwards to the ready pods, without `kube-proxy` |
| Authorization | Kernel, for each workload | Kernel, for each pod |

- The kernel keeps its role. A pod that needs root, a capability or a host path without a grant does not start, and the
  reason is in its events.
- Goals from Git and `a4s submit` do not change. They keep canaries, trials and rollbacks, which Kubernetes workloads
  then get from their own controllers instead.

## Steps

| Step | Makes possible | Exit criterion |
| --- | --- | --- |
| 1. Pods | Standalone pods, ReplicaSet, DaemonSet, StatefulSet with claims, `maxSurge`, disruption budgets | The charts of today pass, and a StatefulSet with three replicas |
| 2. Services | Cluster IPs, several ports, UDP, headless Services | A chart that calls a cluster IP |
| 3. API access from pods | Operators | An operator from a public chart creates a database |
| 4. Several nodes | Pods on all nodes of a4s | The charts pass with two nodes |
| 5. Autoscaling | HorizontalPodAutoscaler | A Deployment grows under load |

Step 3 gives a token to a container, and only with a grant for its workload.

`kubectl exec`, `attach`, `cp` and `port-forward` contradict the [invariant](../architecture.md#invariants) that a4s has
no generic shell. They need a decision of their own: a grant for each namespace, with every session in the event log, or
no support.

## What stays out

- **Certification.** The conformance tests require privileged containers, the host network and `exec` for everyone.
- **Network and storage plugins** that run as privileged DaemonSets, such as Cilium or a CSI driver.
- **The scale of Kubernetes.** It supports 5,000 nodes. a4s has one control plane and one log.

## Consequences

Benefits:

- Behavior of workloads is that of Kubernetes, because its own controllers decide it.
- Status, rollouts and pods no longer have to be imitated. That code of `a4s-kube` goes away.

Costs:

- More memory for the controllers. To be measured in step 1.
- Every pod is a goal, so the event log grows with each rollout.
- An existing installation of the add-on replaces its workloads once.

## Alternatives

- **More translation in `a4s-kube`.** Each kind costs as much as the last one, and operators never work.
- **The kubelet instead of the node agent.** Full compatibility, and the result is a Kubernetes distribution like K3s,
  without the authorization, the record and the model gateway that are the reason for a4s.
- **a4s as an operator inside Kubernetes.** It would need a cluster.
