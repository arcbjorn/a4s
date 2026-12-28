# Changelog

What changed in each version. There is no version 1 yet: a new minor number may change the form
of files and options, and its section says what to do. See [releasing](docs/releasing.md).

## v0.9.0 (2026-12-28)

Read-only keys, for dashboards and for agents that answer questions about the servers.

### Upgrade notes

- Upgrading from v0.8.1 replaces no container. All versions since v0.4.0 can be upgraded directly: the notes of the
  versions in between then apply too.
- Nothing changes until you add a reader key. An existing installation needs a directory and one option for that, see
  [read-only access](docs/operations.md#read-only-access).

### Added

- **Reader keys.** `a4s server --reader-keys DIR` names the keys that may read the new view of the control plane, on
  `--metrics` and on `--api`, and nothing else. A key that is also an operator key is refused at startup. See
  [ADR 0016](docs/decisions/0016-a-view-for-readers.md).
- **The view**: `GET /v1/view` and `GET /v1/view/GOAL` return the goals with their state, the reason if one is not met,
  replicas, images, limits, jobs and events, the nodes, and the commits that changed a goal. It leaves out settings
  files, commands, environment variables and secret names.
- The Go package `operatorapi` signs requests and reads the view. It uses the standard library only.
- The metric `a4s_operator_requests_total_viewed` counts requests for the view.

## v0.8.1 (2026-12-27)

Fixes for the gateway and the Git source. Nothing to prepare.

### Changed

- **Certificates that the gateway issues itself are verified**, for routes with the exposure `tailnet` on another port
  than 80, and with `--tls-internal`. Until now, only the name in the certificate was compared. A certificate that has
  expired or that another authority issued now fails the check of the route.
- The check of a route with a login reports `lets everybody in without a login` and `refuses the login that it was
  given` instead of messages about a password.

### Fixed

- **The gateway no longer adds its own certificate authority to the trust store of the host.** Caddy did this for
  internal certificates if it ran as root or as a user with `sudo`. The services that a4s installs run it without these
  rights. If yours has them, remove `Caddy_Local_Authority_*.crt` from `/usr/local/share/ca-certificates` and run
  `update-ca-certificates --fresh`.
- **The copy of the Git repository on the server keeps its history.** It was reduced to the newest commit at each poll, so
  a program that reads the copy saw a repository with one commit. New installations still start with one commit, and
  the history follows with the first change.
- A node that connects to another one rejects a peer without a usable key, even if the server did not say which key to
  expect. The server never sends such an entry, so no connection was affected.

## v0.8.0 (2026-12-27)

Kubernetes charts that bring their own operator run in the add-on. This is the second step of
[ADR 0013](docs/decisions/0013-building-blocks-of-kubernetes-in-goals.md).

### Upgrade notes

- Upgrading from v0.7.0 replaces no running container of a goal from Git or from `a4s submit`. All versions since v0.4.0
  can be upgraded directly: the notes of the versions in between then apply too.
- Run [`install-kube.sh`](docs/kubernetes-api.md#install) again if you use the Kubernetes add-on. Until then, pods get
  no tokens.
- Update a4s before the add-on, or both together as `a4s update` does. A server of v0.7.0 rejects goals of the new
  add-on.
- **A network rule for a wide address range without a port no longer includes the node itself.** This affects ranges
  that contain the address of the container bridge, such as `172.30.42.0/24`. To allow a port of the node, add a rule
  for its address.
- These add-on workloads are restarted once: those with a service account of their own, because they get a token; those
  with an `https` probe, because the probe now sends a request; and those that mount an optional Secret or ConfigMap
  that does not exist, because they now get an empty directory. Jobs that have finished or are running are not affected.

### Added

- **Operators in the Kubernetes add-on.** Pods with a service account get a token and access to the API, webhooks work,
  and pods that an operator creates directly run as goals. Tested with cert-manager and CloudNativePG. See [use
  operators](docs/kubernetes-api.md#use-operators) and [ADR 0015](docs/decisions/0015-operators-in-the-add-on.md).
- **`https` probes** in goals, for services with a self-signed certificate.
- `names` gives workloads a common name below `cluster.local`, and `live` marks variables that change without a restart.
  Both are used by the add-on.

### Fixed

- **A job with `once` did not run and was reported as complete** if its goal was accepted in the same second as the
  version before it, for example when a script submits two short jobs in a row.
- With a network rule for the range of the containers, which add-on workloads without an egress policy have, a workload
  could connect to ports of the node on that network, unless a host firewall blocked them.

In the Kubernetes add-on:

- **A workload could take over the goal and the volume of another namespace** if both resulted in the same name, such as
  `x-db` in `shop` and `db` in `shop-x`. The first one now keeps the name, the volume and the logs.
- A workload whose name matched a goal from Git showed the status and logs of that goal.
- A Job that was deleted and created again was reported as complete before it ran.
- The status of pods was written again every few seconds without a change.
- `a4s-kube` stopped once with an error if it started before the API had created its first namespaces.

## v0.7.0 (2026-12-27)

Several replicas with a volume each, one replica on every node, and new goals that can use the internet. This is the
first step of [ADR 0013](docs/decisions/0013-building-blocks-of-kubernetes-in-goals.md): the building blocks of
Kubernetes in goals.

### Upgrade notes

- Upgrading from v0.6.1 replaces no running container. v0.4.0 and v0.5.0 can be upgraded directly: the notes of the
  versions in between then apply too.
- **`a4s new` allows the internet by default.** Until now it allowed only what you listed. Add `--offline`, or name the
  hosts with `--to`, to keep the previous behavior. This changes only goals that you create from now on.
- **A rule with `any_port` no longer includes the server itself.** A workload with `0.0.0.0/0` and `any_port` could
  connect to every port of the public addresses of its node. Now only TCP ports 80 and 443 are open. To allow others,
  add a rule for the address. This includes workloads of the Kubernetes add-on without an egress policy.
- **Upgrade all nodes before you submit goals from the new `a4s new`.** The node agent enforces this exclusion, and an
  older one ignores it.
- **Upgrade all nodes before you use `each` with several replicas.** Older nodes reject these goals.

### Added

- **A volume for each replica.** With `each`, a workload with volumes can have several replicas. Every replica has its
  own volume and its own name, such as `db-1.db.a4s.internal`. `start_order` starts them one after the other. See
  [several replicas](docs/apps.md#run-several-replicas).
- **One replica on each node** with `"placement": {"every_node": true}`, also on nodes that are added later.
- **Kubernetes:** DaemonSets, and StatefulSets with `volumeClaimTemplates` and several replicas, in `a4s convert` and in
  the add-on.
- **`a4s new`:** `--every-node`, `--replicas` together with `--volume`, and several nodes in `--node`.

### Changed

- New goals can connect to the internet, and to nothing in your own network that they do not name. See
  [ADR 0014](docs/decisions/0014-internet-open-own-network-closed.md). `--internet` now allows all ports.
- The control plane needs much less CPU time with many workloads. One check of an idle workload takes 4 milliseconds
  with 100 workloads on 10 nodes, instead of 130. See [scale](docs/project-status.md#control-plane-and-nodes).
- `a4s new` asks a registry again if it fails for a moment.
- A stopped replica with a volume is replaced once this is approved. Until now it stayed stopped.
- A cordon leaves replicas with a volume where they are, and says so. Volumes cannot be moved.
- `a4s status` and `a4s submit --wait` say why a goal is blocked, such as the name of a missing approval.

## v0.6.1 (2026-12-27)

v0.6.0 was tagged and not published, because its signature did not match the build of its commit.

a4s is a simplified alternative to Kubernetes with built-in support for AI agents, on cloud and on local models. This
replaces the narrower focus of v0.5.0. See [ADR 0011](docs/decisions/0011-general-orchestrator-with-agents.md).

### Upgrade notes

- Upgrading from v0.5.0 requires no action and replaces no running container. v0.4.0 can be upgraded directly: the notes
  of v0.5.0 then apply too.
- The node agent listens on port 7470 of the container bridge, for the model gateway.
- Upgrade all nodes before you use `models` or `to_host`. Older nodes reject goals with these fields.

### Added

- **Model gateway.** The goal field [`models`](docs/agents.md) gives a workload access to Claude, OpenAI, Gemini, Grok,
  Mistral, Groq, OpenRouter, DeepSeek, Qwen, Kimi, GLM, MiniMax, any compatible API, and local models. The node holds
  the API key, permits only the listed models, and sets the variables that the OpenAI and Anthropic SDKs read. Not yet
  tested with a valid key.
- **Budgets.** Limits on tokens or cost per day, enforced by the gateway from the usage that the provider reports.
- **Host names in network policies.** `{"to_host": "api.github.com", "port": 443}` allows one host, and `*.example.com`
  all names below a domain.
- **`a4s usage`** shows requests, tokens and cost per workload and model on a host. Metrics `a4s_model_*`.
- **`a4s new`** has the flags `--model`, `--keys` and `--tokens-per-day`, and `--to` accepts host names.
- **`a4s secret FILE --set NAME`** creates or changes an encrypted file.
- **Documentation:** tutorial [Run an agent on a cloud model](docs/cloud-ai.md).

### Changed

- `a4s submit` uploads the encrypted files that a goal names with `from`.

## v0.5.0 (2026-12-27)

a4s now focuses on AI agents and local models. Existing workloads are not affected. See
[ADR 0009](docs/decisions/0009-agents-and-local-models-first.md).

### Upgrade notes

- Upgrading from v0.4.0 requires no action and replaces no running container.
- **Changed:** a workload whose network policy lists no external address can no longer resolve external names. If it
  needs to, add a `to_cidr` rule.
- To use GPUs, run the installer again after the upgrade.
- **If you installed a4s without the setting `METRICS`,** `a4s update apply` stops with "has no --metrics". Run the
  installer again to upgrade. Later upgrades work with `a4s update`.

### Added

- **GPUs.** The goal field [`gpu`](docs/gpus.md) requests GPUs by count, kind and memory, exclusively or shared. `a4s
  gpus` lists the GPUs of a host, and the installer has the setting `GPUS`. `nvidia.com/gpu` in Kubernetes manifests is
  converted. Tested in CI with substitute devices, not yet on real GPUs.
- **`a4s logs`** shows the output of a workload, with `--follow`. Control characters are escaped.
- **`a4s new`** has the flags `--to`, `--from`, `--env`, `--ready`, `--once`, `--every` and `--gpus`, accepts container
  arguments after `--`, and no longer requires a port.
- **Metric** `a4s_gpu_copies`.
- **Documentation:** tutorial [Run a local model and an agent](docs/local-ai.md), guides for [agents](docs/agents.md)
  and [GPUs](docs/gpus.md). All pages were rewritten and shortened.

### Changed

- **Security:** workloads without external egress can no longer use DNS to send data out. The DNS server of the node
  answers external names with `NXDOMAIN`, and the firewall blocks the upstream DNS servers of the host.
- The installer serves metrics on `127.0.0.1:7481` and `127.0.0.1:7482` by default.
- Command help, installer messages and the column names of `a4s status` use consistent terms.
- The control plane processes a submitted, approved or removed goal immediately, and checks it again within a second.
  Before, each step waited for an interval of 5 seconds. A restarted control plane is ready after about one second.
- `a4s submit --wait` waits until a job with `once` has completed, and fails if the job fails.
- `a4s status` shows the internal address of workloads without a route.
- Building from source requires Go 1.27. The containerd client is 2.3.9, and the Kubernetes libraries are 1.38.

### Fixed

- `a4s update` did not work on hosts installed with default settings, because the updater requires metrics.
- The JSON Schema rejected the probe kind `process`.
- `kubectl rollout status` could return before the pods of the new version were visible.
- A release could be published from a commit whose chart tests had not run.

## v0.4.0 (2026-12-27)

**One command installs a4s, and five minutes later an app is served over HTTPS.** See [getting
started](docs/getting-started.md). CI does what that page says, on new machines with Ubuntu 22.04 and 24.04, on amd64
and arm64.

**From v0.3.0 there is nothing to do.** No copy of a running app is replaced.

For whoever uses it:

- `install.sh` gets a release by itself, checks it, and finds out what the host has. It keeps its settings, and can
  pack the controller every day (`RECOVERY_KEY`). Where something else has port 443, it serves on another one
  (`GATEWAY_PORTS`). It takes the place of `install-beside.sh`, and `uninstall.sh` that of
  `remove-beside.sh`.
- **Commands need no address and no key any more** on a host from the installer. They are in `/etc/a4s/client.json`,
  `~/.config/a4s/client.json` or the file that `A4S_CONFIG` names. Flags go before them.
- `a4s status` lists every goal with its state, copies, node and address, and says why one is not met.
- `a4s new` writes a goal for an image: it looks up the digest and the user.
- `a4s submit --wait` returns when the goal is met. `a4s diagnose GOAL` asks the server.
- `a4s help` groups the commands, and `a4s help COMMAND` explains one. `a4s completion` is for bash, zsh and fish.
- Commands take what they are about without a flag: `a4s submit shop.json`, `a4s remove shop`.
- A [JSON Schema](docs/goal.schema.json) for editors and a [reference](docs/goal-reference.md) of every field, both made
  from the code. A goal can name its `$schema`.
- **`a4s submit` refuses a field that it does not know**, as a server does for goals from git. It used to leave it out.

Recovery:

- **Apps come back on a machine that was rebuilt from an archive.** Until now their images were never fetched again,
  because history said that they were there. The same was true after somebody removed an image from a node. A node
  gets back what it was told to run, by its digest.
- A machine is lost and rebuilt from its archive on every change, in CI. That is how this was found.
- Archives can be encrypted for post-quantum age keys (`age1pq1...`).

With the Kubernetes API:

- `kubectl rollout status` and `helm --wait` could wait for ever although the app ran: a status that the API
  refused once was refused again and again.

For whoever takes part:

- The documents are sorted by what somebody wants to do. Installing and running apps have pages of their own, and the
  project status says in two pages what works and what does not.
- `make check` runs what a change has to pass. CI also runs staticcheck, shellcheck and CodeQL, and uses the actions of
  others by their commit.

## v0.3.0 (2026-12-27)

**`kubectl` and Helm work with a4s.** An add-on puts an original, unmodified Kubernetes API in front.
`a4s-kube` makes goals from Deployments, StatefulSets, Jobs and CronJobs and what belongs to them, and
writes back status, pods, events and logs. The kernel decides about these goals as about any
other. CI installs charts as they are published, with real containers: Gitea, Grafana, Metabase, Nextcloud, podinfo,
Uptime Kuma, Vaultwarden and the blackbox exporter. See [the Kubernetes API](docs/kubernetes-api.md) and what does not
work with it.

**From v0.2.0 there is nothing to do.** An update replaces no copy of a running app, and does not install the add-on.

New in goals, for apps from Kubernetes and for others:

- `ready` can run a command (`exec`) and send headers.
- `scratch` with `on_disk` is shared by all containers and steps of a copy.
- A mount can have a `sub_path`, or `files`: a directory made of configs and secrets.
- A `schedule` with `once` runs one time.
- `env` with `from` tells a container its name, address and node, or sets an empty text.
- `configs` can be `executable`. `dns` can have a `search`. `revision` replaces the copies.
- `services` gives a workload further names below `cluster.local`, and ports that lead to others.
- An `egress` rule can say `any_port` for the internet.
- A name in a grant of the workload policy can end in `*`. `end_stateful` lets an app with volumes end without an
  approval; the volumes stay.

`a4s convert` knows all of these and Job objects, and refuses less: an `emptyDir` is on the disk as in
Kubernetes, and a longer `terminationGracePeriodSeconds` becomes 110 seconds with a warning.

**Updates are judged more strictly:**

- What was well before has to be reported as well again: goals, nodes, routes, and the sites of the gateway. A
  goal that was not reported any more used to pass.
- Going back is a success only when the old version has everything well again. `a4s update rollback` can be
  interrupted at any moment, and the next start finishes it.
- A version somebody went back from is not installed by the channel again. An interrupted update is tried once
  more, and then held back.
- `after` in the wanted release lets another host go first. `stable` refuses a preview. A window needs
  times such as `05:00`.

**Backups:**

- `a4s_job_success_timestamp_seconds` and `a4s_backup_verified_timestamp_seconds` are only there once a run
  succeeded. Until now they began with the time the goal was accepted. That is in
  `a4s_job_accepted_timestamp_seconds` and `a4s_backup_expected_timestamp_seconds` now. **Alerts need both**, see
  [operations](docs/operations.md).
- Every archive of the controller that stays keeps the program it was made with. A stored program that is
  damaged is stored again. `a4s recovery verify --binaries DIR` checks them as well.

**Also:**

- A commit counts as applied only when that is on the disk.
- CI has the last release write a history and this one read it, and compares every field of an event.
- Replacing Caddy is tested with a real one: its sites are away for about a tenth of a second.

## v0.2.0 (2026-12-26)

The first release. a4s runs containers on your own servers from goals in git, with TLS, health
checks, network policy, secrets, scheduled jobs, backups and updates of the apps.

- **a4s updates itself.** `a4s update` brings a host to a signed release and goes back by itself,
  history included, if anything that worked before does not work after. The wanted version can
  be a file in the repository with the goals: one version, or the channel `stable`, with a window.
  See [upgrading](docs/upgrading.md).
- **A release is one tested set** of a4s, containerd, runc, the CNI plugins, Caddy and sops, with
  one signature. The key is not on GitHub: a release is built twice, by the maintainer and by
  GitHub, and only published if both are the same byte for byte. See
  [releasing](docs/releasing.md).
- `a4s update fetch` gets and checks everything that `install-beside.sh` needs on a new host.
- `a4s_update_*` metrics say whether a host runs what it should, and whether there is a later
  release that closes a security hole.

**From a build before this one:** install it with `scripts/upgrade.sh`, add `--update-status` and,
for the version in git, `--git-release` to the server, and set up the three `a4s-update` units as
in `install-beside.sh`.

What a4s can do is in the [README](README.md), and what it cannot in the
[project status](docs/project-status.md).

## Before v0.2.0

There were no releases. What was built until then is in the
[changelog of v0.3.0](https://github.com/arcbjorn/a4s/blob/v0.3.0/CHANGELOG.md#before-v020).
