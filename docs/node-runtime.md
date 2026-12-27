# Node runtime

What happens on a host that runs `a4s node`: how actions are executed, what a container gets, how traffic flows, and
what continues when the server is away.

`a4s help node` lists all flags. [Installation](install.md#add-a-node) shows how to start a node, and the
[security model](security.md) describes what a node is trusted with.

## Components

| Process | Unit from the installer | Responsibility |
| --- | --- | --- |
| Node agent, `a4s node` | `a4s-node` | Executes signed actions, supervises replicas, measures readiness. Runs as root with a limited capability set |
| containerd 2.x with runc | `a4s-containerd` | Stores images and runs containers, in the namespace `a4s` |
| Caddy | `a4s-caddy` | Gateway. Serves routes and obtains certificates. Only on nodes with `--gateway-admin` |

The node agent runs the CNI plugins `bridge` and `host-local`, `nft`, `iptables` and `sops` 3.12 or later. Containers
are not its child processes and keep running while it is stopped.

## Action execution

Every change arrives as a signed action. The node agent verifies the signature, the target node and the expiry, and then
looks up the idempotency key in its ledger:

![A node checks the signed start request for researcher-0. A new key allows dispatch after safety checks. A valid retry with the same key and work returns the stored result. Reusing the key for different work fails.](assets/node-dispatch.svg)

Several actions prepare a replica, and the last one starts it. Until then, the node agent only records what it was told:

| Action | Recorded on disk | Effect |
| --- | --- | --- |
| `create_allocation` | Image, limits, port, command, arguments, environment, files | None |
| `attach_volume` | The volume and its owner | None |
| `mount_secret` | Name, version and path | Decrypts the value into memory |
| `attach_network` | The address | Creates the network namespace and runs the CNI plugins |
| `start_allocation` | That the replica should run | Restores whatever is missing, applies the network policy, builds the container and starts it |

- A restart after a crash or a reboot takes the same path as the first start. A start fails if a recorded volume,
  secret, address or network policy cannot be put in place.
- Changes to replicas run one after another. Image pulls and readiness probes run in parallel.
- The ledger is written after the action succeeds. A crash in between can repeat an action, so each one is idempotent.
- Every action names the unique ID of its replica, so a late action never affects the successor of that replica.

## Containers

### Container defaults

| Setting | Value |
| --- | --- |
| CPU and memory | From the goal, enforced through cgroup v2 |
| Processes and threads | 256, or 4096 with a GPU |
| Open files | 1024, which a process can raise to 524288 |
| Privileges | No capabilities, `noNewPrivileges`, default seccomp profile. See [container sandbox](security.md#container-sandbox) |
| Low ports | A process can listen on ports below 1024 without a capability |
| Hostname | The name of the replica, such as `web-0` |
| `/etc/hosts`, `/etc/resolv.conf` | Written by the node agent |
| Stop | `SIGTERM`, then `SIGKILL` after 30 seconds. With `containers`, `stop_signal` and `termination_seconds` change this |

Without capabilities, an image that starts as root and then switches to another user fails, such as the standard `nginx`
and `postgres` images. Use a variant that starts as its final user. Root in a container cannot read files of other
users unless their mode allows it.

A container with a [GPU](gpus.md) also gets what the CDI files in `/etc/cdi` and `/var/run/cdi` define at its start.

In a workload with [`containers`](control-protocol.md#containers), the containers of a replica are named
`REPLICA.CONTAINER`. They share one network namespace, but each gets only the volumes, configs and secrets that it
mounts. If one ends, only that one starts again. A stop signals all of them at the same time.

### Init steps and jobs

The node agent writes each attempt at an init step to a journal before it creates the container, so an attempt runs at
most once:

| Observation | Reported state |
| --- | --- |
| No journal entry | `waiting` |
| Entry, and the process runs | `running` |
| Entry, and the process ended | `succeeded` or `failed`, with the exit code |
| Entry, but no process and no exit code, for example after a reboot | `unknown`. [An operator decides](apps.md#recover-from-a-failed-init-step) |

The node agent ends a step after its `timeout_seconds` (600 by default), also without the server. It never starts a step
on its own. After a reboot, only replicas whose steps were complete start again. An attempt that failed before a process
existed is removed from the journal and can be repeated.

For a [job](control-protocol.md#scheduled-workloads), the node agent starts each replica at most once and records its
exit code on disk. A replica that a reboot interrupted is reported as ended, without an exit code. The server decides
about a retry.

### Readiness probes

A started container is not ready until it passes its `process`, `tcp`, `http` or `exec` probe. The node agent probes the
address of the replica, never loopback. HTTP probes accept status 200 to 399 and do not follow redirects. A probe that
cannot be performed is reported as an error, not as "not ready".

## Networking

### Replica network

Every replica has its own network namespace and IPv4 address, which it keeps after a reboot. IPv6 is not supported. By
default, the node agent creates the bridge `a4s0` with outbound NAT and assigns addresses from `--subnet`. The default
is `10.42.0.0/24`, the installer uses `172.30.42.0/24`. To use another network, put `NETWORK.conflist` or `NETWORK.conf`
into `--cni-conf` and name it with `--cni-network`.

containerd must see the network namespaces, which are mounts. The unit of the node agent therefore must not have a
[mount namespace of its own](install.md#add-a-node).

### DNS

Set `--dns` to the address of the bridge, such as `10.42.0.1:53`, to make the node agent the only DNS server of its
containers. The installer does this.

| Name | Answer |
| --- | --- |
| `WORKLOAD.a4s.internal` | A ready replica on this node, or a [service address](#services-across-nodes). Never forwarded to other servers |
| `models.node.a4s.internal` | The [model gateway](#model-gateway) of this node |
| Other names | Forwarded to `--nameservers`, or to the DNS servers of the host if the flag is empty |
| Other names, if the network policy lists no address range | Forwarded for the hosts in `to_host` rules. Otherwise "No such name". See the [DNS rule and its limits](security.md#dns) |

- Only containers of this node and the host itself get forwarded answers. UDP and TCP are supported, without a cache.
- The next upstream server is asked after a rejection or 1 second. A lookup fails after 4 seconds.
- One container can have 128 lookups in progress, all containers together 512. Additional queries are dropped.
- Without `--dns`, workloads with external egress use the upstream servers directly, and other workloads have no DNS.
  Service names and services across nodes do not work.

### Network policy enforcement

The rules of a [network policy](control-protocol.md#network-policy) are in the nftables table `inet a4s` in the network
namespace of each replica. They do not depend on the host firewall. The node agent installs them before the process
starts. If this fails, the process does not start. A node without `nft`, or with `--nft-dry-run`, gets no workloads that
have a policy. To list the rules and the number of denied packets of a replica:

```bash
sudo nsenter --net=/run/a4s/netns/web-0 nft list table inet a4s
```

For a `to_host` rule, the DNS server of the node adds the public IPv4 addresses in an answer to the set `hosts` of the
replica that asked, before it returns the answer. An address stays in the set for at least one hour after the last
lookup. Open connections continue after that, until the policy changes. The addresses are kept across a restart of the
node agent.

### Model gateway

The node agent forwards requests of containers to language models. See [agents](agents.md#connect-the-agent) for its use
and the [security model](security.md#model-gateway) for its rules.

- It listens on the address of `--dns`, port 7470. `--models ADDRESS:PORT` changes this, and an empty value disables it.
  A node without it does not start workloads with `models`.
- Only replicas whose goal has `models` can connect. Their firewall rules allow this one port of the node.
- For a local model, it connects to a ready replica of the workload on any node.
- A provider has 30 minutes to start its response. Connections to providers are reused.
- When the node agent stops, responses in progress have 5 seconds to complete. The rest is canceled and estimated.
- Usage per workload, model and day is stored in `model-usage.json` when a request ends, at most once per second, for
  31 days.

## Services across nodes

Containers on different nodes have no direct route to each other. If a service has no ready replica on the node of the
caller, its name resolves to a service address on that node. The node agent accepts connections there and forwards them
to a node with a ready replica:

![The researcher looks up search.a4s.internal. With no local copy, node A returns its own service address, here 10.43.0.3. It forwards TCP 8888 to node B, which checks access and selects a ready copy.](assets/service-connection.svg)

This requires `--dns` and `--identity-key` on both nodes. A node whose replicas others call also needs an `address`
and a `gateway_port` in the [inventory](install.md#add-a-node). The other nodes must be able to reach that port.

- All TCP protocols work. UDP is not supported.
- Both nodes authenticate with their enrolled keys. The node with the replica checks its network policy for the calling
  workload. If a permission is removed, existing connections end.
- A node that does not answer is tried last for 15 seconds. An interrupted connection is not resumed.
- When the service closes its side of a connection first, the whole connection ends.
- Restarting a node agent ends the connections between nodes that it carries. Connections within a node continue.
- `--service-subnet` sets the range of service addresses: `10.43.0.0/24` by default, `172.30.43.0/24` with the
  installer. It must be private and must not overlap `--subnet`. All nodes can use the same range.

## Gateway

The gateway is a Caddy instance that the node agent configures through its admin API. The server decides which replicas
receive traffic, and the node agent verifies the local ones. Every 10 seconds it checks the configuration of Caddy and
restores it if necessary, without the server. Caddy reaches replicas on other nodes through one Unix socket each:

![For an approved route, Caddy on node A accepts HTTPS for chat.example.com and connects to a socket for one replica. Node B authenticates the gateway and checks the route, replica and port before forwarding to llama.cpp.](assets/gateway-connection.svg)

- The other node accepts a gateway only for workloads whose route that gateway serves. The network policy of the
  workload does not apply to requests from a gateway.
- If a replica on another node cannot be reached, the request goes to the next replica of the route. A request that a
  replica already received is not repeated, unless Caddy considers it safe, as for `GET`.
- A silent node is detected after about 5 seconds and tried last for 15 seconds.
- Requests are distributed equally, regardless of distance. Use `allowed_nodes` or `required_labels` to keep replicas
  close to the gateway.
- While the node agent of the gateway is stopped, only replicas on the same node are reached.

With `--gateway-upstreams DIRECTORY`, Caddy 2.8 or later reads replica addresses from files, so replacing a replica does
not reload it. The sockets are in the same directory, or in `/run/a4s-gateway` without the flag. Caddy must be able to
read the directory and connect to Unix sockets.

## Host firewall

A host firewall that denies forwarded traffic, such as ufw or the rules of Docker, also blocks containers. With
`--open-host-firewall`, which the installer sets, the node agent adds `iptables` rules for its own bridge and subnet.

| Traffic from a container to | Result |
| --- | --- |
| Other containers on the node | Allowed |
| DNS servers of the containers and of the host, port 53 | Allowed, also in private networks |
| Service addresses in `--service-subnet` | Allowed for TCP |
| The internet | Allowed |
| Private networks, the tailnet range `100.64.0.0/10`, link-local addresses including metadata services, other ports of the host | Decided by the rules of the host |

- The rules never allow new connections from outside, and they do not replace a network policy.
- They are in the chains `A4S-FORWARD` and `A4S-INPUT`. The node agent checks them every 30 seconds. They stay active
  while it is stopped, and it removes them when it starts without the flag.
- Not covered: a bridge that `--cni-conf` names differently, and firewalld. Add the bridge to a zone of firewalld.

## Volumes

A volume is a directory below `--volume-root`, on one node. The node agent records its owner in `--volume-state`.

- Only one replica can hold a volume for writing. Each change of the owner increases its generation, and a replica with
  an older generation cannot start.
- Other workloads can mount it read-only with `shared`, if its `readers` allow them.
- Without `containers`, the files are given to the user that the process runs as. With `containers`, the directory is
  created for its `owner`, and existing files keep their owners.
- a4s never deletes a volume and does not move it to another node. The server does not use volume snapshots or
  `--backup-root`. [Back up data](apps.md#back-up-data) with a job.

## Secrets

The server sends an encrypted file with the first action that needs it. The node agent stores it in `--secret-dir` and
decrypts it with `sops` and its own key in `--age-key`, which it creates at the first start. Decrypted values are in
`--secret-root`, which must be on a tmpfs. After a reboot, the node agent decrypts the files again without the server.

For secrets as environment variables, the container starts with the `a4s` binary of the node, mounted read-only at
`/.a4s/start`. It sets the variables and then replaces itself with the process. This requires a static binary, as in the
releases.

## Images

The node agent contacts a registry only for an image that is not on the node. To add an image without a registry, import
it into the namespace `a4s` under the name and digest that the goal uses:

```bash
sudo /opt/a4s/bin/ctr --address /run/a4s-containerd/containerd.sock -n a4s \
  images import --platform linux/amd64 app.tar
```

### Private registries

`--registry-logins` names a JSON file that maps each registry host to a secret of this node:

```json
{"ghcr.io": {"secret": "ghcr-pull", "version": "v1"}}
```

The secret contains `{"username": "...", "password": "..."}`. Store it in `--secret-dir`, in one of two forms:

- `SECRET.VERSION.sealed`, created with `a4s seal`
- `sha256-DIGEST.enc`, a sops file with the entries `username` and `password`. Its `version` is `sha256:DIGEST`

The files are read for each pull, so a change needs no restart. Registries that are not listed are used without a login.
If a listed login cannot be decrypted, the pull fails.

## Logs

Each container writes to `REPLICA.log` or `REPLICA.CONTAINER.log` in `--log-dir`. At 10 MiB (`--log-max-bytes`), the
content moves to `.log.1` and the file is emptied. 3 old files are kept (`--log-keep`). Lines written at that moment can
be lost. Logs stay after a replica is deleted.

## Supervision and outages

At startup and every 10 seconds (`--supervise-interval`), the node agent compares the running containers with its record
and starts what is missing. It restarts a replica at most 5 times in 10 minutes, with a delay of 5 seconds to 2 minutes.
It never adds a workload, changes an image or restarts what the server stopped.

| Situation | What continues | What does not |
| --- | --- | --- |
| The server is unreachable | Replicas, local restarts, routes, names, network policies and connections between nodes | New placements, updates, job runs, new or changed routes |
| The node agent is stopped | Containers, and routes to replicas on the same node | Name lookups, restarts, traffic between nodes, log rotation |
| The host rebooted | Networks, addresses, policies, secrets and replicas are restored, without the server | Interrupted jobs and init steps are not repeated |
| The node is out of contact for 5 minutes | Its replicas keep running with their secrets and network access | The server cordons it and replaces replicas without volumes on other nodes, unless `node_loss` is `wait` |

The node agent retries a lost connection at least every 30 seconds, also after a rejected enrollment. It serves only the
latest [controller epoch](control-protocol.md#controller-epochs) it has met. When it returns after its replicas were
replaced, the server has the old ones removed.

## State files

Defaults, relative to `/var/lib/a4s` unless a path is given:

| File | Flag | Content | If it is damaged |
| --- | --- | --- | --- |
| `node-ledger.jsonl` | `--ledger` | Results of completed actions | The node agent does not start. An incomplete last line is removed |
| `desired-state.jsonl` | `--desired-state` | Replicas that should run | The node agent does not start |
| `volume-state.jsonl` | `--volume-state` | Owner and generation of volumes | The node agent does not start |
| `init-journal.jsonl` | `--init-journal` | Attempts of init steps | The node agent does not start |
| `controller.json` | `--controller-state` | Latest controller epoch | The node agent does not start |
| `network-policy.json` | `--policy-state` | Network policies | No workload starts until the server sends them again |
| `network-policy-hosts.json` | `--policy-hosts` | Addresses opened by `to_host` rules | Workloads have to look up the hosts again. Reported like a damaged policy |
| `model-usage.json` | `--model-usage` | Use of [models](#model-gateway) per workload and day | The node agent does not start |
| `service-zone.json` | `--dns-state` | Service names | No service names until the server sends them again |
| `service-addresses.json` | `--service-state` | Service addresses | Services get new addresses |
| `routes.json` | `--route-state` | Published routes | The gateway stays as it is until the server sends them again |
| `age-key.txt` | `--age-key` | Private key for secret files | Secret files cannot be decrypted |
| `volumes/`, `secrets/`, `scratch/` | `--volume-root`, `--secret-dir`, `--scratch-dir` | Volumes, encrypted secrets, scratch space on disk | |
| `/run/a4s/` | `--netns-dir`, `--cni-cache`, `--secret-root`, `--file-root` | Namespaces, network results, decrypted secrets, files | Rebuilt after each reboot |

Do not delete these files. A missing file counts as empty: without `network-policy.json`, workloads start unfiltered
until the server is back. [Recovery archives](recovery.md) include them. See [operations](operations.md) for repairs.

## Limitations

- Unused images, snapshots and logs stay on the disk.
- Containers in the namespace `a4s` without a record on the node are neither reported nor removed.
- A local restart is logged and counted in the metric `a4s_allocation_restarts`, but not recorded in the event log.
- Without `--server`, the node agent reads signed actions from standard input. This mode is only for tests.
