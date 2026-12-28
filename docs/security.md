# Security model

What a4s protects, which components you have to trust, which controls exist, and where each control ends.

a4s is alpha software and has not had a penetration test. [Known gaps](#known-gaps) lists what is missing. To report a
vulnerability, follow the [security policy](../SECURITY.md).

## Summary

a4s separates who proposes a change, who authorizes it and who executes it:

1. **Planners propose.** Their output is untrusted data, whether code or a model produced it.
2. **A deterministic kernel authorizes.** It checks each proposal against the goal, the policy and signed approvals.
3. **Nodes execute.** They accept only typed actions that the control plane signed. No action runs a command on a host.

| a4s protects against | Main control |
| --- | --- |
| A planner or model that proposes more than the goal allows | [Authorization](#authorization) |
| A goal that requests root, host access, public exposure or the removal of durable data | [Authorization](#authorization), [approvals](#approvals) |
| An attacker on the network between the server and a node | [Node enrollment and transport](#node-enrollment-and-transport) |
| A workload that connects to destinations its policy does not list | [Network](#network), including [DNS](#dns) |
| An AI agent that overspends, uses another model or discloses its provider key | [Model gateway](#model-gateway) |
| Disclosure of secret values through Git, goals, events or logs of a4s | [Secrets](#secrets) |
| Undetected changes to recorded history | [Evidence and event log](#evidence-and-event-log) |
| A modified or older a4s release | [Updates](#updates) |

| a4s does not protect against | Consequence |
| --- | --- |
| Root access to a node, or a compromised host kernel or containerd | Full control of the workloads, volumes and secrets on that node |
| An escape from a container through the host kernel | The same. Containers share the kernel of the host |
| A stolen controller signing key | Signed actions for every node that trusts the key, within the container ceiling of each node |
| A stolen operator key | Full operator access, including approvals |
| A stolen reader key | Everything that the [view](operations.md#read-only-access) shows |
| A malicious image that the goal names | It runs with everything the goal grants |
| A workload that misuses access it was given | Data can leave through every allowed destination |

## Threat model

### Assets

| Asset | Location |
| --- | --- |
| Root access and the containerd socket | Each node |
| Controller signing key, event log and its anchor | Server |
| Node identity key and age key | Each node |
| Operator keys | Operator hosts |
| Reader keys | Dashboards and agents |
| Goals, workload policy and approvals | Server. Goals also in Git |
| Secret values | Encrypted in Git, on the server and on nodes. Decrypted only on nodes that run the workload |
| Volumes and their backups | Nodes and backup destinations |

### Actors

| Actor | Assumed behavior |
| --- | --- |
| Planner | Contains bugs, or lies about its identity, its reasoning and its success |
| AI agent or other workload | Runs code that an attacker chose, for example after a prompt injection |
| Goal author | Submits any document through Git or the Kubernetes API, without holding an operator key |
| Network attacker | Reads, delays, modifies, replays and redirects traffic |
| Image publisher or registry | Serves a malicious, changed or damaged image |
| Internet client | Sends any request to a public route and guesses passwords |
| Local user without root | Reaches loopback listeners and replicas on the host |
| Compromised node | Holds its own keys and reports false facts about itself |
| Replaced controller | Returns after a restore or a failover with a valid key and an old history |

### Assumptions

- The host kernel, containerd, runc, CNI plugins, nftables, Caddy and sops work as documented.
- Only trusted people have root or shell access to the server and the nodes.
- `/run` is memory-backed. a4s does not check this.
- Clocks of operators, server and nodes differ by less than 30 seconds.
- Private keys stay out of Git, goals and workloads.

## Trust boundaries

![A user or Git sets the access rules of a workload. A control planner proposes the steps. The kernel checks grants, approvals and capacity. The node verifies the signed actions and installs the network rules before the workload starts. An agent reaches the internet and its models, a website its database, and a local model its GPU. None of them can change its own permissions.](assets/trust-boundaries.svg)

| Component | Trusted to | Not trusted to | If compromised |
| --- | --- | --- | --- |
| Planner | Nothing | Authorize, execute or report success | The kernel denies proposals outside the goal |
| Workload | Nothing | Call the control plane, or change its own access | It keeps what its goal grants, and no more |
| Kernel and server | Authorize, sign and record | Decrypt secret files, exceed the ceiling of a node | It can start any workload within the ceilings. Such a workload can receive the secrets of its node |
| Node agent | Run and measure its own replicas | Act for other nodes, sign actions or approvals | It exposes the workloads and secrets of that node and can report false facts about them |
| Operator key | Submit goals, approve, cordon nodes | | It grants full operator access |
| Reader key | Read the [view](operations.md#read-only-access): goals, their state and history, nodes, commits | Submit, approve, change anything, or read settings, environment variables and secret names | It shows what runs, where, and what fails |
| containerd, CNI, nftables, Caddy | Execute what the node agent configures | | Goals and proposals never reach their APIs directly |

## Controls

### Authorization

| Control | Rule | Limit |
| --- | --- | --- |
| Planner grants | A planner can propose only fixed kinds of actions. Different planners create and remove replicas | Planners run in the server process |
| Proposal checks | At most 8 actions, for one goal and the exact world revision. The kernel simulates the full plan first and authorizes each action again before it is sent. A lease blocks concurrent changes to one target | |
| Goal binding | Images, containers, resources, ports, volumes, secrets and route must equal the goal. Targets must belong to the goal | |
| Ownership | A workload name, volume, service name and route belong to one goal | A job can read every volume that does not set `readers` |
| Compiled configuration | Firewall rules, service names and gateway targets must equal what the kernel computes from all goals | |
| Placement | Node health, `allowed_nodes`, labels, capacity, GPUs and spread across failure domains | |
| Disruption limits | 12 disruptive actions in 10 minutes, one failure domain at a time. Failed starts back off for 15 seconds to 10 minutes. Backoff never blocks a removal | Not configurable |
| Cluster ceilings | `--cluster-cpu`, `--cluster-memory` and `--cluster-allocations` bound all workloads together | Off by default |
| Workload policy | Root, capabilities and host directories need a [grant](control-protocol.md#workload-grants) in a file on the server | Workloads without `containers` are checked for root in production only |
| Production mode | `--environment production` rejects goals without a network policy, a non-root user (or a `root` grant), `allowed_nodes` and a route node | Replicas that already run are not stopped |

### Approvals

An approval is a decision that an operator signs with an Ed25519 key. It travels separately from the goal, so a goal, a
Git repository or a proposal cannot contain one.

| Scope | Authorizes |
| --- | --- |
| `public-route` | A new public route, another name for one, or a weaker login on it |
| `destroy-stateful` | Deleting a replica that holds durable data. The volume stays |
| `remove-goal` | In production, ending a goal whose file was removed from Git |
| `rollback` | Running the named previous image instead of the image in the goal |
| `resolve-init-step` | The outcome of an init step whose end was not observed |
| `restore-volume`, `move-volume`, `agent-mutating-tools` | Operations that the server does [not enable](project-status.md) |

- An approval is valid for one goal, one scope and one generation of the goal. Every change of the goal needs a new one.
- It expires after 1 hour by default and after 24 hours at most.
- A revocation needs a signature too. Neither a revoked approval nor its revocation can be replayed.
- The event log records who approved what, with which key and why. It does not store the signature.

**Limits.** Every operator key can approve. There is no approver role and no second approver. An approval in the
inventory file of the server applies to every generation of its goal. A server without operator keys rejects all
approvals.

### Operator API

| Control | Rule | Limit |
| --- | --- | --- |
| Signed requests | A signature covers the method, path, body and expiry (at most 5 minutes) of each request | Query strings are not signed. This affects reads only |
| Replay protection | A nonce makes each request single-use. The server rejects changes that were signed before it started | |
| Transport | None. The API does not use TLS | Bind `--api` to loopback or use an authenticated tunnel. Responses are not signed, except replicated history |
| Metrics | `--metrics` is a separate listener without authentication. It accepts only loopback, private and tailnet addresses. The installer binds it to loopback | Readers see goal IDs, node names and goal state |

### Node enrollment and transport

| Control | Rule | Limit |
| --- | --- | --- |
| Mutual authentication | The server first proves that it holds a key from the keyset of the node. The node then proves its enrolled key. Both sign a nonce and the session keys | The server still accepts an older handshake, in which it proves nothing |
| Encryption | X25519 with ephemeral keys and ChaCha20-Poly1305. A later key theft does not decrypt recorded sessions | `--require-encryption=false` admits very old nodes in plain text |
| Signed actions | Each action has its own signature, target node and expiry. The server sets 60 seconds, a node accepts at most 5 minutes. Nodes reject unknown fields | |
| Idempotency | A node stores the result of each completed action. It returns that result for a repetition and rejects the same key for different work | A crash between a change and its record relies on [idempotent actions](node-runtime.md#action-execution) |
| Controller epochs | A node that served a [newer controller](control-protocol.md#controller-epochs) rejects the older one | A node that only the old controller reaches still obeys it |
| Resource limits | Handshakes end after 10 seconds or 16 KiB per direction. Messages are limited to 4 MiB. Rejections do not reveal whether a node ID exists | |
| Node to node | TLS 1.3 with the enrolled keys of both nodes. The node with the replica applies its network policy | The calling node states which workload calls. A compromised node can name any |

### Evidence and event log

| Control | Rule | Limit |
| --- | --- | --- |
| Evidence admission | Only evidence changes the recorded state. Its kind and target must match the action or check that asked for it | |
| Attestation | The node signs evidence with its identity key. The server rejects evidence from another node or older than 5 minutes | `--require-attestation` is off by default. The installer sets it |
| Independent readiness | A probe, not the start of a container, makes a replica ready. The result expires after 30 seconds | |
| Hash chain | Detects edited, inserted and reordered events. A file lock allows one writer | It does not detect truncation, a replaced file, or false events from a compromised server |
| Anchor | `--anchor` records each chain head in a second file. The server does not start on a log that is behind or differs | The installer stores both files in one directory. An attacker who can write there can forge both |
| Replication | The primary signs the end of each batch. A [standby](operations.md#run-a-standby) stores nothing that the signature does not cover | |
| Archives | [Recovery archives](recovery.md) are signed, and encrypted for keys that you keep offline. The receiver cannot delete or replace one on request | |

The event log contains goals in plain text, permanently.

### Container sandbox

| Property | Default | Exceptions |
| --- | --- | --- |
| Image | Pinned by SHA-256 digest and verified after the pull | None |
| Privileges | `noNewPrivileges` is set and privileged mode is rejected | None |
| Capabilities | None | `CHOWN`, `DAC_OVERRIDE`, `DAC_READ_SEARCH`, `FOWNER`, `KILL`, `NET_BIND_SERVICE`, `NET_RAW`, `SETGID` and `SETUID`, each with a grant |
| Seccomp | Default profile of containerd | `--seccomp=false` on the node |
| User | With `containers`: a numeric uid and gid are required, and uid 0 needs a grant | Without `containers`: the user of the image, which can be root. Production requires a non-root user or a grant |
| Root filesystem | With `containers`: read-only | `writable_root`. Without `containers`: writable |
| Namespaces | Own network, mount, PID, IPC, UTS and cgroup namespaces | No user namespace by default |
| Resources | Limits for CPU, memory and [processes](node-runtime.md#container-defaults) | None |
| Host directories | None | `host_paths` with a grant. Read-only unless goal, grant and ceiling allow writes |
| Host devices | None | [GPUs](#gpus-in-containers) that the server assigned |

Two parties have to allow root, capabilities and host directories. Both allow nothing by default:

- **Server:** `--workload-policy` names the goal and the workload. The kernel checks it at submission and for each plan
  that creates or starts a replica.
- **Node:** `--container-ceiling` limits every container on that node, whatever the server allows.

A host directory is rejected if its path contains a symbolic link. It is also rejected if it overlaps `/proc`, `/sys`,
`/dev` or a directory of containerd or a4s, as `/run` does.

You can restrict all containers of a node further with `--apparmor`, `--run-as`, `--read-only-root` and
`--user-namespace`. CI does not run containers with these options. A node with `--run-as` rejects workloads that use
`containers`.

**Limits.** These controls do not make an image trustworthy, and they do not replace a separate kernel. Run code from
untrusted sources in a virtual machine.

### Network

| Control | Rule | Limit |
| --- | --- | --- |
| Network policy | A workload with a [policy](control-protocol.md#network-policy) can use only the listed connections, in both directions. Both sides have to allow a connection | Without a policy, nothing is filtered. Production requires one |
| Enforcement | Rules are active in the network namespace of the replica before its process starts, also after a reboot without the server. A node without nftables receives no workload that has a policy | |
| Default | Goals from `a4s new` can connect to the internet, and to nothing in the own network that they do not list, except DNS. See [ADR 0014](decisions/0014-internet-open-own-network-closed.md) | The internet includes every place to send data to. [Limit agents](agents.md#limit-network-access) that hold private data |
| Address ranges | `0.0.0.0/0` excludes private, tailnet and link-local addresses, including cloud metadata services. With `any_port`, a range also excludes the public addresses on the interfaces of the node, except TCP ports 80 and 443 | Your other servers count as internet, and so does an address that a provider translates (NAT). The DNS servers of the host stay reachable on port 53 |
| Host names | A `to_host` rule opens the public addresses that the DNS server of the node returned to this replica, for at least one hour after the last lookup. Private addresses in an answer are ignored | Other hosts on the same address are reachable too, as on a shared CDN. The owner of the name decides where it leads |
| Public routes | Exposure needs an approval. A gateway serves only replicas that the kernel computed and the node confirmed | |
| Tailnet routes | The gateway answers only Tailscale address ranges and the node itself | It relies on the source address of the connection |
| Client addresses | The gateway replaces `X-Real-IP` and `X-Forwarded-For`, except from `--gateway-trusted-proxies` | |
| Route login | The gateway checks a password before it forwards a request. A route whose password cannot be read stays closed | No rate limit. Passwords need 12 to 72 characters. Each local user can read the bcrypt hash |
| Shared hosts | Paths are normalized before the login of a [route](control-protocol.md#route-login) applies, so `..` and escapes do not bypass it | |
| Access log | `Authorization` headers and cookies are masked | Secrets in URLs are not |
| Gateway access | Caddy listens for its configuration on loopback, without authentication | Each local user can reconfigure it and can reach all replicas on the host |

#### DNS

A DNS query can carry data to the owner of a domain. A workload whose `egress` lists no address range therefore gets "no
such name" for every name outside `a4s.internal`, except for the hosts in its `to_host` rules. For those, the node
answers only queries for addresses. The firewall allows port 53 only on the DNS server of the node, not on the upstream
servers of the host. If the node runs without `--dns`, such a workload cannot use DNS at all.

A `*.example.com` rule permits queries for any name below the domain. The owner of the domain can read them.

A workload with any address range in `egress` can resolve every name, even if it can connect to one address only.

### Model gateway

The [model gateway](agents.md#connect-the-agent) of a node forwards requests of workloads to language models.

| Control | Rule | Limit |
| --- | --- | --- |
| Caller | Identified by the source address of the connection. By default, containers have no capability to change it or to send raw packets | A workload with a grant for `NET_RAW` could impersonate others: do not grant it on a node that runs agents. A compromised node can call as any of its workloads |
| Models | A request may name only models in the goal, also as a fallback or in a tool. A request with duplicate fields or ambiguous values is rejected, so that the provider cannot read another model in it | With `"fallbacks": "default"`, Anthropic chooses the fallback model itself |
| Hosted tools | Not restricted | A provider can connect to other hosts for the agent: web search, remote MCP servers, URLs of images and files. Restrict these at the provider |
| Endpoints | Only inference and the list of models. Files, batches and administration are rejected, although the key would allow them | |
| Provider key | Read from the secret for each request and added to the headers. Keys, cookies and organization headers of the caller are removed. Redirects are not followed | The key is in the memory of the node agent and in a directory that only root can enter |
| Destination | Known providers and `base_url` over HTTPS, at public addresses only. The address is checked when the connection opens, so a DNS answer cannot redirect it to the node or a private network | A `base_url` with a private IPv4 address is allowed, except for addresses of the node, its containers and services |
| Local models | The network policy of the model applies to the calling workload | |
| Budget | Checked before each request, against the usage of the day and the requests in progress. A response is read to its end for the count, also if the caller disconnects | One request can exceed it. Each node counts separately. Usage that a provider does not report is estimated. Surcharges are not counted |
| Resources | 32 MB per request. Per workload: 48 MB for requests until their response begins, 128 requests in progress, 300 log lines per minute. Per replica: 256 connections | Two workloads can fill the 96 MB that all share. Requests of others are then rejected with status 503 until some of those responses begin |
| Log | Replica, model, status and token counts | Prompts and responses are in memory in plain text, and never written |

### GPUs in containers

- A container gets a GPU only if the inventory of the server and `--gpus` of the node both list it.
- The node applies the CDI files of the vendor, whose hooks run as root on the host. It rejects files and directories
  that anyone other than root can write.
- A container with a GPU can reach the GPU driver in the host kernel. Give the GPU to the model server, not to the
  agent.
- a4s counts the memory of [shared GPUs](gpus.md#share-a-gpu) but does not enforce it.

### Secrets

Values are stored in files that [sops](https://getsops.io) encrypts with age. a4s adds no encryption of its own.
[Use secrets](apps.md#use-secrets) describes the steps.

| Location | What it holds |
| --- | --- |
| Goal, event log, evidence | Name, digest and mount path of a secret. The types have no field for a value |
| Git and server | The encrypted file. The server has no key to decrypt it |
| Node, on disk | The encrypted file and the age key of the node, which never leaves it |
| Node, in memory | The decrypted value, in a directory that only root can enter, until the replica is deleted |
| Container | A read-only file with mode `0444`, or an environment variable |

- **Recipients.** Each node creates a post-quantum age key at its first start. Encrypt a file for the nodes that need it
  and for one recovery key that you keep offline.
- **Integrity.** A goal pins the digest of the file, because anyone with the public key of a node can create a file for
  it. Whether a workload gets a secret therefore depends on who can change its goal.
- **Plain text.** The CLI, the server and Git ingestion reject files that sops did not encrypt. If one was committed,
  replace its values, because Git keeps the file. Validation rejects goals with obvious credentials: variable names such
  as `*_PASSWORD`, URLs with a password, and private keys. It cannot recognize every secret.
- **Decryption.** sops runs on the node with an empty environment and without a network. Errors never contain its
  output.
- **Environment variables.** The value is not in the files of containerd, but every process in the container can read
  it. Prefer files.
- **Registry logins.** They belong to the node, not to a goal: see
  [private registries](node-runtime.md#private-registries).
- **Sealed secrets.** `a4s seal` encrypts for the identity key of a node, which is not post-quantum. Use sops files for
  new secrets.

**Limits.** Removing a node from the recipients does not revoke what it could read: change the values. An attacker with
the controller signing key can start a workload that receives a secret on its node. Rotation replaces replicas.

### Supply chain

| Input | Control | Limit |
| --- | --- | --- |
| Images | Goals pin a digest, which prevents changes but does not prove origin | No vulnerability or malware scan |
| Image attestations | `a4s attest` signs a statement about a digest. The kernel verifies it against `--image-signers`. An invalid one is always rejected | Required only with `--require-signed-images`, the default in production. The installer turns it off if `/etc/a4s-server/image-signers` is empty |
| [`update`](control-protocol.md#update-fields) in a goal | New images come only from the repository in the goal and get no additional access | Everyone who can push there decides what runs. The trial detects broken images, not malicious ones. Not possible with required attestations |
| Goals from Git | Goals pass the same checks as API requests. Each commit must descend from the last applied one, unless an operator runs `a4s accept-commit` | Everyone who can push can deploy images within the grants. Outside production, removing a file ends the workload. Volumes stay |

A Git file that cannot be parsed, or a repository without any goal, ends no workload.

### Updates

- A host installs only [releases](releasing.md) signed with a key that is built into the running a4s, and never an older
  version. `a4s update rollback` restores the previous version from the host itself.
- The server names the wanted version. It has no permission to change programs on its host. The updater runs as root.
- The signing key is not stored on GitHub. CI rebuilds each release and publishes only identical files.
- containerd, runc, CNI plugins, Caddy and sops are pinned by checksum. They are not built from source.

**Limits.** One signature is sufficient. Release metadata does not expire, so an attacker who controls the download can
withhold a newer release.

### Kubernetes add-on

- The [add-on](kubernetes-api.md) submits goals with its own operator key, `kube`. The kernel applies the same checks as
  for every goal. To revoke its access, remove `/etc/a4s-server/operators/kube.pub` and restart the server.
- Everyone who can create workloads in that API can start what the workload policy allows. A grant for `*` delegates the
  whole decision to that API.
- `a4s-kube` reads the values of Secret objects and encrypts them for the node. It never signs approvals, but its key
  can: a process that obtains the key has full operator access.
- A pod with a service account of its own gets a token for that API and a network rule for its port. An attacker who
  takes over the container has the permissions of this account, as in Kubernetes. All other pods get neither.
- Goals, volumes and logs belong to the namespace that created them. An object of another namespace with the same
  resulting name is rejected. Exception: a volume that a removed goal from Git left behind belongs to the first claim
  that results in its name.
- It serves logs on loopback to clients with a certificate of that API, and does not support `kubectl exec`.
- [`a4s convert`](kubernetes.md) needs no key and no connection. It drops the values of Secret objects. It rejects the
  export of routes with a login or blocked requests, because an Ingress would remove that protection.

### Agent workloads

An AI agent runs as a container and gets no special trust: no control-plane credentials, and no access beyond its goal.
[Agents](agents.md) describes how to limit its network access and spending.

> **Not enabled:** tool grants, task queues and the runtime API for agents. `a4s server` and `a4s node` do not enforce
> them. They exist as a [tested library](agent-workloads.md) only.

### Model-assisted diagnosis

`a4s diagnose GOAL --event-log PATH` can ask a hosted model why a goal is not met. It does so only if
`ANTHROPIC_API_KEY` is set, and never with `--deterministic`. Without `--event-log`, the server answers, without a
model. No other part of a4s calls a model.

- **Authority.** The result is text for the operator. It cannot contain an action and does not reach the kernel.
- **Sent to the provider:** the ID and objective of the goal, the names of its workload, secrets and volumes, and the
  states of its replicas. Also the IDs, labels and free capacity of nodes, and the last 60 events, without messages.
- **Not sent:** secret values, versions and paths, image digests, event messages, and replicas of other workloads.
- **Response checks.** At most 32 KiB and 8 findings. Unknown fields are rejected and unknown targets removed.
- **Fallback.** After an error or 20 seconds, the deterministic diagnosis answers. The output names the model, the
  prompt template and the reason for a fallback. The event log does not record it.

## Key management

| Key | Purpose | Location with the installer | Replacement |
| --- | --- | --- | --- |
| Controller signing key | Signs actions, replication and archives | `/etc/a4s-server/control-1` | `a4s keys rotate`, then `a4s keys retire`. See [upgrading](upgrading.md) |
| Node identity key | Enrollment, evidence, node-to-node TLS, sealed secrets | `/etc/a4s/node-identity` | Create a new key, replace `NODE_ID.pub` in `--node-keys`, restart server and node agent |
| Node age key | Decrypts secret files | `/var/lib/a4s/age-key.txt` | Create a new key, then encrypt all files again |
| Operator key | Signs requests and approvals | `/etc/a4s/ops` | Change the `.pub` files in `--operator-keys`, restart the server |
| Reader key | Signs requests for the view | Only public keys, in `/etc/a4s-server/readers` | Change the `.pub` files in `--reader-keys`, restart the server |
| Image signer key | Signs attestations | Only public keys, in `/etc/a4s-server/image-signers` | Change the `.pub` files, restart the server |
| Release key | Signs releases | Only public keys, built into `a4s` | [Releasing](releasing.md) |
| Recovery key | Decrypts recovery archives | Not on any a4s host. Keep it offline | Change `recipients` in `/etc/a4s/recovery.json` |

- Use one key per purpose and one operator key per operator. `a4s keygen --out FILE` creates a key pair and never prints
  the private key.
- Server and nodes read their trusted keys at startup. A rotated or removed key takes effect after a restart.
- Every node trusts every active and accepted key in its keyset. There are no controller keys per node, no expiry dates
  and no support for hardware-backed keys.
- **After a node compromise:** isolate the host, remove its `.pub` file, restart the server, and change every secret
  that the node could decrypt. Placing its work on other nodes does not stop what still runs there.

## Requirements for production

1. Install with `ENVIRONMENT=production`, or start the server with `--environment production`.
2. Sign images and put the public keys of the builders into `/etc/a4s-server/image-signers`.
3. Keep `--require-encryption` and `--require-attestation` enabled.
4. Store the anchor, or regular backups of it, where the server cannot change old records.
5. Bind `--api` to loopback. Keep `--listen` and `--metrics` on a private network.
6. Move operator keys off the server and give each operator a separate key.
7. Limit who can push to the goal repository and to the image repositories that goals follow.
8. Grant root, capabilities and host directories to single workloads, not to `*`.
9. Set the cluster ceilings.
10. Send [recovery archives](recovery.md) to another host, keep the recovery key offline, and test a restore.
11. [Back up volumes](apps.md#back-up-data) with a job that verifies the restore.
12. [Monitor](operations.md#monitoring) goals, nodes, backups and updates.
13. Install security updates of the operating system. a4s does not update the kernel or restart hosts.

## Known gaps

| Area | Gap |
| --- | --- |
| Sandbox | Containers share the host kernel. There is no gVisor or virtual machine option |
| Sandbox | Outside production, a workload without `containers` can run as root in its container |
| Network | A workload that may connect to any external address can resolve every name, and send data in queries. See [DNS](#dns) |
| Network | Workloads without a policy are not filtered and can reach the host and metadata services |
| Network | A `to_host` rule opens an address. Other hosts that share it are reachable too |
| Network | A compromised node can claim to call as any workload |
| Gateway | Caddy does not verify who configures it. Local users can use its admin API |
| Operators | All operator keys have full rights. There are no roles or second approvers. A reader key sees all goals, not some |
| Operators | The API has no TLS and signs only replicated history |
| Control plane | A replaced controller keeps control of nodes that only it can reach |
| Control plane | Crash recovery is not verified for every action whose effect precedes its record, or for replies lost for longer than 5 minutes |
| Keys | No expiry, no hardware storage, no controller keys per node, and changes need a restart |
| Secrets | Rotation replaces replicas. Values are not erased from process memory. Encrypted files that no goal uses stay on the server and nodes |
| Images | No registry allowlist, no rules about builders beyond the signing key, no scan and no stored software inventory (SBOM). `update` does not work with required attestations |
| Updates | Release metadata does not expire |
| Agents | Tool grants and queues are not enabled. Budgets are counted per node |
| Testing | No penetration test, and no test under sustained failures |

Changes to trust boundaries, signing, transports, secrets or the event log need a
[decision record](decisions/README.md).
