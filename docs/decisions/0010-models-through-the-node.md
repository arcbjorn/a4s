# ADR 0010: Reach models through a gateway on the node

- Status: Accepted
- Date: 2026-12-27

## Context

An agent that calls a cloud model directly needs a provider key and internet access. It can disclose the key and use the
internet for other purposes. In the [runtime design](../agent-workloads.md), the agent also reports its own consumption:
one that reports nothing is never stopped.

## Decision

Each node agent runs a model gateway:

- The goal lists the permitted providers and models, the key as a reference to a secret, and a daily budget.
- Agents call it under `models.node.a4s.internal` in the API format of the provider, OpenAI or Anthropic. The gateway
  does not translate between formats. The path after the provider name is the path at the provider.
- It identifies the calling replica by its network address. By default, containers cannot change their address
  or send raw packets.
- It adds the key. The container has no key and needs no internet access.
- It reads the token usage from the response and charges it to the workload. With a budget, it reads the response to its
  end even if the agent disconnects. Usage that a provider does not report is estimated.
- It rejects requests when the usage and the requests in progress reach the budget. One request can exceed it.
- It serves only endpoints for inference. Each model in a request is checked, including fallback models, and a request
  that a provider could read differently is rejected.
- It connects only to public addresses. A private address must be written in the goal, and cannot be on the node.
- A local model is a provider like any other, addressed by its workload name. Its network policy applies to the caller.
- The log contains replica, model, status and usage. It never contains prompts or responses.

## Consequences

Benefits:

- The node enforces models and budgets without cooperation from the agent.
- The network policy of an agent can deny all external addresses.
- The SDKs of OpenAI and Anthropic work without changes, because a4s sets the variables that they read.

Costs:

- The node processes prompts and responses in plain text, in memory.
- Provider formats change. An unknown format of usage data leads to an estimate, not to an error.
- Agents cannot reach a model for 1 to 2 seconds while the node agent restarts, and responses in progress end.
- Each node counts for itself, so a workload on several nodes can exceed its budget.
- Tools that a provider hosts, such as web search, are outside of the control of the gateway.

## Alternatives

- **An external gateway as a workload**, such as LiteLLM or agentgateway. This still works, but its budgets are not part
  of the goal, and it has to be operated and secured separately.
- **Limits at the provider.** They apply to an account, not to an agent, and do not exist for local models.
- **Translation between formats.** It would let any client use any model, but lose features that only one format has.

The alternative with an external gateway:

![In this optional setup, a researcher can reach only a separate gateway workload on port 4000. The gateway holds the provider credential and calls the hosted API. The agent has no direct route to the provider.](../assets/provider-gateway.svg)

## Revisit when

Providers offer keys with a budget that a node can issue, or agents need a budget across several nodes.
