# a4s

`a4s` is a control-plane experiment for replacing K3s with agentic
infrastructure. The name is provisional.

This is infrastructure controlled by agents. Workloads remain ordinary OCI
containers, services, jobs, databases, and gateways.

Agent workloads are one of those kinds, not the point of the system. The word
"agent" names two separate objects here: a **control agent** proposes typed
plans and holds infrastructure capabilities, while an **agent workload** is
scheduled cargo that proposes nothing and reaches the world through granted
tools. Their authority vocabularies are deliberately disjoint. See
[agent workloads](docs/agent-workloads.md).

## Thesis

Kubernetes reconciles a large graph of low-level resources with fixed
controllers. a4s starts from an operator goal and a stream of observed facts.
Specialized control agents propose bounded plans for placement, rollout,
networking, storage, security, and recovery. A deterministic kernel—not an
agent—checks and executes those plans.

<p align="center">
  <img src="docs/assets/architecture.svg" alt="a4s control flow: goal, policies, and observations feed control agents that propose bounded plans; a deterministic policy kernel simulates and checks them; approved plans become typed node capabilities executed against containerd, CNI, volumes, and the gateway; external evidence flows back into observations, and every transition is appended to a hash-chained event log." width="880">
</p>

Agents never receive ambient root or shell access. They can only propose typed
actions granted to their role. The kernel checks a complete proposal against
an observed world revision, hard constraints and approvals. The design calls
for idempotent execution and independent measurement of the outcome.

**Migration is on hold.** The [architecture verification](docs/architecture-verification.md)
found gaps in first launch, authorization during execution and evidence of
convergence. Use this build for development and disposable-host testing.

## What the spike proves

The current code implements both the control-plane contract and the first real
node-runtime boundary:

- `Goal`, `World`, `Agent`, `Proposal`, `Action`, `Policy`, and `Evidence`.
- A durable, hash-chained controller event log.
- Separate placement and network agents.
- Revision-bound proposals and stale-plan rejection.
- Capability grants per control agent.
- Whole-proposal simulation before mutation.
- Placement-label and capacity enforcement.
- Digest-pinned images and privileged-workload rejection.
- Explicit approval before public exposure.
- Execution evidence and separate allocation readiness probes.
- Ed25519-signed, node-bound action envelopes with short expiry.
- A durable node idempotency ledger that survives daemon restart.
- A Linux node adapter for containerd pull/create/start with digest checks,
  resource limits, no-new-privileges, empty capabilities, and namespaced
  cgroups. It brings a service back after a crash or a reboot without the
  server, with its network, volumes, secrets, and files.
- Nodes prove possession of their enrollment keys. Sessions support
  encryption, and actions require a trusted controller signature. Protect
  the connection because enrollment does not authenticate the server.
- An authenticated operator API. Each request carries a signed envelope bound
  to its method, path, and body. A process-local nonce ledger rejects repeats.
  The server needs a trusted base inventory to accept goals.
- Typed network policy, enforced with nftables in each container's own network
  before its process starts.
- Service directory generation, verified backup and restore of controller state, and controller key rotation
  without a fleet restart.
- Signed evidence binds a report to the node that produced it. A compromised
  node can still misreport its own observations.
- An audit chain anchored outside its own store, which detects wholesale
  replacement of a log whose internal chain still verifies.
- Routes through Caddy that lead to the copies serving now, count only while a
  request through them is answered, and survive a restart. Tailnet hosts answer
  the tailnet only.
- Scheduled jobs that run when they are due and are judged by their exit code,
  with retries and a deadline.
- Goals from a versioned Git repository, and canary weights.

Earlier revisions ran against live containerd on linux/amd64 and linux/arm64.
This one ran a service on linux/amd64 by hand, through a kill, restarts, and a
reboot, a site behind a real Caddy, scheduled jobs, and network policy. Then two
machines, with services that call each other, a broken network, and the loss and
return of one machine. See
[project status](docs/project-status.md) and [security](docs/security.md).

The example is an ordinary public web service and exercises only general
infrastructure primitives.

```bash
go test ./...
go run ./cmd/a4s validate --file examples/web-service.json
go run ./cmd/a4s simulate --file examples/web-service.json
```

An agent workload runs through the same loop, adding a budget reservation and a
tool-envelope grant before it starts:

```bash
go run ./cmd/a4s simulate --file examples/agent-workload.json
```

Expected reconciliation for the web service, with the actor column omitted. The
route is published only after a prober measures the allocation ready, and the
goal is met only after another gets an answer through the route:

```text
goal.accepted         operator
proposal.created      placement-agent
proposal.approved     policy-kernel
action.dispatched     pull_image
action.completed      pull_image
action.dispatched     create_allocation
action.completed      create_allocation
action.dispatched     attach_network
action.completed      attach_network
action.dispatched     start_allocation
action.completed      start_allocation
observation.recorded  allocation.ready
proposal.created      network-agent
proposal.approved     policy-kernel
action.dispatched     publish_zone
action.completed      publish_zone
action.dispatched     publish_route
action.completed      publish_route
observation.recorded  route.reachable
goal.achieved         verifier
```

See [the node runtime](docs/node-runtime.md) for the exact host boundary and the
Linux smoke test.

## Documentation

Start with the [documentation index](docs/index.md). The essential set is:

- [Project status](docs/project-status.md): exact implementation inventory and
  next milestone.
- [Getting started](docs/getting-started.md): build, test, simulation, and Linux
  requirements.
- [Architecture](docs/architecture.md): complete target design and K3s
  replacement map.
- [Control protocol](docs/control-protocol.md): current objects, actions,
  events, and signed envelopes.
- [Security model](docs/security.md): trust boundaries, threat model, and
  production blockers.
- [Codebase guide](docs/codebase.md): package ownership and extension paths.
- [Operations](docs/operations.md): disposable Linux-node runbook and recovery
  behavior.
- [Support matrix](docs/support-matrix.md): supported versions and platforms.
- [Upgrading](docs/upgrading.md): upgrade, key rotation, and rollback procedure.
- [Roadmap](docs/roadmap.md): ordered milestones and exit criteria.

## License

Apache-2.0. See [LICENSE](LICENSE).
