# Contributing

Bug reports, questions, corrections of the documents and patches are all welcome. a4s has a narrow goal:
running [AI agents and local models](docs/decisions/0009-agents-and-local-models-first.md) on a few servers without having to
trust them, with a control plane that one person can check. A change that makes something stronger or simpler fits. For
one that widens the scope, open an issue first, so that nobody works in vain.

## Report something

- **It does not work:** [open an issue](https://github.com/arcbjorn/a4s/issues/new/choose) with the smallest goal that
  shows it and what `a4s diagnose` says.
- **It is a security hole:** do not open an issue. See [SECURITY.md](SECURITY.md).
- **You do not understand something:** then the documents are wrong. That is worth an issue as well.

Leave out real hostnames, addresses, keys and account names. This repository is public: use `example.com`,
`203.0.113.0/24` and made-up names, also in tests and commit messages.

## Make a change

You need [Go](https://go.dev/dl/) 1.27 or later. Linux is only needed for tests with containers.

```bash
git clone https://github.com/arcbjorn/a4s && cd a4s
make check          # linters, documents, tests, and the history of the last release
```

- **Test what is refused** as well as what works.
- **A field that was written once is written the same way for good.** A history is checked by encoding it again.
  `make replay` finds out.
- **Write down what changes for somebody**: the documents, and [CHANGELOG.md](CHANGELOG.md) under the next version.
- **Commit** with [Conventional Commits](https://www.conventionalcommits.org), subjects of at most 50 characters, and
  one goal for each commit.

[Development](docs/development.md) has the tests that need a special machine and the style of the code. The
[codebase guide](docs/codebase.md) says where things are, and the [decision records](docs/decisions/README.md) why.

### Actions and trust boundaries

A change to what a node carries out, or to who may decide something, needs more. Read the
[control protocol](docs/control-protocol.md) and the [security model](docs/security.md), and say in the pull request:

- how the kernel checks the action without trusting whoever proposed it
- what makes a repetition harmless, and what is left after a crash in the middle
- which measurement proves the result
- how it is undone, or how it stays safely blocked
- which tests show that it is refused where it should be

## What happens then

The [maintainer](.github/CODEOWNERS) looks at every issue and pull request, decides what goes in, and says why if
something does not. CI has to be green: it installs a4s on new machines, loses one of them and rebuilds it, and runs
published Helm charts. Changes go out with the next [release](docs/releasing.md).

Everybody here follows the [code of conduct](CODE_OF_CONDUCT.md). Contributions are accepted under
[Apache-2.0](LICENSE), without any further agreement.
