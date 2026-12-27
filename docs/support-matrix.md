# Support matrix

Platforms and versions that a4s runs on, and how each is tested. For the maturity of features, see
[project status](project-status.md).

| Status | Meaning |
| --- | --- |
| Tested in CI | A workflow installs or runs this combination |
| Tested manually | A maintainer ran it on a real host. No automated test |
| Untested | Expected to work, never verified |
| Not supported | Does not work, or is rejected |

## Platforms

| Platform | Server and CLI | Node |
| --- | --- | --- |
| Ubuntu 24.04, amd64 and arm64 | Tested in CI | Tested in CI |
| Ubuntu 22.04, amd64 | Tested in CI | Tested in CI |
| Debian 12 and other distributions with systemd and cgroup v2 | Untested | Untested |
| macOS, amd64 and arm64 | Untested. Binaries are part of every release | Not supported |
| Windows | Not supported | Not supported |

## Components

The installer and `a4s update` install the versions in the column "Release" from
[`release/parts.json`](../release/parts.json) as one tested set.

| Component | Release | Status | Other versions |
| --- | --- | --- | --- |
| containerd | 2.4.4 | Tested in CI | 2.3 or later: untested. 1.x: not supported |
| runc | 1.6.1 | Tested in CI | 1.1 or later: untested |
| CNI plugins `bridge`, `host-local`, `loopback` | 1.10.0 | Tested in CI | 1.4 or later: untested |
| Caddy, for routes | 2.11.9 | Tested in CI | 2.7 or later, 2.8 with `--gateway-upstreams`: untested |
| sops, for encrypted secrets | 3.13.3 | Tested in CI | 3.12 or later: untested. Older: not supported |
| kube-apiserver and kubectl, for the [Kubernetes API](kubernetes-api.md) | 1.38.0 | Tested in CI | Untested |
| kine, for the Kubernetes API | 0.18.0 | Tested in CI | Untested |

These come from the host or are part of the `a4s` binary:

| Component | Version | Status |
| --- | --- | --- |
| nftables, for network policies | 1.0 or later | Tested in CI with the packages of Ubuntu 22.04 and 24.04 |
| iptables, for NAT and `--open-host-firewall` | 1.8 or later, `nf_tables` or `legacy` | Tested in CI with the packages of Ubuntu 22.04 and 24.04 |
| git, for `--git-remote` | 2.30 or later | Tested in CI with the version on the runner |
| SQLite | 3.54.1, embedded. No cgo, no system library | Tested in CI |
| [Cloud model providers](agents.md#choose-a-model) | API of December 2026 | Address and authentication: Anthropic in CI, all others tested manually. Responses to a valid key: untested |
| Python SDKs `anthropic` and `openai`, through the model gateway | 2.25 and 3.76 | Tested manually, with a simulated provider |
| [GPUs](gpus.md) through Container Device Interface files | Specification 1.1 or earlier | Tested in CI with substitute devices. Real GPUs: untested |

To build a4s, see [development](development.md#set-up). For combinations of a4s versions, see
[version compatibility](upgrading.md#version-compatibility).

## Kernel requirements

| Feature | Requires |
| --- | --- |
| Containers | cgroup v2, overlayfs or the snapshotter set with `--snapshotter` |
| Container networks | Network namespaces, veth, bridge, IPv4 forwarding |
| Network policies | nftables with the `inet` family and connection tracking. `CAP_NET_ADMIN` and `CAP_SYS_ADMIN` for the node agent |

To test network policies on a kernel, see [development](development.md#run-the-checks).

## Not supported

- Docker, Podman or containerd 1.x as the runtime
- Running the node agent without root
- An event log in libSQL, Turso or a database server

`a4s node --user-namespace` maps container users to unprivileged host users. It is off by default and untested on real
hosts. [Project status](project-status.md#not-supported) lists features that do not exist.
