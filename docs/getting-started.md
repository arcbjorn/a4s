# Getting started

Install a4s on a Linux server and serve a web application over HTTPS. This takes about 5 minutes. To start with AI
agents instead, follow [Run an agent on a cloud model](cloud-ai.md) or [Run a local model and an agent](local-ai.md).

CI runs every command on this page on new machines.

## Prerequisites

- A Linux server with systemd and cgroup v2, on amd64 or arm64. CI tests Ubuntu 22.04 and 24.04, see the
  [support matrix](support-matrix.md)
- 2 GB of memory
- Ports 80 and 443 free

Use a server without production data for this tutorial.

```bash
sudo apt-get install -y curl nftables iptables iproute2
```

## 1. Install a4s

```bash
curl -fsSL https://github.com/arcbjorn/a4s/releases/latest/download/install.sh | sudo bash
```

The installer downloads the latest [release](https://github.com/arcbjorn/a4s/releases), verifies its signature, and
starts four services: control plane, node agent, containerd and Caddy. See [settings](install.md#settings) for options.

```bash
sudo a4s status
```

```text
No goals. Create one with a4s new, then run a4s submit.
```

## 2. Deploy an application

A **goal** declares one workload. `a4s new` creates a goal and resolves the image tag to a digest:

```bash
a4s new hello --image ghcr.io/stefanprodan/podinfo:6.17.0 --port 9898 --host hello.localhost > hello.json
sudo a4s submit hello.json --wait
```

```text
submitted goal hello
hello is met: https://hello.localhost
```

A goal is **met** when probes confirm that the replica is ready and that the gateway serves its route.

```bash
curl -k https://hello.localhost
```

`-k` is required because the gateway signs certificates for `localhost` itself. For a public domain, use
`--host shop.example.com --public`. The gateway then requests a certificate from Let's Encrypt, after you approve the
route:

```bash
sudo a4s approve --goal hello --scope public-route --reason "launch"
```

## 3. Update the application

Change the goal and submit it again. This example adds a second replica:

```bash
sed -i 's/"replicas": 1/"replicas": 2/' hello.json
sudo a4s submit hello.json --wait
sudo a4s status
```

```text
GOAL    STATE   REPLICAS   NODE   SERVES
hello   met     2/2        vm-1   https://hello.localhost
```

## 4. Inspect the application

```bash
sudo a4s events --goal hello --limit 5     # decisions and results
sudo a4s diagnose hello                    # why a goal is or is not met
sudo a4s logs hello --lines 5              # output of the containers
```

## 5. Clean up

```bash
sudo a4s remove hello --reason "tutorial finished"
```

This removes the route, then the replicas. Volumes are kept. To remove a4s and all its data:

```bash
curl -fsSL https://github.com/arcbjorn/a4s/releases/latest/download/uninstall.sh | sudo bash -s -- --yes
```

## Next steps

- [Run a local model and an agent](local-ai.md)
- [Deploy from Git](apps.md#deploy-from-git)
- [Goal reference](goal-reference.md)
- [Prepare a production installation](install.md#test-and-production)

## Try a4s without a server

The simulator runs the kernel against in-memory nodes. It requires [Go](https://go.dev/dl/).

```bash
git clone https://github.com/arcbjorn/a4s && cd a4s
go run ./cmd/a4s simulate examples/local-agent.json
```

## Troubleshooting

| Problem | Action |
| --- | --- |
| The installer stops | Read its last line. It changes nothing on the host before its checks have passed |
| A goal is not met | Run `sudo a4s diagnose GOAL`, then `sudo a4s logs GOAL` |
| A service is down | Run `journalctl -u a4s-server -u a4s-node` |
| An image is rejected | Reference it by digest. `a4s new` resolves the digest for you |
| A goal is rejected | Run `a4s validate FILE` |

If the problem persists, [open an issue](https://github.com/arcbjorn/a4s/issues/new/choose) with the output of
`a4s diagnose GOAL` and `a4s version`.
