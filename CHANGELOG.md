# Changelog

What changed in each version. There is no version 1 yet: a new minor number may change the form
of files and options, and its section says what to do. See [releasing](docs/releasing.md).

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

What was built until the first release, in the order it was built, latest first.

### Goals and Kubernetes objects

- `a4s convert` makes goals from Kubernetes objects and objects from goals, in both directions
  and more than once: each side keeps the original of the other, and a change is put back into it. See
  [goals and Kubernetes objects](docs/kubernetes.md) and
  [ADR 0007](docs/decisions/0007-convert-goals-and-kubernetes-objects.md), which supersedes 0003.
- It is a program of its own, `a4s-convert`, and part of every release. Nothing of Kubernetes is
  linked into `a4s`.
- A goal can have `kubernetes`, with the objects it was made from. Nothing is decided by it.
  Older builds do not read such a goal, see [upgrading](docs/upgrading.md).

### Limits of containers

- `a4s_allocation_memory_bytes` leaves out files in the cache that nobody asked for again. A copy
  that had read a large file looked as if it was at its limit.
- A process may raise its open files to 524288. It was held at 1024, which stops a database with
  many files.
- `configs` hold up to 192 KiB together.
- The node can make a volume whose files keep their group (`"mode": "2770"`). Its unit forbade it:
  take `RestrictSUIDSGID` out of `a4s-node.service`.

### Restarts of the host

- The node reports `a4s_node_reboot_required`, since no container can see it.

### Files beside a goal

- `from` in a config, a file, a secret or a login names a file beside the goal document, in git or
  on disk. Long configurations are reviewed as files, and nobody copies digests of secret files.

### Updates of apps with containers, jobs in containers, and of a4s itself

- A workload with `containers` can follow its registry if they all run one image. One that keeps
  data can too, with `with_data`, and then there is no way back.
- A `schedule` can have a container, and with it directories of the node and capabilities.
- `scripts/upgrade.sh` replaces a4s on a host and goes back, history included, if the new build
  does not bring everything back.

### Recovery, isolation and admission

See [upgrading](docs/upgrading.md) first: the server goes before the nodes this time, and it
does not start without `--environment`.

- `a4s recovery` packs the event log, its anchor, keys, inventory, encrypted secrets and what
  the node remembers into one encrypted and signed archive, sends it to other machines over an
  SSH key that can only add, and restores it. See [recovery](docs/recovery.md).
- A restored or promoted controller starts a new epoch. A node that has served it refuses the
  one before, which then stops acting. `a4s takeover` does that for a standby's log, and a
  server no longer starts on one without it.
- The server proves its key to a node before the node says anything, and sessions are always
  encrypted. It used to be enough to know the name of the key.
- A standby stores no history that the primary has not signed.
- Goals are driven side by side. An image that does not arrive no longer holds up repairs,
  scheduled jobs and measurements, and is given up after `--goal-deadline`.
- A copy that runs and does not serve is restarted, then replaced, and then reported. It used
  to stay like that until somebody noticed.
- Jobs can follow each other with `after`, and all jobs of a chain have one
  `A4S_JOB_GENERATION`. `protects` names the workloads whose data a job proves to be
  restorable, and a metric says how old that proof is.
- A route can have paths without the password (`login.except`), and answers it has to give
  (`expect`), which a new image has to pass as well.
- A route with a login and `aliases` counts as answered. Its aliases were asked for with their
  own name as the realm, which the gateway never sends.
- A server has to be told its `--environment`. `production` refuses goals that leave their network
  policy, user or place open, and images nobody signed. `test` admits what was admitted before.
- The room for a copy is kept while its image is pulled, so another goal cannot take it.
- Goals from git: a repository that does not go on from the last applied commit is refused, and
  in production a goal whose file is gone goes on until its end is approved.
- `a4s check` judges a directory of goals without a server, and says what a change takes away.
- `a4s releases` and `--release-manifest` say which image of each goal was accepted.
- Metrics about the queue of goals, backups, routes, versions and the memory of each container.
- The event log is at schema 6. An older build does not open it.

### Containers, init steps, and goal identity

- A workload can have several `containers`, with `init` steps, `configs`, `scratch` memory and
  `host_paths`. Each container has its own image, command, variables, user, limits, mounts and
  stop signal. Goals in the short form stay as they are.
- `ready` asks a container over HTTP, and several failures in a row are needed before a copy that
  was ready is not.
- An init step runs once for every copy, or once for a version of the steps. No attempt is made
  twice, whatever is interrupted. One whose end is not known waits for `a4s approve --scope
  resolve-init-step`.
- `--workload-policy` on the server and `--container-ceiling` on a node allow root, capabilities and
  directories of the node to single workloads. Nothing is allowed without them.
- `replace_stateful` in that policy lets a workload with a volume be updated without an approval
  each time.
- `replace: stop_first` keeps a single copy from being replaced by one that starts beside it.
- A volume can be made for an `owner` and name its `readers`.
- `a4s status --goal` shows the generation of a goal and its conditions.
- **An approval is for one version of its goal.** It no longer holds once the goal has changed, and
  approvals from before this do not hold at all. Submit first, then approve.
- Every copy has a uid. A node refuses an action that is about a copy it no longer has.
- `a4s seal` refuses to replace a sealed version.
- A service that waits for its next restart is no longer reported by the supervisor as having used
  up its restarts.
- Snapshots, restores and backups of volumes are on disk before they are reported as done.

### Starting real services

- A goal can say how its process starts: `command`, `args`, `env` and `files`.
  Changing one replaces the allocation. None of them may hold a secret, and
  validation refuses the obvious cases.
- `create_allocation` records the allocation and builds nothing. The container
  is built at the start, from that record. Previously it was built first, so a
  workload ran without its network, volumes and secrets while every action
  reported success. A start with something missing is now refused.
- The node starts an exited task again, builds a container that is gone, and
  brings everything back after a reboot, all without the server and at the
  address each allocation had. An exited task previously stayed down.
- Networks work on a real host. The node creates the namespaces, runs whole
  plugin chains through `libcni`, and finds attachments again after its own
  restart. The node unit no longer has settings that hid the namespaces from
  containerd, and may listen on port 53.
- Readiness probes of a service with a port reach it. The node command had left
  the network out of its observer, so such a service never became ready.
- Containers get `/etc/hosts` and `/etc/resolv.conf`. The a4s resolver refuses
  names outside its zone, on which clients ask the next server, and no longer
  denies a name that exists when asked for its IPv6 address.
- Secret files can be read by images that do not run as root. The directory
  above them is closed to everyone else.
- Private registries: `--registry-logins` maps a host to a login sealed to the
  node.
- Allocation logs are rotated.
- A node accepts the next plan of the same goal at once. It used to refuse it
  until the previous plan's envelope expired, which added up to a minute to
  every update and every retry.
- Behaviour to check in existing goals: a create action must carry the goal's
  port and launch settings, so a plan made by an older build is refused.

### A goal is met only when it is

- A workload, a volume and a route host each belong to one goal. A second goal
  for one of them is refused with the name of the first. Two goals for one
  workload used to undo each other's work in turns, both reporting success. If
  history holds such a pair, the older goal is driven and the other suspended.
- A new secret version, another mount path, an added or removed secret or
  volume, and an agent's changed budget or tools replace the running copies.
  Previously the goal was reported as met and the old copies kept running.
- A goal that declares a network policy is met only where the policy is
  installed. On a node without `--nft`, or with `--nft-dry-run`, it is now
  blocked with the reason.
- Service names and firewall rules of a node are computed from every goal. Each
  goal used to overwrite what the others had installed. Every node that serves
  names gets them, and a node's rules go when no goal needs them.
- A node is sent its names and rules again after every new session. They were
  remembered as installed, so a node that restarted never got them back. The
  node also keeps the names itself, in `--dns-state`.
- A service with a volume can be updated, with a `destroy-stateful` approval. No
  plan could do it before. Without the approval nothing is stopped.
- Plans, the directory, routes and status no longer show an instance whose
  readiness has run out while nothing else was recorded.
- An accepted goal is a copy, so a caller cannot change what is being driven.
- Goals in one git commit are accepted whatever order their files are in.

### Honest routes and scheduled jobs

- A plan is authorized again before each further step. A node cordoned during an
  image pull still got the container, and a goal withdrawn or changed in the
  meantime was still carried out to the end.
- A route counts as served when a request through the gateway was answered. A
  gateway that was told to answer 503 used to count.
- The gateway is told when a copy is replaced. It was given addresses once, when
  the route was new, so every update of a service cut its route off.
- Tailnet routes answer only the tailnet. They were open to every client that
  could reach port 443, and asked a public authority for a certificate.
- A restarted node or Caddy gets its routes back without the server. The next
  route to change used to drop all others.
- A route that a goal no longer asks for is removed from the gateway.
- Canary weights reach the gateway.
- Caddy's admin API stays where it was. The first configuration moved it to port
  2019, so a Caddy set up differently could never be given a second one.
- A goal with a `schedule` runs when it is due, once, and is judged by its exit
  code, with retries and a deadline. It used to start at once, count as achieved
  while it ran, and be started again by its node each time it ended.
- Workloads without a port get a network. Jobs and agents had none, not even a
  way out.
- `a4s plan` shows the next run of a job. `a4s simulate` starts at the time the
  scenario was observed.
- Behaviour to check in existing goals: `concurrency: allow`, `completions` that
  differ from `replicas`, and a route on a scheduled workload are refused.
- Upgrade the nodes before the server, and read
  [the upgrade notes](docs/upgrading.md#honest-routes-and-scheduled-jobs).

### Network policy filters containers

- The rules are in each container's own network namespace, and see all of its
  traffic. They were on the host's input and output, where they cut the host off and
  never saw one container talk to another.
- They are in place before the process starts, on every start, and after a reboot
  without the server. A copy of a workload with a policy is created only where the
  current policy is in force, and nowhere on a node without a firewall.
- A rule that names a workload means its copies, at the addresses they have now. It used to include the addresses of other nodes, which can belong
  to another workload on this one, and it left out copies that were not ready yet.
- Name lookups work under a policy. They were denied.
- A wide egress range leaves out private networks, the tailnet and link-local.
- Taking a permission away ends the connections it allowed.
- The server sends permissions and no nftables script. `apply_policy` has a new
  content, so upgrade nodes and server together.
- `--nft` is `nft` by default. `--policy-state` names the kept policy.
- An update does not stop the only copy of a filtered workload where the next one
  could not start.

### Services on other nodes

- A service is reached by its name and port from any node. A name whose copies are all
  elsewhere resolved to another node's address, where nothing answered.
- The caller's node carries the connection to a node with a ready copy, over mutual TLS
  with the keys both enrolled with. `--service-subnet` and `--service-state` are new.
- A network policy covers callers and copies on other nodes. The node with the copy
  judges the calling workload, and ends its connections when the permission goes.
- The server refuses an answer to `publish_zone` that names another zone than it sent.

### Beside another platform

- `scripts/install-beside.sh` installs a4s on one host that already runs containers, and
  `scripts/remove-beside.sh` takes it away again.
- `a4s node --open-host-firewall` lets containers through a host firewall that denies by
  default, such as ufw: to each other, to name servers, and to the internet. Private
  networks and the host itself stay with the host's own rules. Off by default.
- `a4s server --file` accepts an inventory without a goal. Goals can be submitted later.
- A public certificate that was issued and could not be downloaded is asked for again.
  Caddy gives up on those. The node waits longer each time, because an authority issues
  only a few for the same name.
- `a4s diagnose` says that the gateway has no certificate, instead of a TLS error.

### Updates without a gap

- A service with one copy keeps answering while it is updated. The new version is
  started beside it, takes over once it is ready, and only then is the old one
  stopped. Previously the old copy was stopped first, and a version that did not
  start, or whose image could not be fetched, took the service down.
- No copy that is no longer needed is stopped before the gateways and names lead
  elsewhere, also when a goal asks for fewer replicas.
- Lowering the replica count together with another change no longer leaves the
  copies beyond the count running the old version.
- A copy is measured and routed at the port it was started with. A changed port
  made the old copy look broken before the new one was there.
- The same holds for a service with several copies, and for emptying a node. The copy
  that is replaced next first loses its requests, and is stopped once gateways and
  names lead to the others. Previously the last old copy could be stopped while they
  knew no other, and requests failed until they were told.
- A copy is no longer taken for broken because its last measurement ran out, or because
  it missed a single one while no other copy served.
- Set `node_loss` to `wait` for a service of which two copies must never run at
  once. It is still stopped first.

- The `hold_for` of a canary holds the rollout, not only the share of requests. Before,
  the copies were replaced as fast as they came up, and a canary with a hold of 30
  minutes was over within three.
- Another copy of the new version no longer sets the share back to the first step.
- Going back to the version that was there first, or an approved rollback, is not held.
  Before, that version was treated as the new one, and the bad one could keep most of the
  requests.
- The last old copies are not left with more requests than they would get with one
  replica missing.
- A gap in the measurements shorter than five minutes no longer starts a hold again.
- Replacing a copy no longer reloads Caddy, if the node is given a directory with
  `--gateway-upstreams`. Every reload could close a connection that had just arrived.
- A gateway forwards to copies on other nodes too, over the connections between nodes.
  A route stays on its node when its copies move, the share of a canary counts all
  copies, and a request that cannot reach one copy goes to another. It needs `--dns`,
  `address` and `gateway_port`. Update the nodes first and the server last.
- `node` in a goal's `route` names the node whose gateway serves it. That node keeps the
  route while it is away, and copies are placed only where its gateway reaches them.
- A route that moves is served by the old gateway until the new one answers, and for ten
  more minutes if the goal names the new node. Before, the old one was stopped as soon as
  the new one had its configuration, although a public host had no certificate there yet.
- A single copy with `max_per_domain` could not move to the only node its goal allowed:
  its stand-in there took its place, and the goal stayed unmet. The limit no longer
  counts for a workload with one copy, which is also updated without a gap now where only
  one node may run it.
- The address files of that directory stay for 30 seconds after the last route has let go
  of them. They were removed at once, and a request that Caddy had already taken was
  answered with 502 when a canary began.
  The node keeps the addresses of the copies in files, and Caddy reads them for each
  request. An operator who upgrades adds the option to the node's unit, or runs
  `scripts/install-beside.sh` again.
- Caddy avoids an upstream it could not reach for 2 seconds instead of 5, which is less
  than a request is tried for.
- A copy no longer fails to start because the host renumbered its own end of the
  network. `systemd-udevd` gives a new interface another hardware address, sometimes
  after the plugin has read it, and the check then refused a network that worked.
  Any new copy could meet this. The start now also says why it has no network.

### Secret files and blocked requests

- A goal can name a file that sops encrypted, by its digest, and give a workload entries of it
  as files (`key`) or as environment variables (`env`). The server passes the file on and
  cannot open it. Each node has an age key of its own, a post-quantum one, which it makes at
  its first start.
- `a4s secret` sends such a file and prints its digest. Git ingestion takes files named
  `*.enc.*` next to the goals, and a standby copies those that the goals name.
- A secret as an environment variable is set by the node's own program inside of the container,
  just before the process starts. containerd keeps the environment on disk and never gets it.
- The login for a private registry can be such a file as well.
- A route can `block` requests by path and header. The gateway answers them with 404.
- A route can tell browsers to use HTTPS only, with `hsts`.
- Secrets sealed with `a4s seal` keep working.
- Fixed: a node that was restarted between attaching a network and writing down its address
  could install no network policy any more, and the goals of its workloads stayed blocked.
- Behaviour to check in existing goals: `/.a4s` inside of a container belongs to a4s.
- Read [the upgrade notes](docs/upgrading.md#secret-files-and-blocked-requests) before the first
  goal that uses any of this.

### Several names for one app, and the request log in a file

- A route can have `aliases`: more names for the same app, each with its own certificate.
  Read [the upgrade notes](docs/upgrading.md#routes-with-aliases) first.
- `--gateway-access-log-file` writes the log of requests to a file that rotates, where a
  collector can read it.

### Images that are on the node

- A node does not ask a registry for an image that it has. Before, no new copy could start
  while the registry was away or had lost the image.

### A log of requests, and removing an app

- The gateway logs every request, with passwords and cookies masked. It is on by default. Read
  [the upgrade notes](docs/upgrading.md#the-access-log).
- `a4s remove` stops an app and takes its route away. Its volumes stay. `a4s withdraw` leaves
  everything running, as before.

### Several apps on one host, upload limits, and who asks

- A route can have a `path`. Other goals serve the rest of the host.
- `max_body_kb` limits what a request may send.
- Workloads are told the address of the visitor in `X-Real-IP`, and nobody can make one up.
  `--gateway-trusted-proxies` and `--gateway-client-header` do the same behind a proxy such as
  Cloudflare.
- Read [the upgrade notes](docs/upgrading.md#routes-with-path-or-max_body_kb) first.

### A password in front of a site

- A route can have a `login`: the gateway asks for a user and a password before anything
  reaches the workload. The password is an entry of an encrypted file, like other secrets.
- The route counts as answered only if the gateway turns away whoever has no password.
  Taking the login away from a public route needs the `public-route` approval.
- Read [the upgrade notes](docs/upgrading.md#routes-with-a-login) before the first goal that
  uses it.

### Names

- A node with `--dns` is the only name server of its containers. It answers for the services
  and passes all other names on to the name servers of the host, with a second one when the
  first is slow or refuses. Containers were given those as well before. Alpine images ask all
  servers at once, so "no such name" from the outside won now and then, and service names
  escaped to strangers.
- The node is the name server from its start and not five seconds after the first container.
- While a node with `--dns` is stopped, its containers cannot look up any name.

### Alerts

- `a4s server --metrics ADDRESS` serves the metrics to a scraper without a signature, on a
  loopback, private or tailnet address. A host that does not have the address yet starts
  without it. `scripts/install-beside.sh` takes it as `METRICS`.
- New metrics tell which goal is not met, which one waits on purpose, which node is not
  connected, when the goals were last driven, and whether the repository was read and what it
  had refused. [Monitoring](docs/operations.md#monitoring) has the conditions for alerts.

### Images that update themselves, and deleted goals

- A goal with `update` follows its image in the registry, by a tag or by the highest release.
  The server puts a newer one on trial and keeps it once the goal was met for the whole trial.
  Otherwise it goes back to the image from before, and tries the failed one once more after a
  day. `a4s server --update-interval` says how often it asks.
- The node looks the image up, with the logins it pulls with. An image of which the registry
  has lost a part, or that has none for the node's processor, is never tried.
- **Changed:** deleting a goal's file from the git repository stops the app. Its route goes
  first and then its copies, and its volumes stay. It used to do nothing. Nothing ends while a
  file in the commit cannot be read, or if the repository has no goal left at all. Read
  [the upgrade notes](docs/upgrading.md#updates-from-a-registry-and-deleted-goal-files) before
  the update.
- An app with one copy keeps serving with the old image until the new one has served beside it
  for a minute. If no node has room for both, a new image is not tried.
- New metrics tell when a registry last answered for a goal, and whether the image it has was
  undone.
- New events: `goal.leaving`, and the kinds `image.updated`, `image.kept` and `image.undone` of
  `goal.submitted`.
- Fixed: a goal that changed while the server restarted in the middle of starting a copy was
  blocked for good. The copy ran, the server did not know, and the node refuses to delete one
  that runs.

### Backups and other jobs that keep files

- A job can have volumes. An ended copy lets go of them and is removed without an approval,
  because the data stays.
- A job can read the volume of another goal while that runs, with `shared`. The volume is
  mounted read-only and stays its owner's, and the job runs on the node that has it.
- `user` says who a process runs as. A container's own volumes are given to that user, or to
  the image's. Before, only an image that runs as root could write to a volume.
- `a4s_job_success_timestamp_seconds` tells when a run of a job last succeeded.
- [Operations](docs/operations.md#backing-up-the-data-of-an-app) describes a backup with restic
  and how to restore it.
- Fixed: a copy could not be removed any more if its goal had dropped one of its volumes.
- Fixed: a container sees what its image has in `/run`. An empty directory of root's hid it, so
  that for example PostgreSQL did not start as its own user.
- Read [the upgrade notes](docs/upgrading.md#jobs-with-volumes-and-user) before the first goal
  that uses any of this.

### December maintenance

- Build with Go 1.26.12 or later. CI and releases use Go 1.27.5. Updated the
  containerd 2.3 client, x/crypto and SQLite driver. CI exercises all example
  scenarios.
- Event records are hashed in their decoded form. An event holding invalid
  UTF-8 was previously acknowledged and then made the log fail verification
  on every later open. Hashes of existing valid records are unchanged.
- Opening a second writer now fails immediately. Offline approvals require
  a stopped server. Introspection and backup can still use a live log.
- Node sessions require a single JSON value per line, up to 4 MiB in each
  direction. Larger or malformed frames terminate the exchange.
- Recovery steps require recorded checksums. Transfer and adoption recheck
  move approval. Volume attachment arms the stateful deletion gate.
- The kernel rejects invalid evidence checks and a stop following a drain in
  the same proposal. The node serializes claims with drains and only publishes
  queue, ownership and desired-state changes after successful persistence.
- Standby batches respect encoded byte limits and surface read errors.
  Model prompts omit event messages. Operator observations are validated
  before append.
- Queue scaling counts held and waiting tasks from a single observation.
  Canary holds can span readiness renewals. Cron day fields respect leading
  wildcards.
- Plans and execution agree on the rollback target. Recovery requires a
  known-good digest and, under signed-image policy, its own attestation.
- Ingress defaults to the declared port. CIDR egress outside private ranges
  requires a port. DNS replies truncate at record boundaries. Firewall
  checks use an isolated network namespace.

### Node sessions and repair

- A node session that ends leaves the server's registry at once. Previously a
  node that died stayed listed as connected until something was sent to it.
- Every request to a node has an answer limit, and a connection to a host that
  vanished is given up on within about 30 seconds. One silent node could
  previously stall every goal without limit.
- The node daemon reconnects by itself, with backoff, when its session ends or
  enrollment is refused. It previously exited cleanly when the server stopped,
  which `Restart=on-failure` does not restart.
- A node is cordoned automatically only after five minutes out of contact. New
  placement still stops at once and resumes when the node returns.
- The remediation agent names the node each action is for, and a cordon is
  settled by the server without reaching the node. Its repairs passed in
  simulation, but a server refused every one of them for naming no node.
- The kernel refuses an action on an allocation unless it names the node
  holding that allocation.
- An action for a node that is not connected is reported as blocked instead of
  being recorded as dispatched with an unknown outcome.

### Durable goals

- Submitted goals are recorded in the event log and driven again after a restart
  or a standby promotion. They were previously held only in memory, so a
  restarted server drove nothing until each goal was submitted again.
- `a4s withdraw` and `POST /v1/goals/{goal}/withdraw` stop driving a goal and
  leave its workloads running.
- The goal in `a4s server --file` takes effect when the file changes. It no
  longer reverts goals updated or withdrawn since at every restart, and
  `--status` no longer submits it.
- A recorded goal that no longer validates is suspended and reported instead of
  stopping the server.
- The event log schema is now version 2, and an older build refuses to open it.
  This build reads and backs up version 1 logs without changing them.

### Approvals and retired nodes

- `a4s approve --server` grants, revokes and approves rollbacks on a running
  server. The command could previously only write to a stopped server's log.
- `a4s approve --event-log` and `a4s diagnose` without `--file` work on logs that
  mention a node. They previously failed on any log a server had written.
- Removing a node from the inventory no longer stops the server from starting. A
  node that only history mentions is kept, cordoned and without capacity, and
  reported at startup.

### Lost nodes

- Stateless replicas on a node that is out of contact for five minutes are
  started on other nodes. They previously stayed assigned to it forever.
- When the node returns, replaced copies are stopped and deleted once their
  replacements are ready, and the automatic cordon is lifted.
- Workloads with durable data are never replaced this way. `workload.node_loss`
  set to `wait` asks for the same.
- Nothing is replaced while no node answers, or while more than two and at least
  55 percent of them are silent.
- `a4s cordon` drains a healthy node. Its goals were met, so no agent was asked to
  move anything and the node was never drained.
- A route is published again when its node no longer holds a replica.
- A node removed from the inventory no longer causes every goal to be suspended at
  the next start, and new goals to be refused.
- A restart while nodes are cordoned or unreachable no longer suspends goals whose
  spread needs them, or refuses to start over an unchanged scenario file. Goals are
  accepted against the inventory instead of the nodes that happen to be up.
- The event log schema is now version 3, and an older build refuses to open it.
- `a4s status` and `a4s_abandoned_copies` count copies a lost node may still run.

### Rollouts and placement

- Updating a workload of two or more replicas finishes. Placement asked for a slot
  the rollout had yet to empty, the kernel refused the whole proposal, and the
  availability floor kept that slot from ever being emptied.
- A replica that is not serving is replaced first and needs no availability budget.
  A workload with several broken replicas could previously not be given a fixed
  image.
- Lowering a goal's replica count removes the replicas beyond it. The goal was
  previously blocked instead.
- A replica that was created and never started is finished. It previously held its
  slot forever when its node dropped out or a step failed.
- Placement keeps to the limit of eight actions in a proposal. Two replicas with a
  port and one secret exceeded it on nodes without the image, and were never placed.
- Replicas that fit are placed when others do not.
- An action that keeps failing is tried less and less often, up to every ten
  minutes, instead of at every tick.
- Nodes report the budget an agent reserved, so the cluster's agent ceilings apply
  on real nodes.
- Evidence takes effect only once it is recorded, in one step with decisions
  operators make at the same moment.

### Anchor

- An anchor append cut short by a crash no longer stops the server from
  starting. Damage anywhere else in the file is still fatal.
- A server that finds another one writing to its anchor stops acting and
  recording, which is how a primary behaves once its standby has taken over.
- An anchor file that disappears while the server runs is reported instead of
  being replaced by an empty one.

### Event log growth

- A goal at rest no longer fills the event log. It previously recorded about
  34,000 events a day, plus a readiness renewal every 15 seconds for each
  allocation. History now records a run when it does something or says something
  new.
- A restarted server measures every goal's workloads before it acts on any, and
  drives goals in a stable order.
- The server logs how a goal's reconciliation ended when that changes instead of
  every five seconds. Metrics still count every run.

### Control kernel

- v1alpha1 vocabulary: goal, world, agent, proposal, action, policy, evidence,
  and event.
- Deterministic placement, network, rollout, storage, and remediation agents.
- Failure domains and per-workload spread ceilings, enforced by the kernel and
  selected against by the placement agent. A node that declares no domain is its
  own, so spreading works before any topology has been described.
- A cluster-wide disruption governor: a budget over a window, one failure domain
  under disruption at a time, and per-target failure backoff that escalates on
  consecutive failures and resets on observed readiness. All derived from
  recorded evidence, so they survive restart. Repairs and removals are never
  blocked by them, only paced.
- Readiness measured across the process boundary. A probe travels as a signed
  action to the node holding the allocation, is answered by the capability that
  owns that probe kind, and returns evidence the node signs with its own
  identity. It is never served from the idempotency ledger and never reaches the
  runtime: measuring is not mutating, and a remembered readiness is exactly what
  an expiring observation must not be. Before this only the co-located test
  wiring worked, so a real deployment measured nothing at all.
- Node reachability recorded as evidence from the connections the server holds,
  so node health stops being a fact nobody ever updates. Unreachable stops new
  placement and nothing more: a partitioned node keeps running what it was told
  to run, and relocating on silence is how one workload becomes two.
- Pacing told apart from failure. A goal held back by a safeguard returns a typed
  result naming the constraint and when it lifts, counted and logged separately
  from a reconciliation that failed.
- Two deadlocks fixed, both found by driving the safeguards against each other:
  a quiet cluster froze its own clock so nothing perishable ever expired, and a
  converged cluster never re-probed, so readiness lapsed and no agent had
  anything to propose about it. Readiness is now re-measured every round, and a
  measurement is applied only when it changes what is observably true, so the
  projection stays a function of the log.
- Diagnosis of the safeguards. Each control above stops work deliberately, so the
  diagnoser reports backoffs, cordoned nodes, an unschedulable cluster, and
  disruption pacing, with a named next step for every refusal they produce. The
  redacted model context carries the same facts so a model-backed explanation is
  not blind to them. `a4s status` and the metrics endpoint report the same counts.
- `a4s cordon` for planned maintenance, authenticated by the request signature,
  recorded against the operator who issued it, and durable across restart. It
  reports what still runs on the node and names durable data separately.
- Node cordon and evacuation. Draining is a cordon plus ordinary stop and delete,
  so it inherits every gate already on removal, including the operator approval
  required before durable data is destroyed. Cordon settles in the control plane,
  since the usual reason to cordon a node is that it stopped answering.
- A remediation agent walking a fixed ladder cheapest-first: cordon an unhealthy
  node, retire an allocation holding its replica slot, evacuate a cordoned node
  one allocation at a time. It may subtract but never add, and it stops after a
  bounded number of attempts rather than repairing forever.
- Image provenance as kernel policy: signed build attestations bound to a digest,
  verified against trusted signers before a pull is authorized, produced by
  `a4s attest`. A supplied attestation is always verified, so a forged one is
  never better than none.
- Cluster-wide ceilings on compute, allocation count, and agent spend, so a
  runaway control loop has a maximum cost.
- Per-agent capability grants, revision-bound proposals, and whole-proposal
  simulation before mutation.
- Policy: node health, placement labels, resource capacity, digest-pinned
  images, privileged-workload rejection, and stateful single-writer limits.
- Evidence-only world advancement through a pure, idempotent projection, with
  readiness measured by probes and expiring rather than asserted.
- Target leases with expiry, so two proposals cannot interleave on one target.
- Rolling replacement with an availability floor, and operator-approved rollback
  bound to both the failed and known-good versions.
- Cluster-wide service names, typed network policy compiled to nftables, and
  route snapshots resolved to observed endpoints.
- Volumes with generation-fenced single-writer ownership, checksummed snapshots,
  off-host backup, scheduled restore verification, and evidence-gated cross-node
  handoff.
- Opaque secret references with node-sealed material and version-only evidence.
- Agent workloads as a workload kind: pinned model and runtime, mandatory
  positive budget ceilings, scoped tool envelopes granted before start,
  provider reachability and budget capacity as placement constraints, monotonic
  spend evidence, drain-before-stop retirement, and queue-depth scaling under a
  kernel-recomputed worker ceiling.
- Model-backed diagnosis in `reason`, outside the stdlib-only kernel, with
  deterministic fallback so model availability is never a dependency.
- Canary rollout with weighted traffic. A goal declares traffic steps and an
  optional hold; the kernel derives the authorized share from the proportion of
  ready allocations running the target image, capped by how long the target side
  has been continuously healthy, and the gateway applies per-endpoint weights.
  The share is derived rather than latched, so a new version that stops being
  measured ready loses its traffic instead of holding it on the strength of an
  earlier advance. The hold is measured from the least-established target
  replica, so scaling the target side up starts the new step's hold.
- Scheduled and batch workloads: cron schedule, run deadline, required
  completions, retries, and a concurrency policy. Schedules are a pure function
  of the observed world's time and always evaluated in UTC, so placement stays
  deterministic and a daylight-saving transition cannot make a job run twice or
  not at all.
- Goals from a versioned git repository. A tracked ref is mirrored bare and every
  goal document is submitted through the same admission path as the operator API.
  Nothing is checked out, and one malformed document is reported without stopping
  the rest of the repository from converging.

### Server and node

- `a4s server`: durable event log, world projection rebuilt on every start,
  shared lease manager, and goal admission.
- An anchored warm standby, driven by `a4s standby` over the operator API. The
  primary serves hashed records in batches; the follower re-derives every hash
  against its own chain rather than copying the primary's, and refuses to
  promote unless it verifies and is at or beyond the externally witnessed head.
  The anchor is read and never written by the follower, because one that
  witnessed its own ingested head would agree with itself and let a stale copy
  promote. Not consensus: it makes a failover decision safe rather than making
  it automatically. The witness is re-read from disk at the moment of
  promotion, since the copy loaded at open is as stale as the process is old; a
  refused promotion leaves the standby following rather than consuming it; the
  replication read is answered from the sequence index, so a caught-up
  follower's poll does not cost the primary its whole history; and a divergent
  replica exits instead of retrying a history it can never legitimately become.
- Authenticated operator HTTP API. Every request carries an Ed25519-signed
  envelope bound to method, path, and body digest, made single-use by a nonce
  ledger and bounded by a five-minute lifetime. Reads are authenticated; only
  liveness is public.
- Node enrollment proving possession of an identity key, with ephemeral X25519
  shares inside the signed handshake and ChaCha20-Poly1305 per-direction record
  encryption. `--require-encryption` refuses a peer that will not negotiate.
- Signed, node-bound action envelopes with short expiry, and a durable
  idempotency ledger keyed on a digest of the authorized work.
- Evidence signed by the node that measured it, using the identity key it already
  proves at enrollment, and verified before it advances the world. Two checks
  carry the boundary: the signature must belong to an enrolled node, and the
  signer must be the node the evidence claims made the observation, so one
  enrolled node cannot attest for another. Attestations expire, because replay
  protection on an action envelope does not cover evidence travelling the other
  way. `--require-attestation` refuses unattested evidence outright.
- Container confinement beyond the OCI baseline: a default seccomp profile, plus
  optional AppArmor, a pinned uid, a read-only root, and user namespaces. The
  profile is host configuration, so an authorized action cannot request weaker
  confinement than the node was configured to enforce.
- Durable desired-state cache and a supervisor that restarts crashed workloads
  during a control-plane outage, bounded by a crash-loop budget.
- Node-side budget enforcement, a tool-call gate refusing ungranted
  capabilities, and the `a4s.agent/v1` workload runtime API on a Unix socket.
- Linux containerd v2 adapter: digest-verified pull, idempotent create and
  start, CPU/memory/PID limits, `noNewPrivileges`, empty capabilities, and
  namespaced cgroups.
- Allocation networking through CNI, a zone-only node-local DNS resolver, and
  Caddy gateway routes.

### Persistence

- SQLite in WAL mode with `synchronous=FULL`, so every acknowledged event is
  fsynced before the append returns. A hash chain is retained on top: SQLite
  establishes the rows are the ones committed, the chain that they are the ones
  a4s wrote.
- Chain invariants enforced by the schema, with the record and chain head
  advancing in one transaction under a conditional head update, so two writers
  cannot fork history.
- Versioned schema with transactional migrations; a store written by a newer
  build is refused rather than misread.
- Verified backup and restore. Backups use `VACUUM INTO`, are verified
  read-only, and anchor the chain head outside the store to detect truncation.
- Pure-Go driver, so `CGO_ENABLED=0` cross-builds stay static.
- Chain heads witnessed in an append-only anchor outside the store, checked before
  the projection is rebuilt. The hash chain catches an edit; only an outside
  witness catches replacement of a whole store whose own chain verifies.

### Operator surface

- `validate`, `simulate`, `node`, `server`, `keygen`, `keys`, `seal`, `attest`,
  `plan`, `explain`, `diagnose`, `approve`, `history`, `backup`, `restore`,
  `submit`, `status`, `events`, `cordon`, `standby`, and `version`.
- Signed operator approvals for the gated decisions, with mandatory expiry
  checked against observation time and appended to durable history before the
  projection updates. Revocation is authenticated the same way granting is.
- Causal explanation of any allocation or route, dry-run planning that reuses
  the kernel's own simulation, and deterministic diagnosis of a stuck goal.
- History narrowed by goal, target, kind, or a window bounded at both ends,
  through one filter shared by `a4s history` and the operator API, so reading a
  log file and querying a running server cannot answer differently.
- Controller keyset with active, accepted, and retired states, so a fleet
  rotates without a coordinated restart; retiring the active key is refused.
- Structured logging and in-process metrics with a Prometheus endpoint.
- systemd units for both daemons with least-privilege hardening, and SIGTERM
  handling in the node as well as the server, so a service stop unwinds instead
  of killing a dispatch in progress.

### Verification

- Race-tested unit and contract tests, including a denial matrix driven over the
  real protocol: unknown key, tampered envelope, wrong node, expired capability,
  idempotency reuse, replay after restart, stale readiness, and unapproved
  public route.
- Fuzz targets over the untrusted-input surface: scenario validation, model
  output decoding, approval verification, evidence projection, and event-store
  opening. Each asserts an invariant rather than only checking for panics.
- Event durability verified by SIGKILLing a writer mid-append across repeated
  trials; no acknowledged event was lost and the chain verified on recovery.
- The nftables compiler's own output applied to a real Linux kernel.
- Attestation denial cases driven over the real protocol: unattested, edited after
  signing, attested by a different enrolled node, and replayed after expiry.
- The git source exercised against real repositories rather than a fake, including
  a repository where every goal is malformed.
- The full round trip verified against live containerd on linux/amd64 and
  linux/arm64, covering allocation networking, the gateway, and durable volumes.
- CI: race tests, vet, gofmt, `go mod tidy`, Linux and arm64 cross-builds, the
  example simulation, `govulncheck`, and documentation link checking. Every job
  reads the toolchain from `.go-version`, which pins a patched release. Fuzz seed
  corpora run with the tests; campaigns are run locally rather than on every
  push.
- The CLI composition root is tested. Each command is a method on a `cli` value
  carrying its streams, so tests drive the real commands with buffers, including
  the remote commands against a real server behind its operator API.
- `internal/fsutil` is the one implementation of atomic replace, exclusive
  create, and directory sync, used by the CLI, the node, and the event log.
- Apache-2.0 license, build-time version stamping, and a release script
  producing checksummed binaries for four platforms.

### Fixed

A review of every package found the following, each now covered by a test that
failed before its fix. Confirmed defects not yet fixed are listed in
[project status](docs/project-status.md).

- Authority could be minted from below. The engine projected any evidence an
  executor or prober returned, so a compromised enrolled node could answer a
  pull with an operator approval. Evidence is now admitted against a
  default-deny table of what each action and check can produce.
- `apply_policy` authorized any nft script and `publish_zone` any records. The
  kernel now recompiles both from the goal and authorizes only an exact match,
  and node-reported addresses must be IPv4 before they reach a rule.
- Actions were not confined to their goal: one goal's restore approval could
  overwrite another goal's volume, secrets and tools could be installed into
  another workload, and a create could alias a replica or escape its backoff.
- The first approval granted to any goal blocked admission of every other goal.
- A revoked approval could be reinstated by replaying its original grant or
  the revocation itself, and a grant issued in the future escaped the lifetime
  ceiling.
- A route already serving one workload could be taken by another, and an
  invalid network policy was admitted and then silently skipped.
- Leases treated another goal's identical proposal id as a retry.
- Projection: dry-run prunes and collections deleted world state, a negative
  tool count panicked it, stale spend un-exhausted agents, and deleting an
  agent leaked node budget. Budget addition now saturates instead of wrapping.
- Rollback grants were chosen in map order.
- The event log accepted rewritten history whose chain head row was left
  unchanged, stored a diverged record before refusing it, lost a preserved log
  when two restores ran in one second, and let a backup delete the live log.
- An empty replica could promote against a missing anchor, and an unmounted
  anchor directory was silently created.
- Operator writes and reconciliation raced on event sequence numbers, leaving
  dispatched actions with no completion record.
- A captured mutating API request could be replayed after a restart, and an
  unbounded cordon reason could stall replication for good.
- The model client forwarded its API key on redirects and read responses
  without a bound; `diagnose --model` never reached the provider.
- Node: a malformed sealed secret panicked the process; secrets sharing a mount
  basename overwrote each other and were bound at the host path instead of the
  declared one; prune deleted the last real snapshot in favour of a scratch
  directory; a torn ledger append made the node unbootable; the supervisor
  restarted workloads mid-stop and stopped supervising after one bad entry; the
  server kept using a closed session after a node reconnected; the handshake
  read unbounded input and could drop the first encrypted record; two resolvers
  answered each other forever; released addresses were never reused; the HTTP
  probe followed redirects; cancellation did not end a node session; and state
  files were replaced without syncing their directory, or at all.
- CLI: `keygen` overwrote existing private keys, `keys rotate` stranded an
  orphan key on a refused rotation, keysets were rewritten in place, `-h` exited
  non-zero, the server checked required flags after opening its log and kept
  running when its API could not bind, rollback images were derived in map
  order, and oversized server responses were silently truncated.
- CI built and tested with a Go release carrying reachable standard-library
  vulnerabilities.

- An event log holding undecodable event blobs no longer opens cleanly. Opening
  only checked that the chain head and the row count agreed, which such a store
  satisfies, so it came up and then failed in whichever caller read records
  first — a projection rebuild, a backup, or a replay. The chain is now verified
  at open, since recovery is the normal startup path and a control plane must not
  come up believing history it cannot read. Found by `FuzzOpen`.

### Not implemented

- Multi-server consensus or high availability; one server owns the event log.
- Distributed tracing. Structured logs and metrics exist; spans do not.
- Secret rotation without a workload restart, and a Vault-backed broker.
- Non-root containers by default outside of production. The mechanism exists; the
  default remains the image's own user, since changing it breaks images not written
  for it.
- Direct node-to-node transfer streaming; volumes move through a shared store.
- IPv6 allocation addressing.
