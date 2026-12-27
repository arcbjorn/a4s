# Project status

Version `0.5.0-dev`, API `v1alpha1`. This page describes the current `master`.

**a4s is alpha software.** What is listed as working here runs real apps and is tested on every change. Formats
can still change from one minor version to the next, and [the update](upgrading.md) carries your history over. It
has one maintainer and few users, so nobody can promise how it behaves on a host that looks nothing like those.

## What works

### For agents and local models

| Area | State | Tested by CI with |
| --- | --- | --- |
| [An agent that reaches what its goal names](agents.md#what-it-may-reach), and looks up no names beyond that | Works | [the tutorial](local-ai.md), on a new machine |
| [A local model](local-ai.md) on the processor, closed off once it has its files | Works | the same, with llama.cpp and a real model |
| Agents as jobs, once or on a schedule | Works | the same |
| Keys that only the right node can open | Works | real containers |
| Budgets in tokens and money, permission for tools, queues of tasks | Library only: [the design](agent-workloads.md) is tested, and the server and the node do not turn it on | unit tests |
| [GPUs](gpus.md), alone or shared | Works with devices that stand in for some. Nobody has reported from a real card yet | the installer and containers, with two devices of the kernel |
| A sandbox with a kernel of its own | Not there. Containers share that of the host | |

### For everything that runs here

| Area | State | Tested by CI with |
| --- | --- | --- |
| Goals, plans, policy, approvals, the event log | Works | unit, race and property tests; the history of the last release is read again |
| Containers, probes, limits, init steps, jobs | Works | real containers |
| HTTPS, routes, logins, certificates | Works | a real Caddy; certificates of a public authority by hand |
| Network policy | Works | packets through a real kernel |
| Volumes and backups by [jobs](apps.md#backing-up-the-data-of-an-app) | Works | real containers |
| Secrets encrypted with sops | Works | real containers |
| Goals from git, images that update themselves | Works | a git repository and a registry in the test |
| [Installing](install.md), [updating and going back](upgrading.md) | Works | new machines, and a simulated power cut at every step |
| [Rebuilding a lost controller](recovery.md) | Works | a machine that is wiped and rebuilt |
| [`kubectl` and Helm](kubernetes-api.md) | Works on one node | apps of its own and seven published charts, and an eighth by the week |
| Several nodes | Works, with less practice | the real protocol in one process; by hand on hosts |
| A [standby](operations.md#running-a-standby) of the server | Works by hand | the real protocol in one process |
| Database workloads | Library only: the server and the node do not turn them on yet | unit tests |
| Built-in volume snapshots | Library only. Use a [job](apps.md#backing-up-the-data-of-an-app) | unit tests |

## What is missing

- **What agents need most:** budgets that hold and a tighter sandbox, see the [roadmap](roadmap.md).
- **Rules about names.** A network policy knows addresses. "Only api.example.com" cannot be said.
- **A key that may only read.** Every operator key can also change things.
- **High availability of the server.** One server owns the event log. While it is away, apps go on running and are
  restarted by their node; nothing new is decided. Nobody elects a standby.
- **Moving data to another node.** A workload with a volume stays where its volume is.
- **IPv6 for containers.** Visitors can come over IPv6.
- **Rotating a secret without replacing copies.**
- **Tracing.** There are logs, metrics and the event log.
- **Operators of Kubernetes**, DaemonSets, `kubectl exec`, and its conformance tests.

What is planned is in the [roadmap](roadmap.md). What is missing for security is in the
[security model](security.md#still-required).

## Known limitations

### Apps

- A workload without a network policy is not filtered. `ENVIRONMENT=production` refuses one.
- An update of a single copy that keeps data, has `node_loss: "wait"`, or finds no room for a second copy, stops the
  old one first. The app is away for as long as stopping and starting take.
- Updating a workload with a volume needs a `destroy-stateful` approval, although it destroys no data, unless the
  [workload policy](control-protocol.md#grants-for-single-workloads) allows it.
- A copy that hangs and keeps data is restarted twice, and never replaced.
- A trial of a new image sees what readiness sees, and what its route has under `expect`. An app that answers its check
  and does the rest wrong passes.
- Connections that are open when a copy is stopped are cut, unless the process finishes them on `SIGTERM`.
- A secret as an environment variable can be read by every process of its container.
- A goal whose `id` changes in git is taken away and started anew.
- A goal that is withdrawn while its file is in git comes back with the next commit.

### Routes

- A connection that arrives in the few milliseconds of a Caddy reload can be closed without an answer. Replacing
  copies does not reload it; new routes and the steps of a canary do.
- A canary shares out the requests that come through its route. Callers of the service name reach all copies alike.
- Moving a public route to another node takes until its name in DNS leads there and the new gateway has a certificate.
- A route whose goal names no node moves away from a lost one, and does not come back by itself.

### Server and nodes

- One goal decides at a time. A node that hangs in the middle of an action holds up other decisions for up to
  2 minutes.
- A replaced controller stops once a node that has served the new one tells it so. Until then it acts on nodes that
  only it can reach.
- The name server of containers is part of the node agent. While that restarts, for a second or two, names are not
  answered.
- Logs of a deleted copy, and images that nothing uses any more, stay until somebody removes them.
- A container that ignores `SIGTERM` delays a reboot of its host by 90 seconds.
- Containers can run as root inside their namespace where the server is for `test` or a grant allows it. Do not
  take the default profile for a complete sandbox.

## How it is tested

Every change goes through unit and race tests, [design checks](development.md#design-checks) that span packages, two
linters, a scan for known vulnerabilities, firewall rules against a real kernel, and the history of the last release.
New machines follow [getting started](getting-started.md) and [a local model and an agent](local-ai.md) command by
command, and another one is lost and rebuilt.
Published Helm charts are installed with real containers. [Development](development.md) says how to run each of them.
