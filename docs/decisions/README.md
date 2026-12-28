# Architectural decision records

Decision records capture choices that constrain future implementation. They
explain why a decision exists, its cost, and when it should be revisited.

| ADR | Status | Decision |
|---|---|---|
| [0001](0001-agents-propose-kernel-authorizes.md) | Accepted | Agents propose; deterministic kernel authorizes |
| [0002](0002-retain-containerd-and-runc.md) | Accepted | Retain containerd and runc as the container data plane |
| [0003](0003-no-kubernetes-api-compatibility.md) | Superseded by 0007 | Do not implement Kubernetes API compatibility |
| [0004](0004-transport-after-action-contract.md) | Accepted | Stabilize signed action semantics before transport |
| [0005](0005-single-server-event-log-first.md) | Accepted | Prove single-server event recovery before consensus |
| [0006](0006-replace-stateless-work-of-a-lost-node.md) | Accepted | Replace the stateless work of a lost node after five minutes |
| [0007](0007-convert-goals-and-kubernetes-objects.md) | Accepted, extended by 0008 | Convert between goals and Kubernetes objects, in both directions |
| [0008](0008-original-kubernetes-api-in-front.md) | Accepted | The original Kubernetes API in front of a4s, as an add-on |
| [0009](0009-agents-and-local-models-first.md) | Superseded by 0011 | Prioritize AI agents and local models |
| [0010](0010-models-through-the-node.md) | Accepted | Reach models through a gateway on the node that enforces budgets and holds keys |
| [0011](0011-general-orchestrator-with-agents.md) | Accepted | A general orchestrator for a few servers, with built-in support for agents |
| [0012](0012-pods-as-the-unit-of-the-add-on.md) | Rejected, see 0013 | Let the original Kubernetes controllers create pods, and run each pod as a goal |
| [0013](0013-building-blocks-of-kubernetes-in-goals.md) | Accepted | The building blocks of Kubernetes as fields of a goal, which the add-on translates to |
| [0014](0014-internet-open-own-network-closed.md) | Accepted | New goals can reach the internet, and nothing in the own network that they do not name |
| [0015](0015-operators-in-the-add-on.md) | Accepted | Operators in the Kubernetes add-on: tokens, webhooks, and pods that they create |
| [0016](0016-a-view-for-readers.md) | Accepted | Reader keys, and one view that is all they can read |

## Status values

- **Proposed:** under active evaluation.
- **Accepted:** guides current work.
- **Superseded:** replaced by a newer ADR, which must be linked.
- **Rejected:** evaluated but deliberately not adopted.

Add an ADR for changes to trust boundaries, protocol ownership, data-plane
selection, compatibility promises, durable-state architecture, or model
authority. Ordinary implementation details do not need one.
