# ADR 0006: Replace the stateless work of a lost node

- Status: Accepted
- Date: 2026-12-22

## Context

A node that stops answering may be dead or merely cut off, and the control plane
cannot tell which. Until now it replaced nothing, on the grounds that relocating
on silence is how one workload becomes two. That protected data, and it also left
every stateless replica on a dead machine assigned to it forever, with its goal
blocked while other nodes had room.

Other orchestrators separate the two cases. Kubernetes evicts pods from an
unreachable node after five minutes and replaces them, unless they belong to a
StatefulSet, which waits for the node or for an operator who has confirmed the
machine is off. When the node returns, its old pods are deleted. It also stops
evicting when more than two nodes and at least 55 percent of them are gone,
because that points at the control plane's own network. Nomad replaces by
default, lets a job opt out, and reconciles the two copies when the client
reconnects.

## Decision

Replace a stateless replica once its node has been out of contact for five
minutes. Leave a workload with durable data where it is, however long its node is
gone. A goal can ask for the same with `workload.node_loss: "wait"`.

Giving up on a replica is an action, `abandon_allocation`, that an agent proposes
and the kernel authorizes. The kernel refuses it when:

- the workload has a volume, a database engine or `stateful`, or asks to wait;
- the node is answering, has been away for less than five minutes, or is not yet
  cordoned;
- the replica was measured ready and that measurement has not expired;
- no node is answering, or more than two are out of contact and they make up at
  least 55 percent of the inventory;
- a replacement would not fit on another node now.

The original is not assumed to be gone. The world remembers it as an abandoned
copy of that node until the node returns. Then one of two things happens:

- Nothing replaced it: `reclaim_allocation` counts it again, as it is.
- Something did: `remove_abandoned` stops and deletes it on the node, once the
  replacement has been measured ready.

A cordon that the control plane placed is lifted when the node is back and holds
no abandoned copies. A cordon an operator placed stands until an operator lifts
it.

## Consequences

Benefits:

- Losing a machine no longer needs an operator for work that can run anywhere.
- A cut-off node is cleaned up when it returns, without being asked to decide
  anything itself.
- The rule for data is unchanged and is enforced by the kernel, not by an agent.

Costs:

- During a partition two copies of a stateless replica can run at once. Work that
  must never run twice has to say so with `node_loss`. An agent workload can
  spend two budgets for that time, so abandoned copies count toward the cluster
  ceilings. Taking a machine that is gone for good out of the inventory ends that.
- An abandoned copy keeps running with its credentials and network access until
  its node returns. Nothing can be sent to a node that is not listening.
- A public route needs a live `public-route` approval to move to another node.
  Moving it opens a listener on another machine, and DNS outside a4s has to
  follow it in any case.
- An abandoned copy is removed by the goal it belongs to. If that goal has been
  withdrawn, the copy is left running like the rest of the goal's workloads.
- History contains evidence an older build cannot replay, which raised the event
  log schema to version 3.

## Alternatives considered

- **Wait for an operator to declare the node lost.** Safe, and what a4s did in
  effect. It turns every hardware failure into a page for work that has no reason
  to wait.
- **Refuse a returning node until it is enrolled again.** Simple to reason about,
  but it makes every long network fault a manual job on every node behind it.
- **Have the node stop its own work when it is cut off.** This would bound the
  overlap, and it would also turn a control-plane outage into an outage of every
  workload, which [ADR 0005](0005-single-server-event-log-first.md) rules out.

## Revisit when

Revisit when volumes can be fenced at the storage layer, which would make it safe
to move data without hearing from the old writer, or when a workload needs a
different waiting time than five minutes.
