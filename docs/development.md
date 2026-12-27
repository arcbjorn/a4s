# Development guide

## Working principles

- Keep agents, authorization, mutation, and verification as separate roles.
- Prefer a small typed capability over a generic integration surface.
- Keep the deterministic kernel understandable without containerd or model
  knowledge.
- Treat every new action as a security-sensitive protocol change.
- Make progress in vertical slices that can be failure-tested end to end.
- Document current behavior separately from intended architecture.

Repository-local instructions also live in `AGENTS.md`.

## Toolchain

Go 1.27 is the minimum required by `go.mod`, because the Kubernetes libraries need it. CI and releases use Go 1.27.5,
pinned in `.go-version` and in the `toolchain` line of `go.mod`. Keep the two
equal. CI reads the pin directly and runs `govulncheck` against the Linux
build. The client tracks containerd 2.3 because that is the long-term
support series, until April 2028. Dependabot brings its patches and leaves the next series alone.

```bash
go version
go mod download
go mod verify
```

Do not silently lower the Go directive without compiling the Linux containerd
adapter against the selected dependency version.

## Before a change goes out

```bash
make check          # linters, documents, tests, design checks, the history of the last release
make race           # the same tests with the race detector, some minutes
```

| CI | Does | At hand |
| --- | --- | --- |
| tests | All tests, and the [design checks](#design-checks) | `make test` |
| race tests | The same with the race detector, and a tenth of the random stories | `make race` |
| linters | vet, staticcheck, shellcheck, gofmt | `make lint` |
| history of the last release | That release writes a history, and this source reads it. Every field of an event is compared | `make replay` |
| documents and examples | Links, pages that are made from the code, and every example in the simulator | `make docs` |
| isolated nftables check | Network policy with packets in a real kernel | `sudo ./scripts/check-nftables.sh` |
| install | [Getting started](getting-started.md) and [recovery](recovery.md) on new machines, command by command | `sudo ./scripts/test-install.sh PARTS install`, on a machine that you can lose |
| kubernetes | Apps of its own and published Helm charts, with real containers | `sudo ./scripts/test-kube.sh PARTS apps`, on such a machine as well |
| known vulnerabilities, codeql | Holes in what it uses, and in the code. The second only for pull requests and every night | `go run golang.org/x/vuln/cmd/govulncheck@latest ./...` |

`PARTS` is a directory with what a release has: `./scripts/get-parts.sh PARTS kube`.

**CI should answer in two or three minutes.** What takes longer runs side by side, by the week, or not at all. Each kind of
job has a cache of its own, see [`.github/actions/go`](../.github/actions/go/action.yml). A test that plays a story for
many seeds does it with `eachSeed`, on all processors.

### Design checks

`go test -tags=architecture ./verification` checks behavior that spans several packages: that what runs is what
the goal asked for, that a decision still holds when it is carried out, and that success is measured. The checks use
in-process executors and stand-ins for privileged host operations.

## Fuzzing the kernel

`architecture.md` commits to keeping the kernel small enough to reason about and
fuzz thoroughly. Run these when changing anything that parses untrusted input —
scenario validation, model output, approvals, evidence projection, or the event
store:

```bash
go test ./control/ -run XXX -fuzz FuzzApprovalVerification -fuzztime 60s
go test ./control/ -run XXX -fuzz FuzzScenarioValidation -fuzztime 60s
go test ./control/ -run XXX -fuzz FuzzModelDiagnosisDecode -fuzztime 60s
go test ./control/ -run XXX -fuzz FuzzProjection -fuzztime 60s
go test ./eventlog/ -run XXX -fuzz FuzzOpen -fuzztime 300s
```

Each target asserts an invariant rather than only checking for panics: that no
input authorizes without a valid signature, that a decoded diagnosis cannot name
something the world lacks, that validation never admits an unpinned image or a
zero budget ceiling, that projection never produces negative capacity or a
double-owned volume, and that no bytes at the event-log path open into a chain
that fails to verify. A decoder that survived arbitrary input by accepting it
would pass a crash-only fuzz test while being exactly the bug worth finding.

`FuzzOpen` writes a file and opens SQLite per iteration, so it runs far slower
than the in-memory targets; give it a longer window.

CI does not fuzz. A short window re-explores ground the committed corpora already
cover, and it cost five minutes of every push for findings that came from long
runs instead. Fuzz locally when changing a parser or an authorization path, using
the windows above or longer.

What CI does run is the seed corpora: `go test ./...` executes each target against
its committed inputs in milliseconds, which is what catches a regression on an
input already known to be interesting.

Commit any crasher you find. A reproducer under `testdata/fuzz/` becomes a
permanent test case, so the same bug cannot return unnoticed.

Also run the simulation when changing control behavior:

```bash
go run ./cmd/a4s validate --file examples/web-service.json
go run ./cmd/a4s simulate --file examples/web-service.json
```

Use a disposable Linux host for any test that invokes a real containerd socket,
CNI, nftables, volume tool, or gateway.

## Go style

- Run `gofmt`; do not manually align Go syntax.
- Keep packages focused and dependency direction explicit.
- Wrap errors with operation and target context using `%w`.
- Prefer injected interfaces around privileged or nondeterministic boundaries.
- Keep time injectable where expiry or reconciliation behavior is tested.
- Avoid global mutable state.
- Reject malformed or unsupported inputs explicitly.
- Preserve deterministic iteration when proposal order affects events or tests.
- Comment security invariants and non-obvious crash behavior, not ordinary
  syntax.

The `control` package should remain standard-library-only. Runtime and transport
dependencies belong in adapter packages.

## Test expectations

Every behavior change needs both its happy path and the nearest authority or
failure boundary.

Examples:

| Change | Minimum tests |
|---|---|
| Agent proposal | convergence, no-op, blocked capacity/constraint |
| Kernel policy | allowed case and explicit denial |
| Action dependency | valid order and unsatisfied dependency |
| Envelope field | signed acceptance, tamper rejection, boundary time |
| Idempotency | first execution, exact repeat, conflicting reuse, restart |
| Runtime action | fake-backend contract, invalid inputs, backend failure |
| Persistence | reopen, corruption, sequence conflict, permissions |
| Linux adapter | cross-compile plus disposable-host smoke test |

Use `t.TempDir()` for files. Tests must not depend on the developer's
containerd, home directory, network, or wall clock unless they are explicitly
isolated integration tests.

## Dependency changes

For any direct dependency change:

1. Read the upstream release and security notes.
2. Update the smallest direct requirement.
3. Run `go mod tidy` and inspect both `go.mod` and `go.sum`.
4. Run the native race suite and Linux cross-build.
5. Compare Linux binary size and new transitive dependency categories.
6. Update project status and getting-started requirements.
7. Run a live disposable-node test when containerd behavior changes.

Do not use `go get -u ./...` as an unreviewed bulk upgrade.

### The Kubernetes libraries

`k8s.io/api` and `k8s.io/apimachinery` follow the releases of Kubernetes. Keep both at the same version
and update them together. `TestEveryFieldIsReadOrRefused` then fails for a new field that passes
without a word: translate it, or list it there with the reason why it does not matter. Fuzz the round
trips after that, and after every change in `kube`:

```bash
go test ./kube -run XXX -fuzz FuzzGoalsComeBack -fuzztime 60s
go test ./kube -run XXX -fuzz FuzzObjectsComeBack -fuzztime 60s
```

A real API server finds what the types do not say. With access to one, this changes nothing there:

```bash
a4s convert --to kubernetes --file goals/ | kubectl apply --server-side --dry-run=server -f -
```

## Documentation expectations

Documentation is part of the protocol. Update it in the same change when
behavior changes. Keep these labels precise:

- “Implemented” means executable code exists and unit/contract tests pass.
- “Cross-compiled” means the Linux code type-checks and links but has not run.
- “Simulated” means only the memory executor supplies the behavior.
- “Planned” means architecture only.
- “Production-ready” must not be used until the security blockers are closed
  and recovery is tested.

Use relative links inside the project; CI checks that they resolve.

## Commit and review conventions

- Use Conventional Commits: `feat:`, `fix:`, `docs:`, `refactor:`, `test:`,
  `build:`, or `chore:`.
- Keep the subject at 50 characters or fewer.
- One granular goal per commit.
- Never commit raw secrets, private keys, real credentials, or sensitive host
  inventory. The repository is public: no real hostnames, addresses or names, and
  no reports about systems that somebody runs.
- Do not use emojis in communication, code, logs, documentation, or commits.

Security-sensitive changes should call out:

- Trust boundary affected.
- New authority granted.
- Failure and replay semantics.
- Evidence used to establish success.
- Tests that prove denial as well as success.

## Branch and release posture

The current version is `0.5.0-dev` and the API is v1alpha1.

- Version, commit, and build date are injected at link time. A plain
  `go build` still self-identifies from the toolchain's VCS stamps.
- `scripts/build-release.sh <version>` builds for linux/darwin on amd64/arm64 from a clean
  tree, the same bytes wherever it runs. `scripts/release.sh` signs that and pushes the tag,
  and the workflow of the tag publishes it. See [releasing](releasing.md).
- Supported versions and platforms: [support matrix](support-matrix.md).
- Upgrade and rollback procedure: [upgrading](upgrading.md).

## Keeping the project self-contained

Do not introduce imports, scripts, fixtures, or docs that require files above
the repository root. If a useful integration belongs to another infrastructure
repository, keep it there or represent it here as a generic example.

`scripts/links` runs in CI and fails on a relative link that is
broken or that escapes the repository root, so this property is checked rather
than reviewed.
