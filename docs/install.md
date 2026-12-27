# Installing

One command for one host, what it puts there, and how to set up several hosts.

## Install

```bash
curl -fsSL https://github.com/arcbjorn/a4s/releases/latest/download/install.sh | sudo bash
```

It needs Linux with systemd and cgroup v2, `curl`, `nft`, `iptables`, `ip` and `ss`. It gets the newest
release, checks the signature of everything in it, and starts a4s. [Getting started](getting-started.md)
goes on from there.

To read it first, or for a version of your choice:

```bash
curl -fsSLO https://github.com/arcbjorn/a4s/releases/latest/download/install.sh
less install.sh
sudo bash install.sh --version v0.5.0
```

The first program is compared with the checksum on the release page. It has the public keys of a4s built in and
checks the rest, itself included. To check that first program against its source as well:
`gh attestation verify a4s-0.5.0-linux-amd64 --repo arcbjorn/a4s`.

### Settings

Settings are variables in front of `bash`: `curl ... | sudo ENVIRONMENT=production bash`. They are kept in
`/etc/a4s/install.env`, so an installation that runs again does not lose them.

| Variable | Says | Without it |
| --- | --- | --- |
| `ENVIRONMENT` | `production` refuses goals that leave their network policy, user or node open, and ends no app because its file is gone from git. See [below](#test-or-production) | `test` |
| `CPU_MILLIS`, `MEMORY_MB` | What all workloads may use together, in thousandths of a processor and in megabytes | half a processor and 768 MB less than the host has |
| `NODE_ID` | The name of the node | that of the host |
| `RECOVERY_KEY` | The public half of an age key. With it the whole controller is packed every day, see [recovery](recovery.md) | no archives |
| `GPUS` | Which [GPUs](gpus.md) containers may get: `none`, or names as `a4s gpus` lists them, with spaces between | `auto`, which is all that the files of the vendors describe |
| `METRICS`, `NODE_METRICS` | Where Prometheus may read the metrics of the server and the node, such as `100.64.0.7:7481` | nowhere |
| `GATEWAY_PORTS` | The ports for visitors, which have to be free. Where something else has 443, say `8443` and give routes that port | `80 443` |
| `SUBNET`, `SERVICE_SUBNET` | The networks of containers and services | `172.30.42.0/24`, `172.30.43.0/24` |
| `MEMORY_MAX` | What a4s itself may use | `400M` |

Everything else is an option of the [server and the node](#several-hosts), in their units. Changes there stay until
the installer runs again.

### What is where

| Path | Has |
| --- | --- |
| `/opt/a4s` | the programs: a4s, containerd, runc, the CNI plugins, Caddy, sops |
| `/etc/a4s`, `/etc/a4s-server` | keys, settings and the inventory |
| `/var/lib/a4s-server` | the event log, which is the one thing that everything else follows from |
| `/var/lib/a4s` | what the node remembers, and volumes |
| `/var/log/a4s` | what apps print, and the requests of visitors |
| `a4s-server`, `a4s-node`, `a4s-containerd`, `a4s-caddy` | the services, together in `a4s.slice` |
| `a4s-update.*` | [updates](upgrading.md#a4s-updates-itself) |

### Next to something else

It can share a host with K3s, Docker or anything else that runs containers.

- a4s gets its own containerd, CNI plugins and networks. It stops before it changes anything if the host
  already uses those networks, paths or ports. Ports 80 and 443 have to be free, or others under `GATEWAY_PORTS`.
- a4s is the first to be stopped when the host runs out of memory.
- It opens the host's firewall for its containers and for nothing else, with
  [`--open-host-firewall`](node-runtime.md#the-hosts-firewall). The bridge plugin adds one
  outbound NAT rule per container. Removal takes all of them away.
- A K3s load balancer takes its own IPv4 address before the host sees it, so a gateway of a4s can have IPv6
  on the same machine.
- **Do not take K3s away with its own `k3s-killall.sh` or uninstall script while a4s is there.** They delete every
  NAT rule whose name starts with `CNI-` and all of `/var/lib/cni`, which the bridge plugin uses
  for a4s as well: the apps lose the internet and their addresses are given out twice. Stop its
  service and containers, and remove only its own rules (`KUBE-`, `FLANNEL-`) and networks (`cbr0`).

### Remove it

```bash
curl -fsSL https://github.com/arcbjorn/a4s/releases/latest/download/uninstall.sh | sudo bash -s -- --yes
```

This takes everything away, with all apps, their volumes and their certificates. Archives of the controller in
`/var/lib/a4s-recovery` stay.

## Test or production

`--environment` says what the control plane is for, and a server does not start without it.
`production` refuses what a goal leaves open: a goal has to state its network policy, a user other than
root, the nodes it may run on and the node of its route, and its image has to be
[signed](security.md#supply-chain-requirements). A policy may be empty, which lets nobody in
and nothing out. A grant with `root` in the
[workload policy](control-protocol.md#grants-for-single-workloads) lets a workload start as root, and
`--require-signed-images=false` lifts the last rule, which goals with `update` need. A goal
that was accepted before goes on as it runs, and gets no new copies until it says what is
missing. With `test` none of this applies.

## Several hosts

One server decides for several nodes. The installer sets up a host with both; a further node is set up by hand,
with the units in [`init/systemd`](../init/systemd) and the paths of your choice.

Every node needs what the first one has: containerd 2.x with runc and a snapshotter, the CNI plugins `bridge` and
`host-local`, `nft`, a clock that is right, and an allocation network that nothing else on the host uses. A node with
a gateway needs a Caddy of its own. The [support matrix](support-matrix.md) has the versions.

### Keys

There are three identities. Do not use one for another.

```bash
# Controller signing keyset. The private key stays on the server.
a4s keys init --keyset /etc/a4s/keyset.json --key-id control-1 --out /etc/a4s/control-1

# Node identity. The node proves possession of this during enrollment.
a4s keygen --out /etc/a4s/node-edge-1

# Operator key. Authority for API requests originates here.
a4s keygen --out ~/.a4s/ops
```

Distribute the keyset (public parts) to every node, `node-edge-1.pub` to the
server's `--node-keys` directory, and `ops.pub` to its `--operator-keys`
directory. A node absent from `--node-keys` cannot enroll.

Rotate the controller key with `a4s keys rotate` and retire the old one only
after every node holds the new keyset; see [upgrading](upgrading.md).

### The server

The inventory says which nodes there are and what they have. It is part of what history is read with, so keep it
together with the event log. Each node has an entry. One with [GPUs](gpus.md) lists them as `"gpus": [{"device": "nvidia.com/gpu=0", "memory_mb": 24564}]`, and
its node agent is told the same names with `--gpus`:

```json
{"world": {"revision": 0, "nodes": {
  "edge-1": {"id": "edge-1", "labels": {"pool": "edge"}, "capacity": {"cpu_millis": 4000, "memory_mb": 8192}, "healthy": true}
}}}
```

```bash
a4s server \
  --event-log /var/lib/a4s-server/events.log --anchor /var/lib/a4s-server/anchor.jsonl \
  --file /etc/a4s-server/inventory.json \
  --signing-key /etc/a4s-server/control-1 --key-id control-1 \
  --listen 100.64.0.1:7443 --node-keys /etc/a4s-server/nodes \
  --api 127.0.0.1:7480 --operator-keys /etc/a4s-server/operators \
  --environment production --image-signers /etc/a4s-server/image-signers
```

Nodes always connect through an encrypted channel. Only ones of a very old version
do not, and `--require-encryption=false` would let them. The operator API has no TLS
of its own, so bind it to localhost or a trusted interface and reach it over an
authenticated tunnel: request authenticity does not depend on the transport, but
confidentiality does, and so does the integrity of most of what the server sends back.
The history a standby gets is signed.

What a build makes of a history, without starting anything:

```bash
a4s server --event-log /var/lib/a4s-server/events.log --file /etc/a4s-server/inventory.json --environment production --status
```

### A node

```bash
a4s node \
  --node-id edge-1 --server 100.64.0.1:7443 \
  --identity-key /etc/a4s/node-edge-1 --keyset /etc/a4s/keyset.json \
  --containerd /run/containerd/containerd.sock --namespace a4s \
  --ledger /var/lib/a4s/node-ledger.jsonl --desired-state /var/lib/a4s/desired-state.jsonl \
  --log-dir /var/log/a4s/allocations --cni-bin /opt/cni/bin --subnet 10.42.0.0/24
```

Two options are worth adding on most nodes. `--dns 10.42.0.1:53`, the bridge's
address, makes the node their name server. Service names work then, and services on
[other nodes](node-runtime.md#services-on-other-nodes) can be reached. For that, give each
node its tailnet `address` and a free `gateway_port` in the server's inventory. Where
the host has a firewall that denies by default, open that port to the tailnet only:

```bash
ufw allow in on tailscale0 to any port 7444 proto tcp
```

`--open-host-firewall` is the other one, for the same hosts. ufw refuses what passes the
host, and Docker drops it, so containers have no way out and, beside Docker or
Kubernetes, none to each other. With this option the node lets them through, and nobody
else. See [the host's firewall](node-runtime.md#the-hosts-firewall).

`--registry-logins` names
the login for each private registry; see
[private registries](node-runtime.md#private-registries):

```bash
printf '{"username":"%s","password":"%s"}' "$USER_NAME" "$TOKEN" > pull.json   # mode 0600
a4s seal --secret ghcr-pull --version v1 --node edge-1 \
  --node-key /etc/a4s/nodes/edge-1.pub --in pull.json --out /var/lib/a4s/secrets
rm pull.json
echo '{"ghcr.io":{"secret":"ghcr-pull","version":"v1"}}' > /etc/a4s/registries.json
```

A node does not start with a configuration that is wrong, without its key or containerd, or with a ledger that is
damaged. It says which.

### The units

`init/systemd/a4s-server.service` runs the control plane as an unprivileged
`a4s` user with `ProtectSystem=strict`, an empty capability set, and a
`@system-service` syscall filter. It needs only its state directory and its keys.

`init/systemd/a4s-node.service` cannot be unprivileged: it drives containerd,
creates network namespaces, and installs nftables rules in them. Its
`CapabilityBoundingSet` names exactly the capabilities that work needs and drops
the rest, which is the meaningful confinement available to a process that must be
able to do those things.

Do not harden the node unit with `PrivateTmp`, `ProtectHome`, `ProtectSystem` or
any other setting that gives it a mount namespace of its own. The network
namespaces it creates are mounts, and containerd would not see them.

Both units keep their state in `/var/lib/a4s`, the server as `a4s` and the node
as root, and systemd gives the directory to whichever starts last. On a host that
runs both, give the server another `StateDirectory` and matching paths.

Both stop with SIGTERM and are given 30 seconds to unwind. Stopping either is not
an outage: containers keep running, though with `--dns` they cannot look up names while the
node is stopped. The node holds no workload process as a child.
