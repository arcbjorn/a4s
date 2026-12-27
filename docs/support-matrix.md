# Support matrix

What this build is known to work against, and what it deliberately does not
support. "Supported" here means the combination is exercised by CI or has been
run by hand; it does not imply production readiness. See
[project status](project-status.md) for maturity.

## Toolchain

A [release](releasing.md) names one version of each part that a host runs, in
[`release/parts.json`](../release/parts.json), and that set is what was tested together. The
table says what else should work. Which versions of a4s go together is in
[upgrading](upgrading.md#which-versions-go-together).

| Component | Version | Notes |
| --- | --- | --- |
| Go | 1.27 or later | CI and release builds use the patch level in `.go-version`. |
| containerd | 2.3.x, 2.4.x | The node uses the official v2 Go client. A service, its restart and a reboot were run by hand on 2.4.4. v1 is not supported: the client API differs. |
| runc | 1.1 or later | Whatever containerd is configured to use. a4s does not invoke runc directly. |
| CNI plugins | 1.4 or later | The node invokes the plugin binaries in `--cni-bin` through `libcni`, with its own `bridge` and `host-local` configuration unless `--cni-conf` has one. The bridge plugin needs `iptables` or `nft` for outbound NAT. Run by hand with 1.10.0. |
| nftables | 1.0 or later | Needed for workloads with a network policy, and used where `nft` is found. The rules use an `inet` table, `ct state`, `ct direction` and `reject`. Run by hand with 1.0.9. |
| iptables | 1.8 or later | Only with `--open-host-firewall`, in its nftables or its older variant. Both run in the checks, with 1.8.10. |
| Caddy | 2.7 or later, 2.8 for `--gateway-upstreams` | Only when `--gateway-admin` is set. The node drives the admin API. Weighted upstreams need the `weighted_round_robin` policy. Run by hand with 2.11.9. |
| git | 2.30 or later | Only when `--git-remote` is set. The server invokes the binary; there is no shell involved and every call is timed out. |
| SQLite | embedded 3.54.1 | Provided by `modernc.org/sqlite`, a pure-Go implementation. No system SQLite is used and no CGO is required. |
| sops | 3.12 or later | Only for secret files. |
| Container Device Interface | files up to 1.1 | Only for [GPUs](gpus.md). Written by NVIDIA Container Toolkit 1.12 or later, or AMD Container Toolkit. Not run by hand with either yet. |
| kube-apiserver, kine | 1.38, 0.18 | Only with the [Kubernetes API](kubernetes-api.md) in front. |
| libSQL / Turso | untested | The schema is deliberately restricted to SQL libSQL also implements, so moving should be a driver and DSN change rather than a rewrite. Not exercised against a libSQL server. |

## Platforms

| Target | Server | Node | Notes |
| --- | --- | --- | --- |
| linux/amd64 | supported | supported | CI installs it on Ubuntu 22.04 and 24.04 and runs apps there. |
| linux/arm64 | supported | supported | The same on Ubuntu 24.04. |
| darwin/arm64 | supported | unsupported | The operator CLI and server run; the container runtime refuses to start. |
| darwin/amd64 | supported | unsupported | As above. |
| windows | unsupported | unsupported | Not built and not tested. |

The node's container, network, and volume adapters are behind a Linux build
tag. On other platforms `a4s node` reports that the containerd runtime adapter
requires Linux rather than failing obscurely later.

## Kernel features

The node needs these when the corresponding feature is enabled:

| Feature | Requirement |
| --- | --- |
| Containers | cgroup v2, overlayfs or the configured snapshotter |
| Allocation networking | network namespaces, veth, bridge, IP forwarding |
| Network policy | nftables with `inet` family support and connection tracking, `NET_ADMIN` and `SYS_ADMIN` to enter a container's network |
| Volumes | a filesystem supporting the configured volume root |

## Verifying a host

```bash
# Toolchain and platform of a built binary.
a4s version --json

# Install network policy on a real kernel and send packets through it.
./scripts/check-nftables.sh
```

The firewall test runs in a temporary network namespace. It requires root
with `nft`, `iptables`, `ip` and `unshare` on Linux, or Docker with permission to run a
disposable privileged container. A namespace creation failure stops the check.

## What is not supported

- Being a Kubernetes distribution. The [original API can be put in front](kubernetes-api.md), and what
  does not work with it is listed there. [`a4s convert`](kubernetes.md) turns a fixed set of Kubernetes objects into goals
  and back. Custom resources and operators are not among them.
- Multi-server control planes. One server owns the event log; there is no
  consensus or failover.
- IPv6 allocation addressing. The CNI configuration and policy compiler both
  assume IPv4.
- Rootless or user-namespaced containers.
- containerd v1, Docker, or Podman as the runtime.
- Sharing one event log between two servers. A local advisory lock
  excludes a second writer. Leader election remains unsupported.
