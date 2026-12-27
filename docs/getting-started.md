# Getting started

From an empty Linux machine to an app that is served over HTTPS, in about five minutes. Every command
on this page is run by CI on a new machine, for every change of a4s. If you came for agents and models, begin with
[a local model and an agent](local-ai.md). It installs a4s in the same way.

To look at a4s without a machine, use the [simulator](#without-a-machine).

## What you need

A machine with systemd, cgroup v2 and `nftables`: Debian 12, Ubuntu 22.04 or anything newer, on amd64 or
arm64, with 1 GB of memory. Ports 80 and 443 are free. The first time, take a machine that you can lose.

```bash
sudo apt-get install -y curl nftables iptables iproute2
```

## 1. Install

```bash
curl -fsSL https://github.com/arcbjorn/a4s/releases/latest/download/install.sh | sudo bash
```

This gets the newest [release](https://github.com/arcbjorn/a4s/releases), checks its signature, and starts four services:
the server that decides, the node that carries out, containerd and Caddy. Nothing is taken from the
packages of your distribution. [Settings](install.md#settings) are variables in front of `bash`.

```bash
sudo a4s status
```

```text
There are no goals yet. a4s new writes one, and a4s submit hands it over.
```

## 2. Run an app

A **goal** says what should be there. It names its image by digest, so `a4s new` asks the registry
what the tag stands for:

```bash
a4s new hello --image ghcr.io/stefanprodan/podinfo:6.17.0 --port 9898 --host hello.localhost > hello.json
sudo a4s submit hello.json --wait
```

```text
submitted goal hello
hello is met: https://hello.localhost
```

"Met" is measured: the copy runs, answers, and is served by the gateway under its name.

```bash
curl -k https://hello.localhost
```

`-k` is only needed here: for `localhost` the gateway issues the certificate itself. With a name of
your own in DNS, `--host shop.example.com --public` gets a real one. Being public is one of the steps
that a person has to approve:

```bash
sudo a4s approve --goal hello --scope public-route --reason "trying it"
```

## 3. Change it

Edit the file and submit it again. This runs two copies, and the first one serves until the second does:

```bash
sed -i 's/"replicas": 1/"replicas": 2/' hello.json
sudo a4s submit hello.json --wait
sudo a4s status
```

```text
GOAL    STATE   COPIES   NODE   SERVES
hello   met     2/2      vm-1   https://hello.localhost
```

A goal has [many more fields](goal-reference.md). An editor that knows JSON Schema completes them, because
`a4s new` writes down where the schema is.

## 4. Ask why

Everything that is decided or done is an event. So there is an answer to who did what, and why:

```bash
sudo a4s events --goal hello --limit 5
sudo a4s diagnose hello
sudo a4s logs hello --lines 5
```

The last one is what the app itself prints. It comes from `/var/log/a4s/allocations` on the host that runs it.

## 5. Take it away

```bash
sudo a4s remove hello --reason "it was a test"
```

The route goes first and the copies after it. Volumes stay. To take away a4s as well, with everything
it keeps:

```bash
curl -fsSL https://github.com/arcbjorn/a4s/releases/latest/download/uninstall.sh | sudo bash -s -- --yes
```

## Where to go from here

| You want to | Read |
| --- | --- |
| run an AI agent, or a model of your own | [A local model and an agent](local-ai.md), [running agents](agents.md) |
| keep goals in git, so that a push is a deployment | [Goals from a git repository](apps.md#goals-from-a-git-repository) |
| give an app secrets, volumes or a schedule | [Running apps](apps.md), and the [examples](../examples) |
| run it in production | [Installing](install.md#test-or-production), [security](security.md) and [recovery](recovery.md) |
| let it update itself | [Upgrading](upgrading.md#a4s-updates-itself) |
| use `kubectl` and Helm | [The Kubernetes API](kubernetes-api.md) |
| understand how it works | [Architecture](architecture.md) |

## Without a machine

The simulator runs the real kernel against servers in memory. It needs [Go](https://go.dev/dl/), on any system:

```bash
git clone https://github.com/arcbjorn/a4s && cd a4s
go run ./cmd/a4s simulate examples/web-service.json
go run ./cmd/a4s simulate examples/spread-service.json
go run ./cmd/a4s simulate examples/scheduled-job.json
```

Take the approval out of `web-service.json`, or the room out of its nodes, and see what the kernel says.

## If something does not work

| | |
| --- | --- |
| The installer stops | It says why, and has changed nothing if it stops before "getting a4s" |
| A goal is not met | `sudo a4s diagnose GOAL`, then the log of the app |
| A service does not run | `journalctl -u a4s-server -u a4s-node` |
| An image is refused | It has to end in `@sha256:` and 64 digits. `a4s new` looks that up |
| A goal is refused | `a4s validate FILE` says it without a server |

Still stuck? [Open an issue](https://github.com/arcbjorn/a4s/issues/new/choose) with what `a4s diagnose` and
`a4s version` say.
