# Security policy

## Report a vulnerability

Do not open a public issue. Use
[**Report a vulnerability**](https://github.com/arcbjorn/a4s/security/advisories/new), which only the maintainer can
read. If GitHub does not offer that form, open an issue that says only that you found a vulnerability. The maintainer
then arranges a private channel.

Include:

- the version, from `a4s version --json`
- what an attacker needs, and what they gain
- the steps to reproduce it, without real addresses, hostnames or keys

You receive an answer within a week. The fix is published as a release marked as a security release, with an advisory
that credits you if you want.

## Supported versions

Only the latest minor version receives fixes. Hosts that run an older version report the metric `a4s_update_security`.
Hosts that follow the `stable` channel [update automatically](docs/upgrading.md#automatic-updates).

## Scope

In scope is everything that breaks a guarantee of the [security model](docs/security.md), for example:

- a node executes an action without a valid signature, or executes it twice
- a plan changes something that its goal, the policy or the approvals do not allow
- a container reaches more of its host or network than it was granted
- `a4s update` installs a program without a valid signature
- a secret value appears in a goal, an event, a log or a file that is not meant for it
- the event log can be changed without the hash chain or the anchor showing it

The security model also lists the [known gaps](docs/security.md#known-gaps).
