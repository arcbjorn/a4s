# Node runtime slice

The first Linux data-plane slice is implemented. It is intentionally narrower
than a kubelet: the node accepts signed typed actions and translates
`pull_image`, `create_allocation`, `start_allocation`, `stop_allocation`, and
`delete_allocation` into containerd calls, `attach_network` into CNI plugin
invocations, and `publish_route` into a gateway route snapshot. It has no
generic command or shell endpoint.

Those are separate capabilities rather than one broad executor, so an action can
only ever reach the subsystem authorized to perform it.

The node holds a durable record of server-authorized intent and supervises it.
That is what lets workloads survive a control-plane outage: a container that
dies while the server is unreachable is restarted locally, bounded by a
crash-loop budget. The node never invents intent, changes images, or expands its
own authority; it can only keep true what the server already authorized.

## Durable state and retries

The node stages changes to desired intent, volume ownership and work queues
under their respective locks. It publishes the new state only after the
atomic write and sync succeed. A failed operation returns an error and may
be retried. A directory sync error after rename leaves the on-disk outcome
uncertain. Restart reads the installed file. Repeating a detach on a free
volume does not advance its generation.

## Trust boundary

Every input is an Ed25519-signed `SignedAction`. The dispatcher rejects an
action unless all of these are true:

- The signing key ID is locally trusted.
- The signature covers the exact transmitted envelope bytes and is verified
  before those bytes are decoded.
- The envelope targets this exact node.
- Its issue and expiry window is valid and no longer than five minutes.
- The action's node agrees with the envelope node.
- Its idempotency key is either new or maps to the same envelope digest.

The durable ledger is appended and synced after successful execution. There is
an unavoidable crash window between a host mutation and that append, so each
operation is independently idempotent as well: pulls may repeat, create writes
the same record again, attach returns the attachment that is there, and start
returns the existing running task.

## Starting an allocation

The server prepares an allocation in several actions and starts it with the last
one. Until then the node only keeps a record of what it was told.

| Action | What the node keeps on disk | What it does |
|---|---|---|
| `create_allocation` | image, limits, port, command, arguments, environment, files | nothing yet |
| `attach_volume` | the volume and its owner | |
| `mount_secret` | name, version and path, never the content | decrypts into tmpfs |
| `attach_network` | the address | namespace and plugins |
| `start_allocation` | that it should run | builds the container and starts it |

`start_allocation` puts in place whatever the record names and is missing, and
refuses to start if it cannot. The supervisor uses the same function for a task
that exited, for a container that is gone, and after a reboot, when the
namespaces, the decrypted secrets and the files are all gone with the tmpfs. The
first supervision pass runs when the node starts and does not need the server.

One lock covers every step that changes an allocation, so the supervisor cannot
bring back a workload that the server is deleting at that moment.

![A node checks the signed start request for researcher-0. A new key allows dispatch after safety checks. A valid retry with the same key and work returns the stored result. Reusing the key for different work fails.](assets/node-dispatch.svg)

## Several containers

An allocation with `containers` is one record on disk like any other, with the whole group in it.
Its containers are called `ALLOCATION.CONTAINER`, so are their logs, and they carry the
allocation as a label.

- All of them join the one network namespace, and get the volumes, configs and entries of secrets
  that they mount, and no others.
- Every spec is put together before the first container is started, so what is missing for one is
  found while nothing runs. Containers that run already are left alone, which makes the first
  start, a repeated one, and the return of a single crashed container the same function.
- The allocation runs while each container does. If one ends, the supervisor starts that one.
- A stop asks all of them at the same time, each with its own signal, within one deadline.
- Deleting finds the containers by their label, because the record is gone by then.
- The files on a volume keep their owner. The volume is made for its `owner`.

`--container-ceiling` names a file with what this node lets containers have at most:

```json
{"root": false, "capabilities": ["NET_BIND_SERVICE"], "host_paths": [{"path": "/srv/data"}]}
```

## Init steps

One attempt at a step is started at most once. It is in the journal (`--init-journal`) as
`starting`, and on disk, before a container is made for it.

| What the node finds | What it answers |
|---|---|
| No entry | `waiting`: it was never started here |
| An entry, and the process runs | `running` |
| An entry, and the process has ended | `succeeded` or `failed`, with the exit code |
| An entry, and no process and no exit code, as after a restart of the machine | `unknown` |

- When a start fails and there is certainly no process, the entry is taken back.
- A copy that takes the slot of one the server does not know, after its history was restored, gets
  the attempts that one made at the same steps. None of them is made again.
- What an earlier attempt left is deleted before the next one is made, so that its exit code is
  not taken for the new one's.
- A step runs beside the other actions of the node. Starting one, and looking at one, wait for
  each other.
- The supervisor ends a step that takes longer than its `timeout_seconds`, also without the server.
- The supervisor never starts a step. After a reboot it starts the containers of an allocation that
  had come that far, and nothing else.
- A journal that cannot be read stops the node.

## Container safety defaults

The adapter requires immutable `sha256` image references and verifies the
resolved manifest digest after pull. Create applies the goal's CPU and memory
limits, a PID limit of 256, 1024 open files that a process may raise to 524288, `noNewPrivileges`, an empty Linux capability set,
a namespaced cgroup, and the runtime's default seccomp profile. One with a [GPU](gpus.md) may have 4096
processes and threads instead of 256, and gets what the files in `/etc/cdi` and `/var/run/cdi` say, as the last
thing before it is made. They are read for every start, so another driver means another container. Allocation logs
are written under the configured log directory. A container that already exists
is accepted only when its managed, workload, and image labels match the
requested allocation. If they do and its spec differs, it is left from an
earlier attempt and is replaced, unless it is running.

The empty capability set has consequences for images:

- An image that starts as root and then switches to another user fails, because
  switching takes a capability. The stock `nginx` and `postgres` images do this.
  Use a variant that runs as its own user from the start.
- Root in the container cannot read files that belong to another uid unless
  their mode allows it.
- Listening on port 80 works. The node allows low ports inside each allocation's
  own namespace, where they conflict with nothing.

Further confinement is available per node: `--apparmor`, `--run-as`,
`--read-only-root`, and `--user-namespace`. These live on the node rather than in
a goal, so an authorized action can never ask to be confined less than the host
decided.

Every observation the node reports is signed with its enrollment identity key.
The control plane verifies that signature before the evidence advances the world,
so a node cannot report a readiness, spend, or ownership fact it did not measure,
and cannot report one on another node's behalf.

The uid of the copy is in the record too. An action for another copy than the one in the slot is
refused, and every answer about an allocation names the copy.

`allocation.running` means the OCI task started. It does not mean the service
is ready. Readiness must come from a separate process, TCP, or HTTP probe and
be returned as independent evidence before a route or rollout is authorized.

## Jobs

A copy of a job runs once. The node starts its process at most once, never
restarts it, and records how it ended, because containerd forgets an exit code
with a reboot.

- The attempt is written to the desired-state file before the start. If the node
  ends in between, the record says that the job may have run, and it is not
  started again.
- When the start fails and there is no process, the record is taken back and the
  start may be repeated.
- A copy that was started, has no process and left no exit code was cut short by a
  restart. It is reported as ended, with that as the reason.
- Whether to make another attempt is for the control plane, which counts them.

## Allocation networking

Every allocation gets its own network namespace and address from CNI before it
starts. Without that, containers share the host network and two replicas of one
workload contend for the same port, so a node could only ever run one.

The node invokes the standard bridge and host-local plugins rather than
implementing networking itself. CNI is a small, stable runtime-to-plugin
contract, and reimplementing bridge or IPAM logic would mean owning code that is
already mature elsewhere. The calling side is `libcni`, the reference
implementation, for the same reason.

The node creates the namespace, brings its loopback up, and binds it to a file in
`--netns-dir`. The result of the plugins is kept in `--cni-cache`. Both have to be
gone after a reboot, so both belong under `/run`: a kept result without its
namespace would describe a network that no longer exists. Addresses are the
plugins' to remember, on disk, and an allocation gets its own address back.

That bind is a mount, and containerd has to see it. The unit must not have any
setting that gives the service its own view of the mounts, such as `PrivateTmp`
or `ProtectHome`.

`--cni-conf` may hold `<network>.conflist` or `<network>.conf`. Every plugin of a
list runs, so `portmap` or `tuning` can be chained.

## Names

The node writes `/etc/hosts` and `/etc/resolv.conf` for each container, since
images normally have neither.

When `--dns` is an address that containers can reach on port 53, such as the
bridge's `10.42.0.1:53`, it is the only name server they are given. The node answers for
`a4s.internal` itself, and says that there is no such name if it knows none. Such names never
leave the node. All others it passes on to the name servers of `--nameservers`, or the host's
own when it is empty:

- They are asked in turn, beginning with the one that answered last. When one refuses, or
  says nothing for a second, the next one is asked too. After four seconds the client hears
  that the lookup failed, and the log says so at most once a minute.
- Only containers of this node and the host itself are served that way. Anybody else gets a
  refusal. A container is told that there is no such name if its [network policy](control-protocol.md#network-policy) opens no
  address: it could not go there, and [a question can carry data out](security.md#implemented-controls-and-their-limits).
- UDP and TCP both work, for answers of any length. Nothing is cached here.
- One container can have 128 lookups under way, and all together 512. More are dropped, and
  the client asks again by itself.

There is no second server beside it on purpose. musl, the libc of Alpine images, asks all
servers at once and takes the first answer, and the others say that a service name does not
exist. The price is that containers look up names only while the node runs. When it was restarted on
a small server, one lookup failed. Connections go on without it.

Without `--dns`, or with an address that containers cannot use, they are given the servers of
`--nameservers` or of the host directly, and service names do not work. A loopback address in the
host's file is skipped: in a container it would mean the container. On a host with
systemd-resolved the real upstream servers are read instead. With `--dns` the node does the
asking, so `--nameservers 127.0.0.53` is fine too.

The node listens before the bridge has its address, which comes with the first allocation, so
that one finds a name server already.

The names are kept in the file named by `--dns-state`. After a restart the node
serves them again at once, without the server, just as it brings its workloads
back. The server sends the current ones when it is connected.

## Services on other nodes

Containers on different nodes have no route to each other, and none is needed. A
name with a copy on the caller's node resolves to that copy. Otherwise it resolves
to an address that the caller's node has set aside for the service. The node itself
answers there, on the service's port, and carries each connection to a node with a
ready copy:

![The researcher looks up search.a4s.internal. With no local copy, node A returns its own service address, here 10.43.0.3. It forwards TCP 8888 to node B, which checks access and selects a ready copy.](assets/service-connection.svg)

- Any TCP protocol works, and the caller connects to the port the service declares.
  UDP is not carried.
- The two nodes prove to each other the keys they enrolled with. The server tells
  every node the keys of the others with the names. A container can reach the port
  the nodes use and gets nowhere without a key.
- The caller's node reads from the source address which workload is calling. The node
  with the copy asks its own network policy about that workload. Taking a permission
  away ends the connections it allowed, across nodes too.
- A node that does not answer is left out for 15 seconds, and the next one with a
  copy is asked. A connection that is cut is not replayed: the caller sees it end.
- The process carries the traffic. Restarting `a4s node` ends the connections between
  nodes, and new ones work as soon as it is back. Connections within a node are not
  touched.
- When the service closes its side first, the whole connection ends. The caller
  closing its side first is passed on.

It needs `--dns` and `--identity-key` on both nodes, and `address` and
`gateway_port` in the inventory entry of every node that runs copies others call.

`--service-subnet` is the range of the set-aside addresses, `10.43.0.0/24` by
default. Every node can have the same one, since the addresses mean something only on
the node itself. It has to be private and must not overlap `--subnet`. The node adds
a `local` route for it, which says that the host answers there. `--service-state`
keeps which service has which address, so that one a client remembers never comes to
mean another service while unused addresses are left.

A host firewall has to let containers reach the service subnet, which is part of what
[`--open-host-firewall`](#the-hosts-firewall) does, and the other nodes reach the gateway
port. See [start the node](install.md#a-node).

## Copies on other nodes

The gateway of a node forwards to copies on other nodes the same way. For each of them
the node opens a socket, which Caddy connects to as if the copy were there:

![For an approved route, Caddy on node A accepts HTTPS for chat.example.com and connects to a socket for one replica. Node B authenticates the gateway and checks the route, replica and port before forwarding to llama.cpp.](assets/gateway-connection.svg)

- The node with the copy lets the gateway of another node in only if the server told it
  that this gateway serves a route to the workload, and only to the copy that is named
  and on the port it serves on. Network policy is not asked, as it is not for the
  gateway on the copy's own node.
- If the copy or its node does not answer, the gateway's node asks the next copy of the
  route, on whatever node. Nothing of the request was read by then, so that holds for
  every method. A request that was already with a copy that is lost is not repeated,
  except by Caddy where that is safe, as for a GET.
- A node that is silent is noticed after about five seconds. For 15 seconds the others
  are asked first, and then one request tries it again.
- Requests are shared out equally, so each one that goes to another node takes a round
  trip longer, and its first one two. Where nodes are far apart, `allowed_nodes` or
  `required_labels` keep the copies near the gateway.
- Restarting `a4s node` on either side ends the requests that are being carried. While
  it is away on the gateway's node, only copies there are reached.

The sockets are in the directory of `--gateway-upstreams`, and in `/run/a4s-gateway`
without it. Caddy has to see that directory and to be allowed Unix sockets.

## Network policy

The rules of an allocation are in its own network namespace, in the table
`inet a4s`. Everything it sends or receives passes there, whatever network
`--cni-conf` describes, and a container has no capability to change them. The
host's own firewall is not involved. Nothing here can lock an operator out, and
reloading the host's rules does not open a workload. What the policy allows still has to
get past the host, see [the host's firewall](#the-hosts-firewall).

`--nft` is the path or name of nft, and `nft` by default. With `--nft ""`, or where
it is not installed, the node says that it has no firewall and gets no workload that
has a policy. `--nft-dry-run` accepts a policy and enforces nothing.

The rules are put in place after the network is attached and before the process
starts, on every start. The same step gives the neighbours the new address, so an
address that changes hands is trusted by nobody for its former owner. If any of
this fails, the process is not started.

The policy is kept in the file named by `--policy-state`. After a reboot the node
filters its workloads without the server. If the file is damaged, no workload is
started until the server has sent the policy again.

To see what a workload may do, and how many packets were refused:

```bash
nsenter --net=/run/a4s/netns/web-0 nft list table inet a4s
```

## The host's firewall

A host firewall that denies by default also decides about containers. ufw and Docker let
nothing pass the host, which is a container's way to the internet. Where Docker or
Kubernetes has loaded `br_netfilter`, traffic between two containers on the same bridge
goes by there as well. A container then reaches nobody, and is reached by the node only.

With `--open-host-firewall` the node adds what is missing, through `iptables`:

| From a container to | |
| --- | --- |
| Another container of this node | Open |
| The node's own name server, and those of `--nameservers` or the host, port 53 | Open, also on a private network |
| The services in `--service-subnet` | Open |
| The internet | Open |
| Private networks, `100.64.0.0/10` of a tailnet, link-local addresses with a cloud's metadata service | Left to the host's own rules |
| Any other port of the host | Left to the host's own rules |

- It only adds. Nothing gets in from outside, and nothing the host refused to anyone else
  is allowed. What the host lets through by itself stays open, a tailnet included if the
  host forwards to one.
- **It does not replace a network policy.** A workload with a policy may do what the policy
  says and no more. One without a policy gets a way out to the whole internet with this.
- The rules are in the chains `A4S-FORWARD` and `A4S-INPUT`, and one rule at the top of
  `FORWARD` and of `INPUT` leads to each. They are for `--subnet` on the bridge named by
  `--cni-network`, so they fit the network the node makes by itself. A bridge with another
  name in `--cni-conf` is not covered.
- They are there before the node brings its workloads back. The node looks every 30
  seconds whether something has thrown them out, such as a saved ruleset that was loaded
  again. They stay while the node is stopped, because the containers run on.
- Without the option the node takes them away when it starts.
- firewalld decides in tables of its own, and no rule of iptables opens those. Add the
  bridge to a zone there instead.

## Secrets

The server sends the encrypted file along with the first action that needs it, and the
node keeps it in `--secret-dir`. sops opens it with the key in `--age-key`, which the node
makes at its first start. What a workload gets lies in `--secret-root`, which has to be in
memory, and is gone after a reboot. The node then opens the file again, without the server.

- `--sops` names the program, `sops` by default. It has to be 3.12 or later: older ones do
  not know the node's kind of key. A node without it runs everything but workloads with
  such secrets.
- For secrets as environment variables a container starts with the node's own a4s binary,
  which is bound read-only at `/.a4s/start` and becomes the workload's process. That needs a
  static binary, as `scripts/build-release.sh` makes them. The node says in its log if its
  own is not.

## Private registries

`--registry-logins` names a JSON file that maps a registry host to a secret sealed
to this node:

```json
{"ghcr.io": {"secret": "ghcr-pull", "version": "v1"}}
```

The content of the secret is `{"username": "...", "password": "..."}`, sealed with
`a4s seal`. A `version` that is the digest of a sops file works as well. That file then has
the two entries `username` and `password`, and lies in `--secret-dir` as
`sha256-<64 digits>.enc`. The file is read on every pull, so a new version needs
no restart. A host that is not in the file is pulled from anonymously.

## Images that are on the node already

A node asks a registry only for an image that it does not have. A new copy of a service
starts from the one that is there, also while the registry is away, no longer has it, or
refuses the login. To bring an image without a registry, put it in containerd's namespace
`a4s` under the name that the goal uses, with its digest:

```bash
ctr -n a4s images import --platform linux/amd64 app.tar
ctr -n a4s images ls -q | grep app      # ghcr.io/team/app@sha256:...
```

## Logs

One file per allocation in `--log-dir`. At `--log-max-bytes` (10 MiB) it is copied
to `<allocation>.log.1` and emptied, and `--log-keep` (3) copies are kept. A few
lines written during the copy can be lost. Logs stay after an allocation is
deleted.

Readiness probes dial the allocation's own address. Probing loopback would be
wrong twice over: it cannot attribute a measurement to one replica, and it can
succeed against an unrelated process holding the port. When the address is
unknown the probe refuses rather than guessing.

## Build and run on a disposable Linux node

Requirements are containerd 2.x with runc and an installed snapshotter. The
node process needs permission to access the containerd socket and its own state
and log directories.

```bash
go build -o a4s ./cmd/a4s

./a4s node \
  --node-id edge-1 \
  --server control:8443 \
  --identity-key /etc/a4s/node-edge-1 \
  --keyset /etc/a4s/keyset.json \
  --ledger /var/lib/a4s/node-ledger.jsonl \
  --containerd /run/containerd/containerd.sock \
  --namespace a4s \
  --log-dir /var/log/a4s/allocations \
  --cni-bin /opt/cni/bin \
  --subnet 10.42.0.0/24
```

CNI plugins must be installed at `--cni-bin`. Without a network configuration in
`--cni-conf`, the node falls back to a node-local bridge with host-local IPAM,
which is the minimum a workload needs to be reachable from its own node.

The daemon keeps one session with the server and reconnects by itself when it
ends, waiting up to 1 second at first and never more than 30. A refused enrollment is retried
as well, since it is corrected on the server. Workloads and their supervision do
not depend on the session.

The server proves possession of a controller key during enrollment, and the node
of `--identity-key`. The controller keys the node trusts are those in `--keyset`,
or the single one of `--key-id` and `--public-key`. Each action is verified against
them as well. The latest controller epoch the node has served is kept in
`--controller-state`, and earlier ones are refused. See
[controller epochs](control-protocol.md#controller-epochs).

With `--server` empty, the node reads `SignedAction` JSON values from standard
input and writes one `DispatchResult` per input to standard output. That harness
is for isolating the runtime adapter, not the node transport. Key files hold the
raw 32-byte Ed25519 key encoded as standard or unpadded base64.

## Verification

The contract tests use a fake backend and assert that only hardened container
specs cross the runtime boundary. `node/launch_test.go` runs a whole start, a
restarted node and a reboot against fakes that forget what a reboot forgets, and
`node/cni_linux_test.go` does the same for the network plugins. Linux
cross-compilation checks the real
containerd API adapter. The round trip has additionally been run against live
containerd on linux/amd64 and linux/arm64; repeat that on a disposable node when
changing the adapter, since CI cannot.

```bash
go test -race ./...
GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go test -c -o /tmp/a4s-node.test ./node
GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build -o /tmp/a4s ./cmd/a4s
```

## Deliberately missing

- Automatic cleanup of orphaned containerd resources. Orphans are discovered and
  reported, but removal stays an authorized action rather than a node decision.
- Snapshot garbage collection. Unreferenced images are reclaimed against a
  kernel-computed protected set; snapshots are not.
- Non-root containers by default. Seccomp, AppArmor, a pinned uid, a read-only
  root, and user namespaces are all available through the node's sandbox
  profile, but only seccomp is on by default: the others break images not
  written for them, and a default that makes working images fail would push
  operators to disable hardening wholesale.
- Direct node-to-node transfer streaming. A volume moves between nodes through
  the shared backup store rather than a dedicated channel.
- IPv6 allocation addressing. The CNI configuration assumes IPv4.

These are required before running a production workload.
