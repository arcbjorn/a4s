# ADR 0011: A general orchestrator with built-in support for agents

- Status: Accepted
- Date: 2026-12-27
- Supersedes: [ADR 0009](0009-agents-and-local-models-first.md)

## Context

ADR 0009 narrowed a4s to AI agents and local models. Two of its assumptions do not hold:

- **Agents are not the only workloads.** a4s runs websites, databases, jobs and monitoring in production. An agent
  depends on such services, and a user who runs them elsewhere needs a second orchestrator.
- **Most agents use cloud models.** They call the APIs of Anthropic, OpenAI, DeepSeek, Alibaba, Moonshot, Zhipu and
  others. a4s offered them only access to the whole internet and a key inside the container.

## Decision

a4s is a simplified alternative to Kubernetes for one or a few servers. It runs any containerized workload, and has
built-in capabilities for agents.

- General orchestration has the same priority as agent features: deployment, updates, recovery, networking and storage.
- Cloud models and local models are supported equally, through the same goal fields and the same
  [gateway](0010-models-through-the-node.md). CI
  tests both, cloud models without a valid key.
- Agents use the same goals, kernel and node runtime as all other workloads. A feature for agents is a field of a goal,
  not a second system.
- a4s itself does not require a model, and does not prescribe an agent framework.
- The documentation presents what a4s does first, and lists what is missing on the
  [status page](../project-status.md).

## Consequences

Benefits:

- One system covers an agent and everything that it depends on.
- The most common kind of agent works without internet access and without a key in the container.

Costs:

- The scope is wider than in ADR 0009. The limit stays a few servers and one control plane.
- The APIs of model providers change, and the gateway has to follow.

## Revisit when

Users need more servers than one control plane supports, or a feature for agents cannot be expressed as a field of a
goal.
