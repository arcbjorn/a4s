# Changelog

What changed in each version. There is no version 1 yet: a new minor number may change the form
of files and options, and its section says what to do. See [releasing](docs/releasing.md).

## v0.5.0 (2026-12-27)

**a4s is for AI agents and local models now**, on servers of your own, and for what those need beside them. Nothing that ran
before stops: agents are ordinary workloads. [ADR 0009](docs/decisions/0009-agents-and-local-models-first.md) has the reasons.

**From v0.4.0 there is nothing to do**, and no copy of a running app is replaced. Two things to know:

- An app whose network policy names no address outside of a4s cannot look up names out there any more, see below. If one has to, give
  it a `to_cidr`.
- A host with a GPU hands it out once the installer has run again.

- New: [a local model and an agent](docs/local-ai.md), which CI does with a real model on a new machine, and
  [running agents](docs/agents.md). The [roadmap](docs/roadmap.md) begins with budgets that hold. Those
  are not there yet, and the documents say so.
- **GPUs.** A goal asks for one with [`gpu`](docs/gpus.md): how many, whose, how much memory, alone or shared. The kernel chooses the
  device and never gives one away twice, and the node puts in what the files of the vendor say (CDI), again for every
  start. `a4s gpus` lists what a host has, the installer has the setting `GPUS`, and `nvidia.com/gpu` in a manifest becomes a goal
  that says the same. CI tests this with devices that stand in for GPUs. Nobody has tried it on a real card yet.
- **A workload that may reach no address looks up no names any more.** A question for a name can carry data out, and that was
  open to workloads that were closed otherwise. It concerns those whose policy has no `to_cidr`. Names of other workloads
  work as before.
- `a4s new` writes goals for agents: `--to` and `--from` for who calls whom, `--env`, arguments after `--`, `--once` and
  `--every` for jobs, and no `--port` for one that listens nowhere.
- `a4s logs GOAL` prints what an app on this host wrote, with `--follow`. Characters that a terminal would obey are shown.
- `a4s submit --wait` waits for a job with `once` until it has run, and fails if the job does.
- `a4s status` shows the internal name of an app without a route.
- The Kubernetes libraries are those of 1.38, like the API server of the add-on. Building a4s needs Go 1.27.
- The client of containerd is 2.3.9.
- With the Kubernetes API, the pods of a new version are shown before `kubectl rollout status` returns. For a moment
  the ones before could still be seen.
- A release is only made of code that went through all of CI. A last commit that only changed documents could hide that
  charts had not been tried.

## v0.4.0 (2026-12-27)

**One command installs a4s, and five minutes later an app is served over HTTPS.** See
[getting started](docs/getting-started.md). CI does what that page says, on new machines with Ubuntu 22.04 and 24.04, on amd64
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
