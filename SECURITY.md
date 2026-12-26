# Security policy

## Reporting a vulnerability

Please do not open a public issue. Use **Report a vulnerability** on the
[Security tab](https://github.com/arcbjorn/a4s/security) of this repository, which
reaches the maintainers privately.

Useful in a report: the version (`a4s version --json`), what an attacker needs to have
already, what they gain, and the steps to see it. Leave real addresses, keys and
hostnames out.

## Supported versions

a4s has no stable release yet. Fixes go to `master` only.

## Scope

The [security model](docs/security.md) describes the trust boundaries, what is
enforced, and what is known to be missing. In scope is whatever breaks a guarantee
that it states, for example:

- an action that a node carries out without a valid signature, or twice
- a plan that changes something its goal, policy or approvals do not allow
- a container that reaches more of its host, or of the network, than it was granted
- a secret value in a goal, an event, a log or a file that is not meant for it
- history that can be changed without the chain or its anchor showing it
