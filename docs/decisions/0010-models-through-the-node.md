# ADR 0010: Reach models through a gateway on the node

- Status: Proposed
- Date: 2026-12-27

## Context

In the [budget design](../agent-workloads.md), the runtime inside the container reports its own consumption. This relies
on the one component that must not be trusted: an agent that reports nothing is never stopped. The agent also holds the
provider key, which it can disclose, and needs internet access, which it can use for other purposes.

## Decision

Each node runs a model gateway as part of a4s:

- Agents call it under a name in the a4s zone, through an OpenAI- or Anthropic-compatible API. The goal lists the
  permitted models and the budget.
- The gateway reads the token usage from the response of the model server and charges it to the calling replica, which
  it identifies by network address.
- It rejects a request that could exceed the budget.
- It holds the provider key. The container has no key and no internet access.
- A local model is a provider like any other, addressed by its workload name.
- The event log records caller, model, time and usage. It never contains prompts or responses.

## Consequences

Benefits:

- The node enforces the budget without cooperation from the agent.
- The network policy of an agent can deny all external addresses.
- Changing the provider does not require a change of the agent.

Costs:

- The node processes prompts and responses in plain text and must protect them like secrets.
- Provider formats change. Streaming responses report usage only at the end, so the gateway must reserve the maximum
  until then.
- Agents cannot reach a model while the node agent restarts.

## Alternatives

- **An external gateway as a workload**, such as LiteLLM or agentgateway. This [works
  today](../agents.md#isolate-provider-keys), but its budgets are not part of the goal and the kernel does not know
  them.
- **Limits at the provider.** They apply to an account, not to an agent, and do not exist for local models.

## Revisit when

A first version has run with real agents, or providers offer keys with a budget that a node can issue.
