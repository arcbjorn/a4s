# Contributing

Bug reports, questions, corrections and patches are welcome. a4s is a [simplified alternative to Kubernetes with
built-in support for AI agents](docs/decisions/0011-general-orchestrator-with-agents.md), for a few servers and with a
control plane that one person can review. Open an issue before you work on a change that widens this scope.

## Report a problem

| Problem | Where |
| --- | --- |
| Something does not work | [Open an issue](https://github.com/arcbjorn/a4s/issues/new/choose) with the smallest goal that reproduces it, the output of `a4s diagnose GOAL` and of `a4s version --json` |
| Vulnerability | [Report it privately](SECURITY.md). Do not open an issue |
| The documentation is unclear or wrong | Open an issue |

This repository is public. Leave out real hostnames, addresses, account names and keys, also in tests and commit
messages. Use `example.com`, `203.0.113.0/24` and invented names.

## Submit a change

You need [Go](https://go.dev/dl/) 1.27 or later. Only tests with containers need Linux.

```bash
git clone https://github.com/arcbjorn/a4s && cd a4s
make check
```

1. Test what is rejected as well as what works.
2. Never change how a released field is encoded. The event log is verified by encoding it again, and `make replay`
   checks this.
3. Update the documents in the same change, following the [style guide](docs/style-guide.md). Add user-visible changes
   to the next version in [CHANGELOG.md](CHANGELOG.md).
4. Commit one logical change at a time, with [Conventional Commits](https://www.conventionalcommits.org) and subjects of
   at most 50 characters.
5. Open a pull request. All CI checks must pass.

[Development](docs/development.md) describes all checks and the code conventions, the
[codebase guide](docs/codebase.md) where things are, and the [decision records](docs/decisions/README.md) why.

### Changes to actions or trust boundaries

If a change affects what a node executes or who can authorize something, read the
[control protocol](docs/control-protocol.md) and the [security model](docs/security.md) first. State in the pull
request:

- which authority it adds, and how the kernel verifies the action without trusting the planner
- what makes a repeated action harmless, and what remains after a crash in the middle
- which measurement proves the result
- how it is rolled back, or how it stays safely blocked
- which tests prove that it is rejected where it must be

## Review and release

The [maintainer](.github/CODEOWNERS) reviews every issue and pull request, and gives a reason when declining one.
Accepted changes ship with the next [release](docs/releasing.md).

The [code of conduct](CODE_OF_CONDUCT.md) applies everywhere in the project. Contributions are accepted under
[Apache-2.0](LICENSE), without a contributor agreement.
