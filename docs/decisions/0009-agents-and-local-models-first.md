# ADR 0009: Agents and local models first

- Status: Superseded by [ADR 0011](0011-general-orchestrator-with-agents.md)
- Date: 2026-12-27

## Context

a4s started as a general container orchestrator whose control plane consists of planners. In that role it competes with
Kubernetes, K3s, Nomad and Docker Compose, whose users are well served.

Demand is growing for running AI agents and models on private servers. An agent is controlled through its input, holds
credentials and acts on other systems. Containing it requires what a4s already enforces for its own planners: explicit
permissions, deterministic authorization, independent verification and a complete record.

Existing tools cover parts of this. Agent sandboxes require a Kubernetes cluster. Model gateways enforce token budgets
but do not prevent an agent from bypassing them. Container tools for single hosts allow all outbound connections.

## Decision

a4s is built for AI agents and local models on a few self-hosted servers. This determines the roadmap, the documentation
and the examples.

- An agent is an untrusted workload. Its network access, credentials and limits are set outside of it, before it starts.
- Agents use the same goals, kernel and node runtime as all other workloads. Databases, search engines and web
  applications remain supported, because agents depend on them.
- Every feature for hosted models also works with a local model, and CI tests it with one.
- a4s itself does not require a model.
- a4s does not prescribe an agent framework. An agent is a container image.
- The documentation lists missing features as missing until CI verifies them on a real machine.

## Consequences

Benefits:

- The purpose of the project is clear to a new reader.
- The [roadmap](../roadmap.md) has an order: budgets, local models, sandboxing.
- Existing safety properties of the control plane become the main feature.

Costs:

- General features such as high availability, volume migration and IPv6 are delayed.
- Agent and model technology changes quickly. a4s must commit to containment and accounting, not to specific models or
  frameworks.

## Revisit when

Issues and usage show over a longer period that a4s is mainly used for other workloads.
