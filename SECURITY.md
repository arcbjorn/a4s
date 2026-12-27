# Security policy

## Reporting a vulnerability

Please do not describe it in a public issue. Use
[**Report a vulnerability**](https://github.com/arcbjorn/a4s/security/advisories/new), which reaches the maintainer
privately. If GitHub does not offer you that, open an issue that says only that you have found something, and you will
be asked for the rest in private.

You get an answer within a week. A fix goes out as a release that is marked as closing a hole, hosts report it to their
operators, and the advisory names you if you like.

Useful in a report: the version (`a4s version --json`), what an attacker needs to have
already, what they gain, and the steps to see it. Leave real addresses, keys and
hostnames out.

## Supported versions

Fixes go into a new release of the latest minor version. Hosts that run an older one report
`a4s_update_security`, and [take the new one by themselves](docs/upgrading.md#a4s-updates-itself)
if they follow the channel `stable`. There is no version 1 yet, so older minor versions get
nothing.

## Scope

The [security model](docs/security.md) describes the trust boundaries, what is
enforced, and what is known to be missing. In scope is whatever breaks a guarantee
that it states, for example:

- an action that a node carries out without a valid signature, or twice
- a plan that changes something its goal, policy or approvals do not allow
- a container that reaches more of its host, or of the network, than it was granted
- a program that `a4s update` installs without a valid signature
- a secret value in a goal, an event, a log or a file that is not meant for it
- history that can be changed without the chain or its anchor showing it
