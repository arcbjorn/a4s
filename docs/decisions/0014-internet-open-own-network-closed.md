# ADR 0014: The internet is open and the own network is closed by default

- Status: Accepted
- Date: 2026-12-27

## Context

`a4s new` wrote a network policy that denied everything the user did not list. Nearly every agent, website and job needs
the internet: tools, package registries, payment providers, web pages. The first run therefore failed, and users
answered with `--internet`, which allowed ports 80 and 443 only.

The larger risk is not the internet. A container that is taken over, or an agent that follows instructions from a web
page, does the most damage in the network around it: the metadata service of a cloud provider with its credentials, the
administration ports of the server, databases, and other workloads.

## Decision

`a4s new` writes `{"to_cidr": "0.0.0.0/0", "any_port": true}`.

| Destination | Default | Change it with |
| --- | --- | --- |
| Internet | Open, all ports | `--to HOST` allows only the named hosts. `--offline` allows none |
| Other workloads | Closed | `--to NAME:PORT`, and `--from` on the other side |
| Private networks, tailnet, metadata services | Closed | A `to_cidr` rule for the range |
| The server itself | Closed, also on its public addresses. Ports 80 and 443 stay open for its websites | A `to_cidr` rule for the address |

The access is a line in the goal and not an implicit rule. A reviewer sees it, and goals that exist keep their meaning:
an empty policy still denies everything.

## Consequences

- An agent works without network configuration.
- An agent with private data and untrusted input can send that data to any host. The
  [guide](../agents.md#limit-network-access) says when to use `--to` or `--offline`.
- A workload with internet access can resolve every name, and a query can carry data.
- A goal without a policy is still not filtered. `production` rejects it.
