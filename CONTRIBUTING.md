# Contributing

Thank you for looking into a4s. It is alpha software with a narrow goal: a small,
checkable control plane for a few servers. Changes that make one boundary stronger or
simpler are welcome. For anything that widens the scope, open an issue first.

## Set up

```bash
git clone https://github.com/arcbjorn/a4s && cd a4s
go test ./...
```

Go 1.26.12 or later is enough for most of it. Tests that need Linux privileges, Caddy,
containerd or sops are skipped without them; [development](docs/development.md) says how
to run those. Use a machine that you can lose.

## Before a pull request

```bash
gofmt -l .                       # prints nothing
go vet ./...
go test -race ./...
go vet -tags=architecture ./verification && go test -tags=architecture ./verification
./scripts/check-doc-links.sh
```

- Test what is refused as well as what works.
- Update the documents that the change touches, [CHANGELOG.md](CHANGELOG.md) included.
- Use [Conventional Commits](https://www.conventionalcommits.org) with subjects of at most
  50 characters, and one goal for each commit.

## Changes to actions and trust boundaries

Read the [control protocol](docs/control-protocol.md) and the
[security model](docs/security.md) first. Then say in the issue or the pull request:

- how the kernel checks the action without trusting whoever proposed it
- what makes a repetition harmless, and what is left after a crash in the middle
- which measurement proves the result
- how it is undone, or how it stays safely blocked
- which tests show that it is refused where it should be

The [decision records](docs/decisions/README.md) explain why things are as they are.

## This is a public repository

Leave out real hostnames, addresses, keys, account names and reports about systems that
somebody runs. Use `example.com`, `203.0.113.0/24` and made-up names.

## License

Contributions are accepted under [Apache-2.0](LICENSE).
