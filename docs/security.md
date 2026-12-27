# Security model

This document defines the intended trust boundaries and records which controls
exist today. a4s is not production-ready. Treat every item under “required
before production” as a blocker, not optional hardening.

## Security objective

Allow untrusted or fallible control agents to reason about infrastructure
without giving them direct authority over hosts, runtimes, networks, storage,
or secrets.

The central rule is:

```text
agent output is untrusted proposal data
```

Only deterministic code may convert a proposal into a signed, typed node
capability, and only a node executor may invoke privileged host APIs.

## Protected assets

- Host root and containerd socket access.
- Controller signing keys and node identity keys.
- Goal, approval, and policy authenticity.
- Event-log integrity and availability.
- Node idempotency ledger integrity.
- Workload image provenance and OCI configuration.
- Service exposure and network policy.
- Stateful ownership, volumes, snapshots, and backups.
- Secret values and secret-backend credentials.
- Evidence authenticity and freshness.
- Control-plane and node availability.

## Threat actors and failures

The design assumes any of these can occur:

- A model-backed agent is prompt-injected, hallucinates, or acts adversarially.
- A deterministic agent contains a bug.
- An agent lies about its identity, capabilities, reasoning, or success.
- A stale proposal races a newer world revision.
- A client tries to embed an approval in a goal.
- A network peer replays, delays, modifies, or redirects an action.
- A node process crashes after mutation but before recording completion.
- An image or registry is compromised.
- A container attempts privilege escalation or host escape.
- A local user tampers with the event log or node ledger.
- Controller and node clocks differ.
- A node or controller signing key is stolen.
- An unavailable node is mistaken for an empty node, duplicating durable state.
- Secret values leak through prompts, reasoning, events, logs, or evidence.

The current implementation addresses agent authority, stale plans, concurrent
mutation of one target, signed node actions, replay, node identity, optional session
encryption and a baseline OCI profile. It does not yet address a
compromised node or controller.

## Trust boundaries

![An operator defines the researcher’s network policy. A control planner proposes the steps. The kernel checks grants and the current world, then the node verifies the signed actions and installs the rules before the workload starts. Only the model in this example has access to the host GPU driver. The researcher cannot change its own permissions.](assets/trust-boundaries.svg)

### Agents

Agents are never trusted, even when compiled into the server. Their process,
model, prompt, explanation, and declared descriptor do not authorize actions.
They receive observations, not runtime credentials.

### Agent workloads

An agent workload is untrusted cargo, not a control-plane actor. It holds no
`ActionKind` grants and has no vocabulary for proposing infrastructure changes,
so a compromised agent workload cannot escalate into the control plane. Its
authority is exactly the `ToolGrant` envelope the kernel installed before it
started, and it cannot widen that at runtime.

Two properties carry the boundary:

- Envelopes are stored per allocation on the node. A runtime asks the node what
  it may call rather than deciding for itself, and there is no path from one
  allocation's query to another's grants. Context leakage between agents comes
  from shared runtime state rather than a shared kernel namespace, which is why
  credentials, workspaces, and envelopes are per instance.
- A mutating tool acts outside a4s, where no compensation, lease, or event log
  reaches. Mutating envelopes therefore require a separately authenticated
  `agent-mutating-tools` approval rather than an agent's judgement.

Budget ceilings are a safety control, not a cost feature: an unbounded agent is
an unbounded actor. The kernel refuses a workload whose ceilings are absent or
zero, and refuses to start one that has already exhausted its budget.

### The workload-facing runtime API

Every other node surface talks to the control plane, which is authenticated and
trusted. `a4s.agent/v1` talks to the agent, which is neither. It is the only
place in a4s where an untrusted party initiates a request, so it is the boundary
most worth attacking.

Three properties hold it:

- **Identity is issued, not asserted.** The node mints a per-allocation token at
  creation and resolves it before any handler runs. No endpoint accepts an
  allocation id, so an agent has no way to name another instance's budget,
  envelope, or task slot. Without this, every per-allocation control in this
  document would be bypassable by claiming a different identity.
- **It is not reachable off-host.** A Unix socket, never a port. A per-instance
  credential on a TCP listener would become a cluster-wide attack surface.
- **The token is treated as material.** Owner-readable file, not an environment
  variable, since env vars surface in process listings and crash dumps.
  Re-issuing invalidates the previous token; deleting an allocation revokes it,
  so a credential never outlives its workload.

Requests carrying unknown fields are refused rather than ignored, and bodies are
size-bounded so an untrusted caller cannot exhaust node memory without spending
a token.

### Kernel

The kernel is trusted to authenticate the agent identity supplied by its caller,
apply kernel-owned grants, reject stale proposals, simulate the complete plan,
and enforce deterministic policy. The kernel accepts an `AgentDescriptor` from
the engine, which is sound only because every agent runs in process. An
out-of-process agent must have its descriptor derived from an authenticated
session rather than taken from request JSON.

### Node

The node trusts locally installed controller public keys and the containerd
socket. It rejects invalid envelopes before runtime dispatch. A node compromise
therefore exposes that node's workloads and locally available credentials. It
must not automatically grant authority over other nodes or controller signing
keys.

### Data-plane tools

containerd, runc, CNI, nftables, volume tools, and gateways are privileged
implementation mechanisms. Their full APIs must not cross into agent action
schemas. Each a4s adapter exposes a smaller contract.

## Implemented controls

### Proposal authorization

- Agent ID equality with the authenticated descriptor.
- Kernel-owned action grants by stable agent ID.
- Exact goal ID and world revision.
- Maximum eight actions per proposal.
- Unique nonempty action IDs and ordered dependencies.
- Full-plan simulation before the first real action.
- Goal equality for image, workload, resources, route, and exposure.
- Node health, label, allowed-node, capacity, and replica-index checks.
- Explicit public-route approval.
- Privileged workload rejection. Deleting a stateful allocation requires
  a `destroy-stateful` grant.
- Failure-domain ceilings, so an agent cannot satisfy a replica count while
  leaving the workload one reboot from an outage.
- A cluster-wide disruption budget and a one-domain-at-a-time rule, so many
  individually legal proposals cannot add up to an outage nobody authorized.
- Per-target failure backoff, so a goal that cannot converge stops re-proposing
  the same placement every round. Removal is never blocked by it.
- Cluster ceilings on compute, allocation count, and agent spend.
- Image provenance, when `RequireSignedImages` is set: a build signer's
  attestation bound to the exact digest, verified before a pull is authorized.
  An attestation that is supplied is verified whether or not policy demands one.

### Node envelope

- Ed25519 signature over the exact transmitted envelope bytes. The signature is
  verified before the payload is decoded, so the node never interprets
  unauthenticated input and the signature does not depend on encoder stability.
- Unknown fields and trailing content in a signed envelope are rejected, so a
  node never executes an envelope it did not fully understand.
- Exact local node target.
- Known key ID.
- Five-minute maximum validity and strict expiration.
- Thirty-second future-clock tolerance.
- Action/envelope node consistency.
- SHA-256 digest of the authorized work used for idempotency conflict detection,
  so a retry with fresh timestamps is recognized while a key reused for
  different work is refused.
- A local lease check rejects a different lease on a held target until
  envelope expiry, except for the same goal's next plan and for a node's next
  names or rules, each built on a newer world revision. The table is
  process-local.

### Node enrollment

- A node proves possession of its enrolled Ed25519 key over a server-chosen
  32-byte nonce before any capability is issued to it.
- The proof must name the same identity as the opening hello.
- Refusals are generic on the wire, so an unenrolled peer cannot enumerate valid
  node identities by probing.
- The server proves first that it holds a signing key the node trusts already. Its
  signature covers both ephemeral keys and the nonce, so it is good for one
  connection only, and nobody on the path can read or change what follows.
- A node offers no other handshake. A server also takes the older one, in which it
  proves nothing, from nodes that have not been updated.
- A node that has served a controller of a later epoch refuses an earlier one and
  tells it so under its own signature. See
  [controller epochs](control-protocol.md#controller-epochs).
- Handshakes are deadline-bounded and limited to 16 KiB per direction.
- Post-enrollment JSON requests and replies are each bounded to 4 MiB across
  transport records, before decoding.

Both peers offer ephemeral X25519 shares, and each signs both of them. Each
action carries a controller signature as well. Sessions are encrypted with
ChaCha20-Poly1305, with directional keys and a sequence number per record.

The shares are ephemeral, so recording a session today and compromising a node
identity key tomorrow does not reveal what was said. That is deliberately
different from the sealed-secret path, which uses long-lived identity keys
because material must survive to be decrypted later.

Only a node of a very old version connects without encryption, and only to a
server that was started with `--require-encryption=false`.

### Evidence and world integrity

- Evidence is the only input that advances the world projection. No executor,
  agent, or action mutates world state directly.
- Projection is pure and never mutates the authoritative world in place, so a
  rejected projection cannot leave state half-updated.
- Projection is idempotent for replayed evidence, so an action repeated after a
  crash between host mutation and result recording does not double-count node
  capacity or duplicate allocations.
- Readiness is separated from execution. An executor may report
  `allocation.running`; only a prober may report `allocation.ready`. The
  component that started a workload cannot declare it healthy.
- Unknown evidence kinds are rejected rather than ignored.
- Readiness observations expire. An allocation whose readiness measurement has
  aged out stops counting toward a goal, so a dead workload cannot keep looking
  healthy on the strength of an old probe.
- A probe that cannot complete produces no evidence rather than a false
  negative. "Could not measure" and "measured as unhealthy" stay distinct.
- The node stamps its own identity and observation time onto evidence a runtime
  adapter produces.

Evidence is signed by the reporting node's own identity key, the same key it
proves possession of at enrollment, and verified before it reaches the world
projection. The signature is detached and covers the serialized evidence, so a
field edited in transit fails verification rather than being projected.

Two checks carry this boundary, and only together:

- The signature must verify against an enrolled node's public key, which is what
  keeps an unenrolled peer out.
- The signer must be the node the evidence claims observed it. Without this,
  any enrolled node could attest to another's observations, which is precisely
  the impersonation the attestation exists to prevent.

An attestation also expires. Replay protection on an action envelope does not
cover evidence, which travels the other way, so a captured attestation stops
being accepted once it is older than the configured window.

`--require-attestation` refuses unattested evidence outright. Without it the
control plane falls back to trusting the authenticated channel, which cannot
establish which node made a measurement.

### Node autonomy limits

The node keeps a durable record of server-authorized intent so workloads survive
a control-plane outage. That autonomy is deliberately narrow:

- The node restarts only allocations the server already authorized to run.
- It never creates a workload, changes an image, or alters resources on its own.
- An allocation the server stopped is not restarted, so the data plane cannot
  override control-plane intent.
- Restarts are bounded by a crash-loop budget, so a broken workload becomes
  visible instead of being hidden behind an endless restart loop.
- Orphaned containers are reported, never deleted automatically, because
  deletion is an authorized action rather than a cleanup detail. A copy that was
  replaced while its node was away is removed by a signed `remove_abandoned`
  naming that node.
- A node that is cut off keeps running what it was authorized to run, with the
  secrets, tools and network access it already has. Replacing its work elsewhere
  does not revoke them. If the machine may be compromised, rotate its secrets and
  isolate it from the network.

### Replay and crash behavior

- Successful results are appended to a mode-`0600` ledger and synced.
- Same key and same envelope returns prior evidence without execution.
- Same key and different envelope is rejected.
- Pull, create, and start also detect safe repeat conditions at containerd.
- Controller intent is persisted before executor invocation.

### Container baseline

- Immutable SHA-256 image reference required.
- Pulled target digest must equal requested digest.
- CPU, memory, and PID limits.
- Empty Linux capability set, but for those that a workload with containers was granted.
- `noNewPrivileges`.
- A workload with containers names who each of them runs as, and has a read-only root unless it
  says otherwise. One in the short form still runs as its image says, which can be root.
- Namespaced cgroup.
- No device of the host, but for the [GPUs](gpus.md) that the server chose. Those have to be in the
  inventory of the server and in `--gpus` of the node, and what comes with them is what the files of the vendor
  say. The files have to belong to root and be writable for nobody else, since hooks in them run as root. A
  container with a GPU reaches the driver in the kernel of the host.
- Existing containers require a4s ownership, workload, and image labels.
- Allocation log path is constrained beneath the configured directory.

These controls do not prove image trust, application safety, or host isolation.

### More than the baseline

A workload with containers can ask for uid 0, for one of nine capabilities, or for a directory of
the node. Two parties have to allow it, and neither of them is whoever wrote the goal:

- The server's `--workload-policy` names the goal and the workload. It is checked at submission and
  for every plan that makes or starts a copy.
- The node's `--container-ceiling` bounds what any container gets there, whatever the server says.

Both allow nothing when they are not set. A path of the node that is a symbolic link, or leads
through one, is refused when the container is built. A directory that is, or has in it, something
of the kernel, of containerd or of a4s cannot be granted. That goes for its parents too: `/run`
would hand out every secret of the node.

| Refused | What it prevents |
|---|---|
| No numeric user, or uid 0 without a grant | Root in a container reaching the host |
| A capability without a grant | `DAC_READ_SEARCH` reads every file |
| A path of the node without a grant, or through a link | Reading or changing the host |
| A probe that runs a command | A shell under another name |
| A secret nobody declared, or a value that looks like one | Leaks through history |
| A volume of another workload that does not name this one | Reading somebody else's data |
| An action or an answer about another copy | Acting on what has been replaced |
| A second attempt at an init step whose end is not known | A migration that runs twice |
| A field that nothing carries out | Configuration that is silently ignored |

### Goals from Kubernetes objects

`a4s convert` runs where somebody works, with no key and no connection. Its input counts as
written by somebody else: names and fields are checked strictly, the values of Secrets are
dropped while reading, and an object can bring a whole goal along in the annotation `a4s.io/goal`. What
comes out has no more authority than any other file. It is submitted by an operator or read from
the repository, and policy, grants, approvals and the ceiling of the node decide as always.

On the way to Kubernetes, whatever keeps somebody out is never left out quietly: a route with a
login or with blocked requests is refused, and one for the tailnet becomes no Ingress.

### The Kubernetes API in front

The [add-on](kubernetes-api.md) is a second way for goals to arrive, with an operator key of its own that can be
revoked by itself. The kernel judges these goals like all others. What changes is who asks: everybody whom that
API lets write a workload. Its admins are operators of a4s in effect, within the grants of the workload
policy, and grants for `*` leave nothing for that policy to decide. They cannot sign approvals.

`a4s-kube` sees the values of Secrets, encrypts them for the node, and keeps a digest of each to know when one
has changed. It answers the API for logs, on loopback, and only a client with a certificate of that API. It
runs no commands in containers and has no way to.

## Approval security

An approval is a separate control object because the entity requesting an
outcome must not authorize its own elevated risk. In the simulation, approval
records appear in the starting world for convenience.

Approvals are now signed operator decisions rather than starting-world fields.
`SignApproval` produces an Ed25519-signed grant; `VerifyApproval` is the only
way one becomes authority. An agent has no path to either: it holds no operator
key, and a proposal carries no signature field to smuggle one in.

What is implemented:

- **Authenticated principal.** A grant names its issuer and the key that signed
  it, both inside the signed bytes. The key id must match the key that actually
  signed, so a grant cannot be re-signed by one operator while attributing
  itself to another.
- **Closed scope set.** `ApprovalScopes` enumerates the seven decisions the
  kernel gates on. A free-form scope would let a goal or an importer invent an
  authorization the kernel never asked for, and a typo would silently grant
  nothing while appearing to grant something. The projection re-checks the scope
  on replay, so an ungated scope cannot be reintroduced through the log.
- **Mandatory expiry.** Every grant records issuance and expiry, bounded by
  `MaxApprovalLifetime`. An unbounded grant becomes standing permission nobody
  remembers issuing. `hasApproval` checks expiry against the world's observation
  time, so authorization is evaluated deterministically alongside every other
  policy check.
- **Bound to one version of the goal.** The generation is inside the signed bytes. An approval
  is somebody's judgement of what they saw, so it does not carry over to what the goal says next.
- **Recorded revision and reason.** The grant carries the world revision the
  operator saw and their own words. The revision is advisory — refusing on drift
  would make approvals unusable on a live cluster — but it is what makes a later
  review meaningful.
- **Authenticated revocation.** Withdrawing a grant is as consequential as
  issuing one, so it requires the same signature. A revoked grant is kept rather
  than deleted: an operator reviewing history needs to see that a grant existed
  and was withdrawn, not an absence that looks like it was never issued.
- **No signature in the log.** Evidence records that an approval was accepted
  and by whom. Storing the signed bytes would put a replayable authorization
  into a file meant to be readable.

Remaining: a server with no configured operator keys refuses every approval,
which is the correct default but means key distribution is still manual.

## Key management requirements

The current node loads one base64 Ed25519 public key. Production key management
must add:

- Controller private keys outside agent context and ordinary event payloads.
- Node-specific trust roots or tightly scoped signing intermediates.
- Explicit key IDs, activation windows, overlap, and revocation.
- Secure initial node enrollment.
- Hardware-backed storage when justified.
- Audit events for trust-set changes.
- Recovery procedure for controller-key loss and compromise.
- Evidence signing by node identity distinct from controller action signing.

Do not add a CLI that casually prints private keys or accepts them through
command-line arguments. Command lines, shell history, and process listings are
not key stores.

## Audit integrity

The event file hash chain detects modification, insertion, and reordering from
the first locally available record. It does not by itself detect:

- Truncating valid records from the end.
- Replacing the entire file with an older valid copy.
- A privileged attacker rewriting the file and every subsequent hash.
- A compromised process emitting false-but-well-formed events.

Before relying on it for security audit, periodically sign or publish the
latest hash to an independent location, protect backup retention, and separate
audit-reader from audit-writer authority.

## Secrets policy

Secret values must never appear in:

- Goals or objectives.
- Agent prompts or reasoning.
- Proposals or actions.
- World observations.
- Evidence maps.
- Events, log messages, filenames, or labels.
- Container command-line arguments when avoidable.
- A goal's `env`, `args`, `command`, or `files`. The event log keeps goals in
  plain text forever, and containerd keeps the environment on disk. Validation
  refuses the obvious cases, which catches mistakes and not intent.

This is implemented. `SecretRef` carries a name, version, mount path, and the names of
keys and variables, and has no field capable of holding a value: a struct with nowhere to
put a secret cannot leak one however it is serialized, logged, or handed to a model.

Values are in files that sops encrypted with age, a format and two programs that others
maintain and review. A4s adds nothing of its own to the encryption:

- Each node makes its own age key at its first start and never sends it anywhere. The key
  is a post-quantum one, because an encrypted file in git can be copied today and opened
  in twenty years. Encrypt each file for the nodes that run the workload and for one
  recovery key that is kept offline.
- The server stores the encrypted files and passes them on, and has no key for any of
  them. Whoever takes over the server or a standby gets no value out of them.
- A goal pins the digest of the file. This matters: sops proves that a file was not
  changed, not who made it, and anybody who has a node's public key can make one. So the
  authority over a secret is the authority over the goal.
- `a4s secret`, the server, and git ingestion refuse a file that sops did not encrypt.
  The CLI does so before anything is sent. A file in plain text that was already committed
  is reported and not used, but it is in the history of git then, and has to be treated as
  lost.
- sops runs on the node with an empty environment but for the path of the key, and in a
  network namespace without a network. A file can name a key service at any address, and
  sops would ask it.
- An error names the file, the key that is missing, or the exit code. It repeats nothing
  that sops says or that a file holds.

A secret as an environment variable is a concession to applications that read nothing else.
The value stays out of the event log and out of containerd's files, because the node's own
program sets it inside of the container just before it becomes the process. After that it is
an environment like any other: every process of the container can read it, and an application
that prints its environment in an error prints the secret. Prefer a file.

The older way still works: material sealed with `a4s seal` to a node's X25519 key, which is
derived from the Ed25519 identity it enrolls with. Name, version, and node are bound into the
ciphertext, so a renamed file cannot impersonate another secret. That key is not a
post-quantum one, so use it for nothing new.

The node decrypts into a tmpfs directory that only root may enter, and binds the
file read-only, `nosuid`, `nodev`, `noexec` into the container. The file itself
has mode `0444`: containers run without the capability to override file
permissions, so an image with its own user could not read a file of root's.
Every process in the container can read it, and no other user of the host can
reach it. Deleting an allocation removes
its material. Evidence reports the name, version, and where it is mounted only.

`SecretMaterial` refuses to marshal and renders as `[redacted]` under every
formatting verb, so a debug print or wrapped error cannot expose it. Decryption
failures report no detail, avoiding an oracle.

Redaction is tested by running a real reconciliation with a secret and scanning
every serialized artifact — goal, world, events, plan, explanation, diagnosis —
for the value. That catches a future field that carries material, not just
today's paths.

The login for a private image registry is a secret of the node, named in
its `--registry-logins` file and never in a goal. A goal could otherwise ask for
an image with a login that belongs to another workload. A login that cannot be
read fails the pull. It never falls back to an anonymous one.

Remaining gaps: material is not zeroed from process memory after writing, and
rotation replaces the allocation rather than remounting in place. Files that no goal names
any more stay on the server and the nodes, encrypted. A node that was ever a recipient of a
file can open every copy of it for good, so taking a node out means to change the values,
not only to encrypt them again.

## Model-backed agent policy

A model integration must not precede these controls:

- Isolated agent runtime with authenticated identity.
- Strict structured proposal decoder with size limits.
- Kernel grants independent of agent declaration.
- Input context redaction and secret exclusion.
- Time, token, action, and proposal-count budgets.
- Deterministic fallback agent for bootstrap and known reconciliation.
- Full audit of model version, prompt/template version, supplied observation
  references, and proposal outcome without storing secret content.

Never interpret natural-language model output as a shell command or direct host
operation.

### Implemented model integration: diagnosis

The first model-backed agent explains why a goal did not converge. It was chosen
because it is the smallest useful surface: it proposes nothing, holds no
capability grants, and cannot mutate anything. A model influences what an
operator reads, never what the kernel executes.

The controls above map to code as follows:

- **Isolated runtime and identity.** The model client lives in `reason`, outside
  `control`. Nothing in `control` imports it, so the kernel and its deterministic
  agents build and run with no model provider present.
- **Redacted input.** `control.BuildModelContext` is the only supported way to
  produce model input. It is built by subtraction: a field reaches a model only
  because someone copied it there, so a new field on `World` or `Event` does not
  silently become model input. Secret versions and mount paths, image digests,
  spend amounts, task payloads, and other workloads' allocations are excluded.
  Operator text is stripped of control characters, because a goal objective
  containing role markers would otherwise read as instructions.
- **Strict decoding.** `control.DecodeModelDiagnosis` refuses unknown fields,
  oversized responses, and findings above a count limit, and drops any target the
  world does not contain. The decoded type has nowhere to put an action, a
  proposal, or a capability.
- **Bounded context.** History is capped at `MaxModelEvents`. The `diagnose/v2`
  prompt omits free-form event messages and evidence maps, including node
  errors. The operator objective and model response have size limits.
- **Deterministic fallback.** Every failure of the model path — provider down,
  timeout, malformed output, a response naming things that do not exist — lands
  on `LogDiagnoser`. A model can improve an explanation; it can never remove one.
- **Full audit.** Every diagnosis records model id, template version, world
  revision, event count, and whether it fell back, as `diagnosis.recorded`
  evidence. The context and the model's raw output are not stored: the audit
  answers what produced an explanation, which does not require keeping what was
  sent.

One projection rule is load-bearing: `diagnosis.recorded` changes no world state
**and does not advance the world revision**. Advancing it would let a read-only
explanation invalidate every in-flight proposal through the stale-revision check,
which is a way for a model-influenced artifact to disrupt reconciliation without
ever being authorized to act.

## Supply-chain requirements

Digest pinning provides immutability, not provenance.

Attestation verification is implemented: a build signer signs a statement naming
the exact digest, `a4s attest` produces it, and the kernel verifies it against
the configured signers before authorizing a pull. Run the server with
`--image-signers` and `--require-signed-images` to enforce it. It is off by
default only because enabling it refuses every goal written before it existed,
including this repository's own examples, whose digests are placeholders nothing
ever built. A production deployment should turn it on.

A goal with [`update`](control-protocol.md#update-fields) is the opposite decision, made by its
author: whoever can push to that image repository, or to that tag, decides what runs. It stays
within the goal. The image comes from the one repository the goal names, runs with the goal's
permissions, secrets and network policy and no others, and is recorded by digest. The trial
protects from an image that does not work, not from one that does harm. Use it for images
that you build yourself. The server refuses such goals under `--require-signed-images`, since
an image found in a registry comes without an attestation.

In the same way, whoever can push to the repository of goals can stop an app by deleting its
file. Volumes are not removed by that. A file that cannot be read, or a repository without
any goal, ends nothing.

Still to add before production:

- Registry allowlists.
- Signatures for images that a goal follows, so that `update` and `--require-signed-images`
  work together.
- Policy for trusted builders and source repositories, beyond the key that
  signs. The kernel currently answers "did a trusted key vouch for this
  digest", not "was it built from the source we expect".
- Vulnerability and malware scanning policy.
- SBOM retention.
- Controlled dependency update and Go checksum verification.
- Signed release files that expire. Today somebody who controls what a host downloads can keep a
  later release from it. It still never takes an older one, and forgets none it has seen.

## Required before production

### Implemented controls and their limits

- Signed releases that a host installs by itself. What replaces a4s runs as root and takes only
  what is signed with a key built into the running a4s, of a later version. The server hands
  on a version from the repository and has no right to change its host. The signing key is
  not on GitHub, and a build there that differs from the signed one is not published. Limits: one
  signature is enough, and the parts of other projects are pinned by checksum and not
  built from source. See [releasing](releasing.md).
- Authenticated server API and separately authenticated approvals. Operator
  requests carry a signed envelope bound to method, path, and body, made
  single-use by a nonce ledger. The ledger is in memory, so mutating requests
  issued before the server started are refused outright; a restart or a
  promoted standby cannot be fed a captured write. The query string is not
  signed, which affects only reads.
- Mutual authentication of node and controller, and an encrypted transport. Each
  proves possession of its key during enrollment.
- Authenticated replication. The primary signs the end of every batch of records
  with its controller key, together with the nonce of the request. A standby
  derives the hashes itself and stores nothing that does not end where the
  signature says.
- Admission for production. A server has to be told what it is for. With
  `--environment production` a goal is refused, and no new copy is made of one accepted before, unless it
  states a network policy, a user other than root, and where it runs. Images have
  to be signed. Which workloads may start as root is in the server's
  [workload policy](control-protocol.md#grants-for-single-workloads) and not in the goal.
- Archives of the controller are encrypted for keys that are kept elsewhere, and
  signed. The machine that stores them takes files under a forced SSH command that
  can neither delete nor replace one, so whoever controls the server cannot destroy
  its backups. See [recovering the controller](recovery.md).
- The git source refuses a commit that does not follow the last one that was
  applied, and in production no goal ends because its file is gone.
- Approval replay. A grant is accepted only if it was issued after the last
  grant and the last revocation recorded under its id, so neither the original
  signed grant of a revoked approval nor the revocation token itself can
  reinstate it, and no grant may claim an issue time in the future.
- Evidence admission. Executor evidence must be a kind its action produces,
  about the target it named; probe evidence must be the measurement its check
  asked for. Operator decisions, diagnoses, and reachability never enter
  through either path, so a compromised enrolled node cannot mint authority.
- Kernel-compiled firewall rules and zones. `apply_policy` and `publish_zone`
  are authorized only when their content matches what the kernel itself
  compiles from all goals, and node-reported addresses must be IPv4 addresses
  before they reach any zone or route. A policy travels as typed permissions. The
  node checks them and writes the rules, so the server cannot send it a script.
- Network policy on container traffic. The rules are in each container's own
  network namespace, before its process starts and after every reboot, without
  the server. The kernel places no copy of a filtered workload on a node that has
  not reported the current policy.
- The node's name server passes names on for its containers and the host only, takes only an
  answer to the question it asked, and never sends out a name in the a4s zone.
- **A name is a way out as well.** A question for one travels to the server of whoever owns it, and
  what is asked can carry data. So a workload whose policy opens no address, but only other
  workloads or nothing, hears that there are no names beyond the a4s zone. That needs the name
  server of the node, which is there after an ordinary installation. A workload with any
  address in its `egress` can look up every name, and whoever controls it can send small
  amounts of data out inside of them, even if it may connect to that one address only.
- `--open-host-firewall` adds accept rules to the host's own firewall, for the addresses of
  the containers on their bridge only: to each other, to their name servers, to the services
  the node stands in for, and to public addresses. It is off by default, takes nothing from
  a goal or an agent, and never opens a way in. A workload without a policy can reach the
  internet with it.
- Scope checks compare action targets with the workload and resources of
  the supplied goal. A workload, a volume and a route host belong to one goal,
  checked when a goal is admitted, so no other goal can act on them.
- Every further action of a plan is authorized again when it is about to be sent,
  against the world and the goal as they are by then.
- The addresses a gateway forwards to are worked out by the kernel, and a node
  refuses one it did not hand out. A copy on another node is named and not addressed.
  Its node lets a gateway in only for a workload the server has named that gateway for.
  So a node that was taken over reaches the workloads its gateway serves, and those whose
  policy lets in a workload it claims to run. The sockets for Caddy are open to every
  process on the host, as the copies on the host itself are. A tailnet route answers only the tailnet's
  address ranges and the node itself.
- A route counts as served only after a request through the gateway was answered. One with a
  `login` has to turn away a request without the password as well.
- The password of a route's `login` is a secret like any other: the goal names an encrypted
  file, and only the node with the gateway opens it. Caddy reads a bcrypt hash from a file
  beside the upstream addresses. Its configuration names that file and holds no hash. The hash
  is a cheap one, so that guesses do not use up the processor, and every user of the host can
  read it. They can reach Caddy's admin API too, which lets them do more. A user name that is not
  the right one is turned away before anything is computed. A missing hash makes Caddy
  refuse its configuration, and a password that cannot be opened closes the route.
- Taking the `login` away from a public route needs a `public-route` approval.
- Two goals can share a host with a `path`. The gateway compares the cleaned path, so `..` and
  escapes do not lead around the login of the rest.
- Every request to the gateway is logged with the visitor's address. `Authorization` and
  cookies are masked, and secrets that an app puts into its links are not.
- Another name for a public route is a new exposure and needs its approval. No gateway serves
  one name for two workloads.
- An image is known by its digest. A node that has one starts copies from it without asking the
  registry, whose login then says nothing about who may run it.
- Removing a goal takes a signed request like submitting one, and says in the event log who did
  it. Copies with durable data need their approval all the same.
- A visitor cannot claim an address: the gateway replaces `X-Real-IP` and `X-Forwarded-For`,
  except on connections from `--gateway-trusted-proxies`.
- The kernel works out which run of a job is due, and under what terms.
- A dry run, a missing firewall and a missing resolver are reported as what they
  are and never as installed. A declared policy that is not enforced blocks its
  goal.
- Controller key rotation, through an active/accepted/retired keyset that
  rotates without a coordinated fleet restart.
- Node-attributed observations carry a measurement time. The engine
  refreshes readiness, and live reads are evaluated at the present time.
- The controller leases selected allocation and route targets.
- Exclusive event-log writer ownership through a local advisory lock.
  Introspection uses read-only WAL snapshots. Direct file approvals and
  restores cannot take over a running server's log.
- Tested backup and restore, including detection of a truncated archive by
  anchoring the chain head outside the file.
- Rollback grants name two pinned images. The recovery image must be
  known-good for the workload at approval time. If signatures are required,
  the replacement needs its own valid attestation before retirement begins.
- Process, TCP and HTTP readiness observers.
- CNI adapters.
- A job may read the volume of any other goal by naming it as `shared`. The kernel authorizes
  the mount and nothing else on that volume, and the node mounts it read-only. Whoever may
  submit goals can therefore read every volume whose files the `user` they choose may read.
- Single-writer stateful ownership: volumes are generation-fenced durably on the
  node, and handoff is gated step by step on evidence.
- Fuzzing of scenario validation, model output decoding, approval verification,
  evidence projection, and event-store opening.
- Earlier builds ran against live containerd on linux/amd64 and linux/arm64.
- Per-node evidence signing. With `--require-attestation`, the server
  requires a signature from the enrolled node before accepting its result.
  The signature covers the node ID and observation time. The verifier
  checks the signer against the node that should have made the measurement.
- External audit-hash anchoring. Chain heads are witnessed in an append-only file
  outside the store and checked before the projection is rebuilt, which detects
  wholesale replacement of a log whose own chain verifies.
- Container confinement beyond the OCI baseline: a default seccomp profile, and
  optional AppArmor, non-root user, read-only root, and user namespaces. The
  profile is host configuration, so an authorized action cannot request weaker
  confinement.
- Least-privilege service units with signal handling and graceful shutdown.

- `--metrics` serves counts, goal and node names, and whether goals are met to everyone who
  reaches its address, without a signature. It is off unless given, refuses an address that is
  not loopback, private or tailnet, and is a listener of its own that has nothing else. Reasons,
  images, addresses and secrets are never in it. Every reader on that network learns which
  goals exist, so do not put anything private into a goal's ID.

### Still required

- Filter workloads that declare no policy outside of production, or decide that they
  may reach the host and the provider's metadata service. Only a declared policy
  denies anything.
- Check what a node says about its callers. The keys prove which node a connection
  comes from, and that node names the calling workload. A compromised node can name
  any workload.
- Verify restart and recovery after effects that precede ledger writes,
  including a lost reply older than the attestation limit.
- Fencing of a node that only a replaced controller can reach. It has not met the
  new one, so it obeys the old one.
- Signed answers of the operator API, other than replicated history.
- Gateway snapshot authenticity. The node applies whole snapshots, but the
  gateway does not verify their provenance independently.
- Secret rotation without workload restart.
- Resource and request limits on the agent runtime surface. Operator API
  decoders are already bounded before authentication.
- Non-root containers outside of production. A goal can set `user`, and a node can set one for
  all of its containers, which wins. The default is still the image's own user, because
  changing it breaks images not written for it.
- Penetration and sustained-failure testing beyond the verified round trip.

## Security-review trigger

Create or update an architectural decision record whenever a change:

- Adds an action kind or broadens action fields.
- Changes who signs, verifies, or stores keys.
- Moves policy into an agent or model.
- Adds a transport or externally reachable API.
- Handles secrets or durable data.
- Changes audit durability or integrity.
- Permits privileged, host-network, host-mount, device, or arbitrary OCI
  configuration.
