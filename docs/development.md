# Development

Set-up, checks and conventions for changes to a4s. [Contributing](../CONTRIBUTING.md) covers how to submit a change, and
the [codebase guide](codebase.md) where the code is.

## Set up

You need Go 1.27 or later. `.go-version` pins the patch level that CI and releases use. `make lint` skips `shellcheck`
if it is not installed, and CI does not.

```bash
make build                                              # programs in build/
go run ./cmd/a4s simulate examples/local-agent.json     # real planners and kernel, no containers
```

## Run the checks

```bash
make check          # required before every pull request
make race           # required for code changes, takes some minutes
```

`make check` runs `make lint`, `make docs`, `make test` and `make replay`.

| CI job | Checks | Run locally |
| --- | --- | --- |
| documents and examples | Links, generated pages, whitespace, and every scenario in `examples/` in the simulator | `make docs`, and `go run ./cmd/a4s simulate FILE` |
| tests | All tests and the [design checks](#design-checks) | `make test` |
| race tests | The same with the race detector and a tenth of the random seeds, in two jobs | `make race`, and `go test -race -tags=architecture ./verification` |
| linters | `gofmt`, `go vet`, `staticcheck`, `shellcheck`, tidy modules | `make lint`, and `go mod verify && go mod tidy -diff` |
| linux builds and firewall rules | `a4s` links no Kubernetes package. All programs build for amd64 and arm64. Network policy and host firewall rules with real packets | `GOOS=linux GOARCH=arm64 CGO_ENABLED=0 go build -o /dev/null ./cmd/a4s`, and `./scripts/check-nftables.sh` as root or with Docker |
| last release and known vulnerabilities | This source reads an event log of the last release and encodes it identically. No reachable vulnerabilities in dependencies and the Go toolchain | `make replay`, and `go run golang.org/x/vuln/cmd/govulncheck@v1.11.0 ./...` |
| install, kubernetes | Installation, tutorials, recovery, GPU assignment, manifests and Helm charts | [On a disposable host](#tests-on-a-disposable-host) |
| codeql | Security analysis, for pull requests, nightly, and after a change to its workflow. Maintainers see the results on the Security tab | CI only |

A change that affects only documents runs only the first job, and the install workflow if it changes
`getting-started.md`, `local-ai.md` or `cloud-ai.md`. For a pull request, the kubernetes workflow runs only if the
change can affect charts. The install and kubernetes workflows also run weekly.

Keep every job below 90 seconds:

- Wait for a condition, not for a fixed time.
- Run independent checks at the same time, and split a job that takes longer than the others.
- Give jobs that build one program their own cache kind in `.github/actions/go`. Restoring a large cache takes longer
  than most tests.

### Design checks

```bash
go test -tags=architecture ./verification
```

These tests check behavior that spans packages: the running workload matches its goal, a decision is still valid when it
is carried out, and success is measured. They use in-process executors and fakes for privileged host operations.

### Tests on a disposable host

These scripts install a4s and remove it again, with all data. Do not run them on a host that you need.

```bash
./scripts/get-parts.sh parts kube
sudo ./scripts/test-install.sh parts install
sudo ./scripts/test-kube.sh parts apps
```

| Command | Tests |
| --- | --- |
| `test-install.sh parts install` | Executes `getting-started.md` |
| `test-install.sh parts agent` | Executes `local-ai.md` with a real model on the CPU |
| `test-install.sh parts cloud` | Executes `cloud-ai.md` with a key that the provider rejects |
| `test-install.sh parts gpu` | GPU assignment, with kernel devices in place of GPUs |
| `test-install.sh parts recover` | Loses the host and restores it from an archive. Needs `age-keygen` |
| `test-kube.sh parts apps` | Manifests that cover the supported fields |
| `test-kube.sh parts sets` | A StatefulSet with three pods and claims, and a DaemonSet |
| `test-kube.sh parts operators cert-manager` | The operator issues a certificate, webhooks, tokens and their permissions |
| `test-kube.sh parts operators cloudnative-pg` | A PostgreSQL cluster of the operator, with a failover |
| `test-kube.sh parts charts NAME...` | Published Helm charts. Needs `helm` |

### Tests with external programs

`go test` skips these unless the variable is set. CI does not run them.

| Variable | Value | Package |
| --- | --- | --- |
| `A4S_CADDY_TEST` | Path of a Caddy binary, on a host that serves nothing | `node` |
| `A4S_CADDY` | Path of a Caddy binary | `update` |
| `A4S_SOPS_TEST` | Path of a sops binary, 3.12 or later | `node` |
| `A4S_LAB`, `A4S_LAB_RUN` | A kubeconfig, and the command to run against that API server | `cluster` |

`A4S_CHECK_SHARED_WORLD=1` makes any test fail if code writes to the world that all readers share. CI sets it. To
change a world, call `Clone` first.

### Scale

```bash
NODES=30 GOALS=500 go test ./server -run - -bench Cluster -benchtime 200x
```

This reports the time for one look at an idle workload, for a look at all of them (`s/round`), for a deployment and for
a restart, with simulated nodes.

### Fuzzing

CI runs the seed inputs only. Fuzz locally after a change to a parser, validation, authorization or projection:

```bash
go test ./control -run '^$' -fuzz FuzzProjection -fuzztime 60s
```

| Package | Targets | Time |
| --- | --- | --- |
| `control` | `FuzzApprovalVerification`, `FuzzScenarioValidation`, `FuzzModelDiagnosisDecode`, `FuzzProjection` | 60 s each |
| `eventlog` | `FuzzOpen`, which opens SQLite for every input | 300 s |
| `kube` | `FuzzGoalsComeBack`, `FuzzObjectsComeBack`, `FuzzShort`, `FuzzEscape` | 60 s each |

A target asserts an invariant, not only the absence of a panic. Commit every failing input that Go writes to
`testdata/fuzz/`.

## Write tests

Test the success and the nearest rejection or failure of every change.

| Change | Minimum tests |
| --- | --- |
| Planner | Convergence, nothing to do, blocked by capacity or constraint |
| Kernel policy | Allowed and denied |
| Action order | Valid order, unmet dependency |
| Envelope field | Accepted, tampered, at the time limit |
| Idempotency | First run, exact repeat, conflicting reuse, restart |
| Runtime action | Fake backend, invalid input, backend failure |
| Persistence | Reopen, corruption, sequence conflict, file permissions |
| Linux adapter | Cross-build, and a run on a disposable host |

- Use `t.TempDir()`. A test must not depend on the network, the home directory, a running containerd or the clock.
- Use `eachSeed` for tests with many random seeds. It runs them in parallel, and a tenth of them with `-short`.

## Write code

- `control` uses the standard library only. See the [dependency rules](codebase.md#dependency-rules).
- Wrap errors with the operation and its target, using `%w`.
- Inject interfaces at privileged or nondeterministic boundaries, including time.
- Iterate in a fixed order where order affects proposals, events or tests.
- Reject malformed and unsupported input by name. Never ignore it.
- Comment security invariants and crash behavior, not syntax.
- Do not reference files outside the repository.

## Change dependencies

1. Read the release and security notes, and update one direct requirement. Do not use `go get -u ./...`.
2. Run `go mod tidy`, and review `go.mod` and `go.sum`.
3. Run `make check`, `make race` and the Linux cross-build. Compare the size of the `a4s` binary.
4. Update the [support matrix](support-matrix.md).

| Dependency | Rule |
| --- | --- |
| Go | Change `.go-version` and the `toolchain` line of `go.mod` together. The Kubernetes libraries set the minimum |
| containerd client | Stays on 2.3, the long-term support series. Dependabot proposes patches only. Test on a disposable host |
| `k8s.io/*` | Same version for all. A new field that is silently ignored fails `TestEveryFieldIsReadOrRefused`: translate it, or list it there with a reason. Then fuzz `kube` |
| Programs that a4s installs | Pinned in `release/parts.json`, see [releasing](releasing.md#update-a-bundled-program) |

After a change in `kube`, validate converted objects against a real API server. This changes nothing there:

```bash
a4s convert --to kubernetes --file goals/ | kubectl apply --server-side --dry-run=server -f -
```

## Write documentation

Update documents in the same change, and follow the [style guide](style-guide.md). Run `make generate` after changing a
goal field or its comment: it writes the [goal reference](goal-reference.md) and the JSON schema.
