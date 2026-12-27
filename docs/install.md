# Install a4s

Install a4s on one Linux host with one command, change its settings, remove it, or add nodes. For a walkthrough with a
first application, see [Getting started](getting-started.md).

## Requirements

- Linux on amd64 or arm64 with systemd and cgroup v2, and 2 GB of memory. The installer reserves 768 MB for the system
  and a4s, and offers the rest to workloads
- Root access, and the commands `curl`, `nft`, `iptables`, `ip` and `ss`
- Free TCP ports: 80 and 443 for the gateway, 2019, 7443 and 7480 to 7482 on loopback, and 7470 on the container bridge
- Two unused networks: `172.30.42.0/24` for containers and `172.30.43.0/24` for services

The [support matrix](support-matrix.md) lists tested platforms and versions.

## Install

```bash
curl -fsSL https://github.com/arcbjorn/a4s/releases/latest/download/install.sh | sudo bash
```

The installer checks the host, downloads the latest release and starts a4s. It stops without changing anything if the
host already uses the paths, ports or networks. Run `sudo a4s status` to verify that the server answers.

To read the script first or to choose a version:

```bash
curl -fsSLO https://github.com/arcbjorn/a4s/releases/latest/download/install.sh
less install.sh
sudo bash install.sh --version v0.5.0
```

The installer compares the `a4s` binary with the checksum on the release page. That binary contains the public release
keys and verifies the signature of all parts, including itself. To also verify where the binary was built, download it
and run `gh attestation verify a4s-0.5.0-linux-amd64 --repo arcbjorn/a4s`.

## Settings

Settings are environment variables of the installer, as in `curl ... | sudo ENVIRONMENT=production bash`. To change one,
run the installer again.

| Variable | Description | Default |
| --- | --- | --- |
| `ENVIRONMENT` | `test` or `production`, see [Test and production](#test-and-production) | `test` |
| `CPU_MILLIS` | CPU for all workloads together, in thousandths of a CPU | All CPUs minus 500, at least 500 |
| `MEMORY_MB` | Memory for all workloads together | Host memory minus 768 MB, at least 128 |
| `MEMORY_MAX` | Memory limit for a4s itself, with containerd and Caddy | `400M` |
| `NODE_ID` | Name of the node: lowercase letters, digits and dashes. Do not change it after the first installation | Host name |
| `GATEWAY_PORTS` | Ports of the gateway, separated by spaces. If another program uses 443, set `8443` and use that port in routes | `80 443` |
| `SUBNET`, `SERVICE_SUBNET` | Networks of containers and services | `172.30.42.0/24`, `172.30.43.0/24` |
| `DNS` | Address of the name server for containers | First address of `SUBNET`, port 53 |
| `GPUS` | [GPUs](gpus.md) that containers may use: `auto`, `none`, or names from `a4s gpus`, separated by spaces. `NAME,16000` sets the memory in MB if it cannot be detected | `auto` |
| `METRICS`, `NODE_METRICS` | Address for the [metrics](operations.md#monitoring) of server and node. Set a private address to scrape them from another host. [Updates](upgrading.md#automatic-updates) require `METRICS` | `127.0.0.1:7481`, `127.0.0.1:7482` |
| `RECOVERY_KEY` | Public age key. Enables a daily encrypted [archive](recovery.md) of the control plane | No archives |

The installer stores the settings in `/etc/a4s/install.env` and reuses them. A new run keeps keys, event log and
volumes, and replaces the following:

- The programs. Without `--version`, it installs the latest release without the checks of an [update](upgrading.md).
- The systemd units and `/etc/a4s-server/inventory.json`. Add your own flags and further nodes again after each run.

## File layout

| Path | Content |
| --- | --- |
| `/opt/a4s` | Programs: a4s, containerd, runc, CNI plugins, Caddy, sops |
| `/etc/a4s`, `/etc/a4s-server` | Keys, settings and the inventory |
| `/var/lib/a4s-server` | Event log, its anchor and encrypted secret files |
| `/var/lib/a4s` | State of the node agent, and volumes |
| `/var/log/a4s` | Output of workloads, and the access log of the gateway |
| `a4s-server`, `a4s-node`, `a4s-containerd`, `a4s-caddy` | systemd services, in `a4s.slice` |
| `a4s-update.*`, `a4s-recovery.*` | systemd units for [updates](upgrading.md#automatic-updates) and [archives](recovery.md) |

## Share a host with other software

a4s has its own containerd, CNI plugins and networks, and runs beside Docker, K3s and other container runtimes.

- **Memory:** if the host runs out of memory, the kernel stops a4s before other programs.
- **Firewall:** the node agent [opens the host firewall](node-runtime.md#host-firewall) for its containers only. The CNI
  bridge plugin adds one outbound NAT rule per container and enables IPv4 forwarding.
- **K3s load balancer:** it redirects IPv4 traffic for its ports before the a4s gateway receives it. On the same ports,
  the gateway receives IPv6 traffic only.

**Do not remove K3s with `k3s-killall.sh` or its uninstall script while a4s is installed.** Both delete all NAT rules
that start with `CNI-` and all of `/var/lib/cni`. Workloads of a4s then lose internet access, and their addresses are
assigned twice. Stop the K3s service and its containers, then remove only its `KUBE-` and `FLANNEL-` rules and the
`cbr0` network.

## Uninstall

```bash
curl -fsSL https://github.com/arcbjorn/a4s/releases/latest/download/uninstall.sh | sudo bash -s -- --yes
```

**This deletes all workloads, volumes, certificates and keys.** It keeps the archives in `/var/lib/a4s-recovery` and
leaves IPv4 forwarding enabled.

## Test and production

The server requires `--environment`, which the installer sets from `ENVIRONMENT`. `production` rejects goals that leave
security decisions open:

| Rule | `production` | `test` |
| --- | --- | --- |
| Network policy | Required. An empty policy denies all traffic | Optional |
| User | Not root, unless a [workload grant](control-protocol.md#workload-grants) has `root` | Any |
| `constraints.allowed_nodes`, and `node` of a route | Required | Optional |
| [Signed images](security.md#supply-chain) | Required, unless `--require-signed-images=false` | Only with `--require-signed-images` |
| [Goal file deleted](apps.md#deploy-from-git) from Git | The workload runs until a `remove-goal` approval | The workload is removed |

- The installer requires signed images only if `/etc/a4s-server/image-signers` contains a `.pub` key when it runs.
- A server that requires signed images rejects goals with [`update`](control-protocol.md#update-fields).
- After a change to `production`, existing replicas keep running. A goal that breaks a rule gets no new replicas.

## Add a node

One server controls several nodes. The installer sets up a server with one node. Set up each further node by hand.

A node needs containerd 2.x with runc and a snapshotter, the CNI plugins `bridge` and `host-local`, `nft`, a
synchronized clock, and an unused container network. A node that serves routes also needs Caddy. With the `a4s` binary
of a release, `a4s update fetch --into DIR` downloads and verifies the matching versions of these programs.

1. On the server, replace `127.0.0.1:7443` with a private address, such as `100.64.0.1:7443`, in
   `/etc/systemd/system/a4s-server.service` (`--listen`) and `a4s-node.service` (`--server`).
2. On the new node, create its identity key with `sudo a4s keygen --out /etc/a4s/node-identity`.
3. Copy `node-identity.pub` to the server as `/etc/a4s-server/nodes/NODE_ID.pub`, readable by the user `a4s`. Copy
   `/etc/a4s/keyset.json` from the server to the node.
4. Add the node to the [inventory](#configure-the-server). Run `sudo systemctl daemon-reload` and
   `sudo systemctl restart a4s-server a4s-node`.
5. On the new node, install [`a4s-node.service`](../init/systemd/a4s-node.service), set its
   [flags](#configure-the-node), and start it.
6. Run `sudo a4s status` on the server. It prints `not connected:` while a node is missing.

### Configure the server

[`a4s-server.service`](../init/systemd/a4s-server.service) is a template for a server without the installer. Each role
has its own key. Do not use one key for two roles.

| Key | Create | Private key | Public key |
| --- | --- | --- | --- |
| Server signing key | `a4s keys init --keyset keyset.json --key-id control-1 --out control-1` | Server | `keyset.json` on every node |
| Node identity | `a4s keygen --out node-identity` | Node | `NODE_ID.pub` in `--node-keys` |
| Operator key | `a4s keygen --out ops` | Operator | `KEY_ID.pub` in `--operator-keys` |

The inventory (`--file`) lists every node. The server needs it to read the event log, so back up both together.

```json
{"world": {"revision": 0, "nodes": {
  "edge-1": {"id": "edge-1", "labels": {"pool": "edge"}, "healthy": true,
             "capacity": {"cpu_millis": 4000, "memory_mb": 8192},
             "gpus": [{"device": "nvidia.com/gpu=0", "memory_mb": 24564}],
             "address": "100.64.0.2", "gateway_port": 7444}
}}}
```

`gpus`, `address` and `gateway_port` are optional. The last two make services reachable
[from other nodes](node-runtime.md#services-across-nodes).

| Flag of `a4s server` | Description |
| --- | --- |
| `--event-log`, `--anchor` | Event log, and the external record of its last entry |
| `--listen` | Address for nodes. The connection is encrypted, and both sides authenticate with their keys |
| `--api` | Address of the operator API. It has no TLS, so bind it to loopback or reach it through a tunnel |
| `--metrics` | Address for [metrics](operations.md#monitoring), without authentication |
| `--image-signers`, `--workload-policy` | Public keys of image builders, and [workload grants](control-protocol.md#workload-grants) |
| `--git-remote`, `--git-release` | [Goals](apps.md#deploy-from-git) and [a4s version](upgrading.md#automatic-updates) from Git |

`a4s help server` and `a4s help node` list all flags. With `--status`, the server reads the event log, prints a summary
and exits.

### Configure the node

| Flag of `a4s node` | Description | Default |
| --- | --- | --- |
| `--node-id`, `--server` | Name in the inventory, and address of the server | Required |
| `--identity-key`, `--keyset` | Private key of the node, and trusted server keys | Required |
| `--subnet` | Container network | `10.42.0.0/24` |
| `--dns` | Name server for containers: the first address of `--subnet`, such as `10.42.0.1:53`. Required for service names | Disabled |
| `--open-host-firewall` | Allow container traffic on hosts with ufw, Docker or Kubernetes | Disabled |
| `--gpus` | GPUs for containers, with the names from the inventory, separated by commas | None |
| `--gateway-admin` | Admin API of Caddy, such as `127.0.0.1:2019`. Required to serve routes | Disabled |
| `--registry-logins` | Logins for private registries, see below | Disabled |

If the host firewall denies incoming traffic, open `gateway_port` for the private network only, for example with
`sudo ufw allow in on tailscale0 to any port 7444 proto tcp`.

The node agent does not start with invalid flags, a damaged ledger, or without its key or containerd. Its log names the
cause.

### Log in to a private registry

Encrypt the login for the node, and reference it in the file for `--registry-logins`. See
[Private registries](node-runtime.md#private-registries) for the format.

```bash
umask 077
printf '{"username":"%s","password":"%s"}' "$REGISTRY_USER" "$REGISTRY_TOKEN" > pull.json
sudo a4s seal --secret ghcr-pull --version v1 --node edge-1 \
  --node-key /etc/a4s/node-identity.pub --in pull.json --out /var/lib/a4s/secrets
rm pull.json
echo '{"ghcr.io": {"secret": "ghcr-pull", "version": "v1"}}' | sudo tee /etc/a4s/registries.json
```

### Adapt the systemd units

- **Do not add settings to the node unit that create a mount namespace,** such as `PrivateTmp`, `ProtectSystem` or
  `ProtectHome`. containerd then cannot access the network namespaces, and containers with a network do not start.
- Both templates use `/var/lib/a4s`. On a host with server and node, set another `StateDirectory` and matching paths for
  the server.
