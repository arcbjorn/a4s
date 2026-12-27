# Upgrading and rolling back

How to move a running a4s deployment to a new build, and how to get back if it
goes wrong. See [support matrix](support-matrix.md) for what each build
requires.

The operator API serves plain HTTP. Requests are signed, but responses and
query strings are unsigned. Use localhost or an authenticated tunnel.

## a4s updates itself

A release holds everything a host runs: a4s, containerd, runc, the CNI plugins, Caddy and
sops, as one tested set with one signature. On a host from `scripts/install-beside.sh`:

```bash
a4s update check                 # what runs, what is wanted, what is the newest release
sudo a4s update plan             # what would be replaced and restarted; changes nothing
sudo a4s update apply v0.3.0     # do it
sudo a4s update rollback         # back to the version before, with the history it had
```

### The wanted release in git

The version of a host is a wish like any goal. Give the server `--git-release` with the path
of a file in the repository that has the goals, outside of the directory of the goals:

```json
{"version": "v0.3.0"}
```

```json
{"channel": "stable", "window": {"days": ["tue", "wed"], "start": "02:00", "end": "04:00"}}
```

| Field | Says |
| --- | --- |
| `version` | Exactly this release |
| `channel` | `stable`: the newest release that is not a preview |
| `window` | When an update may begin, in UTC, with times as `02:30`. Without it, at once. `days` can be left out |
| `after` | Another host goes first, see below |
| `attempt` | A version that went back is left alone. Raise this number to try it once more |

```json
{"channel": "stable", "after": {"metrics": "http://100.64.0.7:7481/metrics", "for": "2h"}}
```

With `after` a version waits until another host has shown that it works. That host has to run the
same version, must not have gone back, and has to have every goal met for as long as `for` says.
Only what was seen from here counts: the time begins with the first look at which all of that is so,
and anew after one at which it is not. A host that cannot be asked holds the version back and does
not take that time away. Needs v0.3.0 on the host that has it in its wish.

The server writes the wish next to its event log. `a4s-update.path` sees that and starts
`a4s-update.service`; `a4s-update.timer` starts it every 15 minutes for windows, for the
channel, and for an update that lost its power. Most of the time there is nothing to do and
nobody is asked anything. Without a wish it looks once a day whether there is a later release,
for the metrics, and nothing more. `systemctl disable --now a4s-update.timer a4s-update.path`
ends that too.

### What an update does

1. **Look.** It gets the signed release file and refuses a version that is older, that leaves
   a minor version out, or that needs a later one to start from. It gets the parts that are
   new, compares their checksums, and looks at the room on the disk.
2. **Try.** The new a4s reads a copy of the history with the options of this host, as the user
   it will run as. If it does not, nothing has been touched.
3. **Save.** The files it will replace and, with the server stopped, the history.
4. **Replace.** The server first, then the node. containerd and Caddy are only restarted if
   they change. Only parts that this host has are replaced: one that uses the containerd of
   its distribution keeps it.
5. **Judge.** Before anything is touched, it notes what is well: services, nodes, goals, routes,
   and the sites the gateway has. All of that has to be so again within 90 seconds
   (`--patience`), with a server that says it is the new version. Something that is not reported
   any more counts as lost.
6. Otherwise it **goes back**, history included, and holds the version back. What was submitted or
   decided in those seconds is lost with it. Going back is judged the same way: if the old version
   does not get everything well again either, it says so and keeps what it saved.

If the host itself goes down in the middle, the next start of the service goes back and ends with
that. The start after it tries once more. After a second interruption the version is held back.

`a4s update rollback` holds the version back as well, so that a channel does not bring it again. It is
told as pending and not as failed. A later version, a higher `attempt`, or `a4s update apply` ends
that.

Containers go on running through all of it, and sites are served. A release that brings a new
Caddy is the exception: new connections are refused for about a tenth of a second.
Containers use a new runc from their next start on.

Units are not replaced: they belong to the host. If a version needs a new option, its notes
say so, and step 2 finds most of what is forgotten.

### Which versions go together

| | Rule |
| --- | --- |
| Next version | Any later one with the same or the next minor number. Never an older one. A release can say in its signed file from which version on it can be reached, and then that counts instead |
| Server and node | The server first. A node may be one minor version behind its server, and never ahead |
| Standby | Before its primary, by hand |

A node on a host without a server is not updated by this: replace it by hand, after its
server. It is the last part of [what follows](#order-of-operations).

### Trust

The server decides nothing here and gets no rights: it hands on a version. What replaces files
runs as root for these seconds and takes only releases signed with a key that is built into
the a4s that runs. So whoever controls the server, the repository or the place with the
downloads can choose among later releases, and cannot bring in a program.
[Releasing](releasing.md) says how that signature is made. To check something by hand:

```bash
a4s update verify release.dsse a4s-0.3.0-linux-amd64
```

### Watching it

`--update-status /var/lib/a4s-update/status.json` on the server gives the metrics
`a4s_update_*` in [operations](operations.md). Worth an alert:

```promql
a4s_update_failed == 1
a4s_update_pending == 1          # for some days
a4s_update_security == 1
time() - a4s_update_checked_timestamp_seconds > 86400
```

## A build that is not a release

```bash
sudo ./scripts/upgrade.sh --check ./a4s          # does the new build read this history?
sudo ./scripts/upgrade.sh ./a4s                  # replace, and go back if it fails
```

The same steps for one binary that you built yourself. It is also the way from a version
before v0.2.0, which has no `a4s update`.

Read the notes for each version below first. New options belong into the units before it is run.
What follows is the same by hand, and what a control plane on more than one host needs.

## Before upgrading

Save the base inventory, goal documents, keys and external anchor separately.
A backup preserves event history, including submitted goals and recorded
approvals. Keep the same base world for replay.

Take a verified backup while the server is running.

```bash
a4s backup --event-log /var/lib/a4s/events.log --out /backups/events-$(date -u +%Y%m%dT%H%M%SZ).log
a4s backup --verify /backups/events-<stamp>.log
```

The verify step is not optional. It re-derives the hash chain and checks the
recorded head, which is what distinguishes a recovery point from a file that
happens to exist.

Record what is running, so a later comparison is possible:

```bash
a4s status --server http://control:8080 --key-id ops --operator-key ~/.a4s/ops.key --json > /tmp/before.json
a4s version --json
```

## December maintenance compatibility

- The build requires Go 1.26.12 or later. Event logs move between builds made
  with Go 1.26 and 1.27 in either direction. Node sessions accept one JSON
  value per line with a 4 MiB limit in either direction.
- Use one writer per event log. Leave its `.lock` file in place, including
  across restarts. Stop the prior writer before starting a new build.
- Check goals for unbounded public CIDR egress and missing ingress ports.
  Review stepped wildcard cron schedules and queue worker limits.
- Confirm recovery points carry checksums. Reissue rollback grants that
  omit either pinned image and supply `workload.rollback_attestation` if
  the cluster requires signed images.

- Event log schema 2 records submitted goals. The first server start on this
  build upgrades the log, and an older build then refuses it, so take the backup
  first. Earlier builds never recorded goals: submit API goals once more after
  this upgrade, and not after later ones.
- Upgrade a standby before its primary. An older standby cannot reproduce the
  hash of a record that carries a goal, and stops replicating.

## Replacement of lost nodes

- Event log schema 3 records replaced replicas and the `node_loss` field. As with
  schema 2, the first server start upgrades the log and older builds then refuse
  it. Take the backup first, and upgrade a standby before its primary.
- Stateless replicas on a node that is out of contact for five minutes now start
  on other nodes. Set `node_loss` to `wait` on workloads that must never run
  twice at once before starting the new server.
- Upgrade every node. An older daemon refuses `remove_abandoned`, so replaced
  copies keep running on it and the node stays cordoned until it is upgraded.
- Automatic cordons recorded by an earlier build are indistinguishable from an
  operator's and stay until `a4s cordon --node ID --undo`.
- A cordoned node that is healthy is now drained, which previously happened only
  if its goals were unmet. Lift cordons that were meant only to stop placement.
- Rolling updates of two or more replicas now finish. They previously stopped
  after the first replica, so a goal that was left blocked by one continues as
  soon as the new server starts.
- Replicas beyond a goal's count are now removed. Compare the running replicas
  with each goal before upgrading.
- Node daemons report the budget an agent reserved. The cluster's agent ceilings
  previously counted nothing on real nodes, and count agents created after the
  upgrade of their node.

## Honest routes and scheduled jobs

- Event log schema 4 records what a gateway was given and the runs of jobs. As
  before, the first server start upgrades the log and older builds then refuse it.
  Take the backup first, and upgrade a standby before its primary.
- **Upgrade the nodes before the server.** The new server names addresses in
  `publish_route` and the run in `create_allocation`. An older node refuses both,
  so no route is updated and no job starts there. Nothing that runs is disturbed.
- Every route is published and measured once more after the upgrade. A public
  route whose approval has expired keeps serving. It needs a new approval if it
  has to move to another node.
- Goals with a `schedule` were started at once and restarted whenever they ended.
  The new server removes those copies, also in the middle of their work. It then
  runs each job once for the latest time that was due since the goal was
  submitted, and from then on when it is due. Withdraw such a goal before the
  upgrade and submit it afterwards to wait for the next time instead.
- Remove `concurrency: allow`, set `replicas` equal to `completions`, and remove
  routes from goals with a `schedule` first. A goal that breaks one of these rules
  is suspended when the server starts.
- Goals without a port get a network, an address and a service from the next copy
  on. A copy that runs without one keeps running.
- Give the node its Caddy's admin API as `host:port`. A Caddy whose API listens
  elsewhere than on port 2019 could be configured only once before.
- A route whose node no longer holds a replica of its workload no longer counts
  as served, and is published again. A public one needs a live approval.

## Network policy on container traffic

- **Upgrade the nodes before the server**, and soon after each other. The two
  understand each other's network policy only when both are new. In between, a
  policy that changes is refused and its goal is blocked. Nothing that runs is
  disturbed.
- A policy filters now, which it did not before. Read the ones you have. A workload
  with a policy reaches nothing its `egress` does not list, except the resolvers. A
  wide `to_cidr` such as `0.0.0.0/0` leaves out private, tailnet and link-local
  addresses.
- A workload named in a rule means its copies on every node. Before, it did not cover
  a caller or a copy on another node.
- `nft` is used wherever it is installed, without `--nft`. The host is not filtered.
  An older build with `--nft` did filter it, and its rules stay until the next reboot
  or until `nft delete table inet a4s` is run on the host.

## Services on other nodes

- **Upgrade the nodes before the server**, and soon after each other. The names a
  node serves have new content, and an older node cannot confirm it. Its names stay
  the ones it had until it is upgraded.
- A name that has copies only on another node used to resolve to that node's address,
  where nothing answered. It now resolves to an address in `--service-subnet`,
  `10.43.0.0/24` unless you say otherwise. Choose another range if the host already
  uses that one.
- `address` and `gateway_port` in the inventory switch it on. The gateway port must be
  free on the host. Only other nodes need to reach it.

## Order of operations

Check action compatibility before a rolling upgrade. A new server can
issue actions an older node cannot execute.

1. Stop the server. Nodes continue supervising their local desired state.
2. Replace the server binary and verify recovery with the same base scenario
   while the daemon is stopped. Compare the recovered revision with the
   recorded revision and account for any intervening events.

   ```bash
   a4s server --event-log /var/lib/a4s/events.log --file scenario.json --status
   ```

3. Start the server. `--status` in the previous step lists how many goals it
   recovered and names any it suspended. Nodes reconnect within about
   30 seconds. A node daemon from before the December session changes exits
   when the server stops and has to be started again by hand this once.
4. Upgrade one node and confirm it re-enrolls and its workloads stay running.
   Then continue with the rest.

A node is upgraded by replacing its binary and restarting it. Keep it out of
contact for less than five minutes, or its stateless work is replaced on other
nodes and it is cordoned until its old copies are removed. An action whose
answer was lost is not replayed. The server proposes what is still missing, and
actions are safe to repeat.

## Rotating the controller signing key

Rotation is separate from upgrading and can be done independently. It is three
steps because a signature outlives the moment it was made:

```bash
a4s keys rotate --keyset /etc/a4s/keyset.json --key-id control-2 --out /etc/a4s/control-2
# Distribute the keyset to every node and restart the server with the new key.
a4s keys retire --keyset /etc/a4s/keyset.json --key-id control-1
```

Retiring before every node has the new keyset will make those nodes reject
capabilities. See `a4s keys list` for the current state.

## Rolling back a workload

The target must match the recorded known-good image and the grant subject must
match the goal image. The command reads both from the server and prints them.
For a stopped server, give `--event-log` and its path instead of `--server`.

```bash
a4s approve --server http://control:8080 --goal web-public \
  --scope rollback --workload web \
  --operator you --key ~/.a4s/ops.key --key-id ops --reason "bad deploy"
```

A rollback remains active while the grant is valid and the goal asks for
the failed image. Updating the goal to the known-good image ends the rollback.

## Copies on other nodes behind a gateway

- Update every node before the server. An older node refuses a route that names a copy
  on another node, and lets no gateway of another node in.
- Before a node goes back to an older build, take the server back first and wait until
  the routes were published again. An older node takes the address of a copy elsewhere
  for one of its own.

## The node of a route

- Update the server, and a standby, before a goal names a `node` for its route. An older
  build refuses such a goal.
- Take a [backup](#before-upgrading) right before the first such goal. Once the log holds
  one, an older build refuses the whole log with `invalid hash`, also if the goal was
  withdrawn since. Rolling back then means to restore that backup. A log without such a
  goal can be read by both.

## Secret files and blocked requests

- Update every node first, then a standby, then the server. Install sops 3.12 or later on the
  nodes that open secret files. Everything that ran before goes on without it.
- A node makes an age key at its first start on this build, in `/var/lib/a4s/age-key.txt`
  unless `--age-key` says otherwise. The path has to survive a reboot.
- An older build refuses a goal with `key`, `env` or a digest in a secret, or with `block` in
  its route. Take a [backup](#before-upgrading) right before the first such goal: once the log
  holds one, an older build refuses the whole log with `invalid hash`, as described above.
- Secrets sealed with `a4s seal` keep working, and nothing has to be moved.
- `/.a4s` inside of containers belongs to a4s. A goal that mounts something there is suspended.

## Updates from a registry and deleted goal files

- **Deleting a goal's file from the repository now stops the app.** Before, it did nothing.
  Compare `a4s status` with the repository before the update: goals whose files were deleted
  earlier and that are driven still end with the first commit the new build reads. Withdraw the ones
  that should keep running. This concerns goals that came from the repository only.
- Update every node before the first goal with `update`. An older node refuses the question with
  `unknown field "update"`, and the goal keeps its image.
- Take a [backup](#before-upgrading) right before the first such goal. Once the log holds one, an
  older build refuses the whole log with `invalid hash`.
- An older build does not know a goal that is leaving. It drives it as before.

## Controller epochs, the second handshake, and admission for production

- **This time the server goes first, and the nodes right after it.** A new server takes both
  handshakes. A new node takes no server that cannot prove its key, so it stays disconnected
  from an old one, and its copies run on meanwhile.
- Until a node is updated, the server leaves out of an action what that node cannot read. The
  copies it makes have no [uid](control-protocol.md#copies). Workloads with `containers`, init
  steps and restarts of a copy that hangs are refused there, with a message that names the node.
- **Say what the control plane is for, or the server does not start.** Add
  `--environment test` to its unit to have everything as it was. `production` refuses goals
  that leave their network policy, user or node open, requires `--image-signers` unless
  `--require-signed-images=false` is given, and ends no goal because its file is gone from
  git. **Whoever replaces only the binary has to add this to the unit first.**
  `scripts/install-beside.sh` writes `test` unless `ENVIRONMENT` says otherwise.
- Goals that were accepted before go on. In production they get no new copy until they state what
  is missing: not after a crash and not on another node. What runs is left alone, so an update or
  a drain waits as well. **A scheduled job makes a new copy for every run, so its runs stop**,
  a nightly backup among them. `a4s check` lists all of this beforehand.
- A workload that starts as root needs a grant with `root` in the server's
  [workload policy](control-protocol.md#grants-for-single-workloads) in production.
- Take a [backup](#before-upgrading) right before. Event log schema 6 makes older builds
  refuse the log from the first start on, and `a4s restore` starts a new epoch in it.
- Use `after`, `protects`, `health`, `expect` and `login.except` in goals only when
  every node is updated. An older node refuses such a route, and gives a job no
  `A4S_JOB_GENERATION`.
- A copy that runs and does not serve is restarted now, and then replaced. Set
  `health.startup` for workloads that take longer than 3 minutes to start, or 10 minutes with
  a volume, **before** the upgrade of the server.
- Update a standby before its primary and start it with `--accept-unsigned` until the primary
  is updated too. After that give it `--public-key`. Promoting one now takes `a4s takeover`.
- `--require-encryption` is on unless it is turned off.

## Routes with `hsts`

- Update every node first, then a standby, then the server, and take a [backup](#before-upgrading)
  right before the first goal with `hsts`. An older node refuses the route, and an older build
  refuses the whole log with `invalid hash` once it holds such a goal.

## Routes with `aliases`

- Update every node first, then a standby, then the server, and take a [backup](#before-upgrading)
  right before the first such goal. An older node serves the `host` alone, so the goal is never
  met, and an older build refuses the whole log with `invalid hash` once it holds such a goal.

## Images that are on the node

- A new copy starts from an image that is on the node, without asking its registry. Taking a
  login away no longer keeps a node from starting what it has. Remove the image from
  containerd for that.

## The access log

- A node writes one from now on, to wherever Caddy logs. Look at the space that the journal may
  use, or turn it off with `--gateway-access-log=false`. Caddy is reloaded once for it.
- It names the addresses of visitors. Whether you may keep those, and for how long, can depend
  on the law where you are.

## Routes with `path` or `max_body_kb`

- Update every node first, then a standby, then the server, and take a [backup](#before-upgrading)
  right before the first such goal. An older node refuses the route, and an older build refuses
  the whole log with `invalid hash` once it holds such a goal.
- Caddy is reloaded once when a node is updated, because the gateway now says who asks in
  `X-Real-IP`. A workload that got this header from its visitors before gets the real address.

## Routes with a `login`

- Update every node first, then a standby, then the server, and take a [backup](#before-upgrading)
  right before the first goal with a `login`. An older node refuses the route, and an older
  build refuses the whole log with `invalid hash` once it holds such a goal.
- A node that is put back to an older build never serves such a route without its password. It
  cannot read the file with its routes, says so in its log, and leaves Caddy as it is. When Caddy
  is restarted then, that node serves none of its routes until the server sends them.

## Jobs with volumes, and `user`

- Update every node first, then a standby, then the server, and take a [backup](#before-upgrading)
  right before the first goal that uses a volume in a job, `shared` or `user`. An older node
  refuses the plan, and an older build refuses the whole log with `invalid hash` once it holds
  such a goal.
- From the next time a container is built, its volumes belong to the user its process runs as.
  Files in them that belong to somebody else than the directory does keep their owner. Nothing
  changes for a process that runs as root, or that has its volume already.
- From then on `/run` is the image's, as with Docker and Kubernetes, and no longer an empty
  directory in memory. What a process leaves there survives its restart, until the copy is
  replaced. On a node with `--read-only-root` nothing can be written there: give such an app a
  volume at the path it needs.

## Goals that come from Kubernetes

- Take a [backup](#before-upgrading) right before the first goal with `kubernetes` in it, which is
  every goal that [`a4s convert`](kubernetes.md) has made from objects. An older build refuses such a goal,
  and refuses the whole log with `invalid hash` once it holds one. With `--plain` the goal is one
  that older builds know.
- Nodes do not see the field, so nothing has to be upgraded in a certain order.

## Generations, copies and containers

- **Take a [backup](#before-upgrading) before the server is upgraded.** The event log goes to another
  schema and an older build does not open it any more. Going back means restoring that backup.
- The order is the one of [controller epochs](#controller-epochs-the-second-handshake-and-admission-for-production):
  a standby, then the server, then the nodes. Submit goals with `containers` when every node
  they may run on is updated.
- No copy is replaced. One from before has no uid and is taken for the one that is meant.
- **Approvals from before the upgrade count for nothing.** Give them again. From now on one is for the
  version of the goal that was submitted when it was given, so submit first and approve then. An
  older `a4s approve` cannot do it. A public route that is served already needs none.
- `a4s seal` refuses to replace a sealed version. Use a new version for new content.
- A node keeps its attempts at init steps in `--init-journal`, by default next to its other state.
  Do not delete that file while a goal with `init` is there.
- Containers that run as root, with capabilities or with a directory of the node need both the
  server's `--workload-policy` and the node's `--container-ceiling`.

## Nodes behind a firewall that denies by default

- Nothing changes without `--open-host-firewall`. Before you add it, look at the goals
  without a network `policy`: with it, their containers get out to the internet.
- It works for the containers that run already. `--dns` is different: a container knows the
  name server of its node only if it was built with that option, so replace the copies after
  adding it. See the next section for the ones built by an older version.
- To take the rules away, start the node once without the option, and before you go back to
  an older build, which does not know them. A reboot removes them too.

## Nodes with `--dns`

- Containers built from now on are given the node as their only name server. It has to be
  reachable from them: where the host's firewall denies by default, use
  `--open-host-firewall` or a rule of your own for port 53, UDP and TCP.
- Containers that run already keep the list they were built with, and it keeps working. In
  Alpine images service names fail now and then until the copy is replaced.
- **Before you go back to an older build, or take `--dns` away, plan to replace every copy
  built since.** An older node refuses names outside a4s, and those copies have nobody else
  to ask.

## Rolling back a4s itself

If a new a4s build misbehaves:

1. Stop the server.
2. Restore the binary you were running before.
3. If the log has since been written by a newer schema, the older build refuses
   it rather than misreading it. Restore the backup you took:

```bash
a4s restore --from /backups/events-<stamp>.log --event-log /var/lib/a4s/events.log
```

Use the older build for this, if it knows no controller epochs: the newer one records one in
the log it restores, and an older build then refuses it. A node that has served a later epoch
refuses an older server as well. Roll the nodes back too, and move their
`--controller-state` file away.

`restore` verifies the archive before touching the destination and preserves
any existing log alongside the restored one, so a bad restore does not destroy
the history it was meant to recover.

Nodes can be rolled back the same way: replace the binary and restart. A node
holds no authoritative state beyond its idempotency ledger and desired-state
cache, both of which are safe to replay against.

## After upgrading

```bash
a4s status --server http://control:8080 --key-id ops --operator-key ~/.a4s/ops.key
a4s events --server http://control:8080 --key-id ops --operator-key ~/.a4s/ops.key --limit 20
```

Compare the recovered revision, allocation count, and route count against what
you recorded. A lower allocation count after an upgrade means workloads were
lost, not that the upgrade succeeded quietly.
