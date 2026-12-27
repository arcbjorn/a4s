# ADR 0009: Agents and local models first

- Status: Accepted
- Date: 2026-12-27

## Context

a4s began as a general orchestrator for containers whose control plane is made of agents. The documents said that it is
not for AI agents in particular. As a general orchestrator it competes with Kubernetes, K3s, Nomad and Docker
Compose, for people who are mostly well served.

At the same time, people began to run agents on servers of their own, and models beside them. Such a program is steered by
what it reads, holds keys, spends money and acts. What it needs from the platform is what a4s had from the start for
its own planners: whoever proposes has no authority, a deterministic kernel checks, what is allowed is listed, a measurement
decides, and everything is on record.

What is there for agents elsewhere covers parts of it. Sandboxes for Kubernetes need a cluster. Gateways for models count tokens,
and do not keep an agent from going around them. Container tools for one machine let everything out.

## Decision

a4s is for running AI agents and local models on a few servers of one's own. That decides what is built next, what the
documents begin with, and what an example shows.

- **An agent is an untrusted workload.** What it can reach, hold and use up is decided outside of it, before it starts.
- **Agents keep being ordinary workloads.** There is one goal, one kernel and one node runtime. What agents need, others
  get too: databases, search engines and sites run beside them, because agents need those.
- **Local has to be enough.** Whatever is built for hosted models works with a model on the same machine. CI tests with
  a local one.
- **a4s needs no model.** It starts, converges and recovers without one, as before.
- **No framework.** a4s does not say how an agent is written. An agent is an image.
- **The documents say what works.** What agents need and a4s does not have is named as missing until CI shows it on a real
  machine.

## Consequences

Benefits:

- A reader knows within a minute whether this is for them.
- The [roadmap](../roadmap.md) has an order: overspending, local models, walls for code that an agent wrote.
- Properties that were built for the control plane become the product.

Costs:

- General features come later: high availability, moving volumes, IPv6 inside.
- People who want a small Kubernetes find it further down the page.
- Agents and models change fast. What a4s promises has to be about containment and accounts, and not about a model or a
  framework of the day.

## Revisit when

What is asked for and reported shows for a longer time that people run it for something else.
