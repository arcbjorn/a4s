# Project instructions

These instructions apply to the entire a4s repository.

## Communication and commits

- Never use emojis in communication, code, logs, documentation, or commits
  unless explicitly requested.
- Use Conventional Commits.
- Keep commit subjects at 50 characters or fewer.
- Keep one granular goal per commit.
- Never commit secrets, private keys, real credentials, or sensitive host
  inventory.
- This repository is public. Real hostnames, addresses, account and project
  names, and reports about systems that somebody runs stay out of files and
  commit messages. Use `example.com`, `203.0.113.0/24` and made-up names.

## Purpose

- a4s is a simplified alternative to Kubernetes for a few self-hosted servers, with built-in support for AI agents on
  cloud and local models, see `docs/decisions/0011-general-orchestrator-with-agents.md`. Agents and all other workloads
  use the same mechanisms.
- An *agent* is an untrusted workload that a user runs. A *planner* (control agent in the code) is a built-in component
  that proposes plans. Keep the two apart in code and documentation.
- Follow `docs/style-guide.md` for documentation, field comments and CLI help.
- Document only what works. Mark features as missing, not enabled or untested until CI or a user has verified them.

## Architecture invariants

- Agents propose; they never mutate infrastructure directly.
- The deterministic kernel owns authentication, grants, policy, complete-plan
  simulation, and authorization.
- Executors expose typed capabilities and must not provide a generic shell.
- Verification comes from executor or independent probe evidence, never agent
  reasoning.
- Every proposal is bound to an exact observed world revision.
- Every mutating action has explicit idempotency and crash-recovery semantics.
- The `control` package should remain standard-library-only.
- Do not implement the Kubernetes API. The original one can stand in front of a4s, and `cluster`
  is a client between the two. Only `cmd/a4s-convert` and `cmd/a4s-kube` may import `kube` or
  `cluster`: nothing from `k8s.io` is linked into `a4s`, which runs as root on every node.
- Do not add model availability as a bootstrap or steady-state dependency.

Read `docs/security.md` and `docs/control-protocol.md` before changing action,
identity, approval, persistence, node execution, storage, network, or secret
behavior.

## Development workflow

- Add denial and failure tests alongside happy paths.
- Run `make check` before handoff, and `make race` for code changes.
- Cross-compile Linux node changes.
- A field of a goal or an event that was written once is written the same way for
  good: no new `omitempty`, no other name, no other place. `make replay` checks it.
- A field of a goal needs a comment that says to a user what it is. Run
  `make generate` after changing one.
- Update `docs/project-status.md`, `CHANGELOG.md` and affected documents in the same
  change. `docs/getting-started.md`, `docs/local-ai.md`, `docs/cloud-ai.md` and
  `docs/recovery.md` are run by CI.
- Keep all project paths relative to this repository root.

The complete workflow and extension checklists are in
`docs/development.md` and `docs/codebase.md`.
