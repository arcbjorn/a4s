# ADR 0010: Models are reached through the node

- Status: Proposed
- Date: 2026-12-27

## Context

An agent spends tokens at a provider or with a local model. The [design for budgets](../agent-workloads.md) has the
runtime inside of the container report what it used. That is the word of the one party that must not be trusted: an
agent that says nothing is never stopped. It also holds the key of the provider, which it can be talked out of, and
needs a way out to the internet, which it can use for anything else.

## Decision

A gateway for models runs on each node, as part of a4s:

- An agent calls it by a name of the a4s zone, in the API of OpenAI or Anthropic. The goal names which models it may use, and
  its ceiling.
- **The gateway counts.** It takes the usage from the answer of the model server and charges it to the copy that asked, which
  it knows by its address and not by what the request says.
- **It refuses at the ceiling.** A request that could go beyond it is not sent.
- **It holds the key.** The container has none, and needs no way out.
- A local model is a provider like others, reached by the name of its workload.
- What it records is who asked which model, when, and how much. Prompts and answers are not in the event log.

## Consequences

Benefits:

- A ceiling is a property of the node and no agreement with the agent.
- The network policy of an agent can be closed completely.
- Changing a provider changes a goal, and no agent.

Costs:

- The node sees prompts and answers. It has to handle them as carefully as secrets.
- Formats of providers change, and streaming answers say what they used only at the end. Until then the gateway has to
  assume the most that was asked for.
- One more thing on the way: while the node agent restarts, agents wait.

## Alternatives

- **A gateway of others as a workload**, such as LiteLLM or agentgateway. That works today, and
  [running agents](../agents.md#keep-the-key-of-the-provider-away-from-it) describes it. Its budgets are not part of the goal, and the
  kernel does not know them.
- **Limits at the provider.** They hold for an account and not for one agent, and there are none for a local model.

## Revisit when

A first version has run with real agents, or a provider offers keys with a budget that a node can issue.
