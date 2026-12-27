# Operations

How to watch, keep and repair a host with a4s. How it gets there is in [installing](install.md), and what to do
with apps in [running apps](apps.md). When the controller is gone, go to [recovery](recovery.md).

```bash
sudo a4s status                                  # goals, and what holds something back
sudo a4s events --since 1h                       # what was decided and done
journalctl -u a4s-server -u a4s-node             # what the programs say
ls /var/log/a4s/allocations                      # what the apps print
```

## Monitoring

`a4s server --metrics 100.64.0.7:7481` answers `GET /metrics` in the Prometheus text format,
which VictoriaMetrics and Prometheus read. Without the option nothing is served there.

A scraper cannot sign requests, so this address asks for no signature. It names your goals and
nodes and says how they are, and it changes nothing. The server refuses an address that is not
a loopback, private or tailnet one. If the host does not have the address yet, as right after a
boot, the server starts without it and keeps trying. `install.sh` takes the
address as `METRICS`.

| Metric | Says |
| --- | --- |
| `a4s_goal_met{goal}` | 1 if the goal was met when it was last driven. 0 for one that is suspended |
| `a4s_goal_waiting{goal}` | 1 while a goal that is not met waits because you wanted it to, every copy serves and the route answers: a canary holds, a route has just moved, or a new image is on trial |
| `a4s_node_connected{node}` | For each node of the inventory, whether it is connected |
| `a4s_goals_checked_timestamp_seconds` | When all goals were last driven. The values above are as old as this |
| `a4s_git_read_timestamp_seconds` | When the repository was last read. Only with `--git-remote` |
| `a4s_git_rejected_files` | Goal and secret files that were refused in the commit that applies |
| `a4s_git_commit_info{commit}` | Always 1, for the commit whose goals apply. A pipeline that pushed a change waits for its commit here, and then for `a4s_goal_met` |
| `a4s_image_checked_timestamp_seconds{goal}` | When a registry last said which image it has, and nothing stood in the way of it. Only for goals with `update` |
| `a4s_image_update_undone{goal}` | 1 if the image the registry has failed here, and the one from before runs |
| `a4s_job_success_timestamp_seconds{goal}` | When a run of a job last succeeded. There is none for one that never did. Only for goals with `schedule` |
| `a4s_job_accepted_timestamp_seconds{goal}` | When the goal of a job was accepted, which is what one that never succeeded is measured by |
| `a4s_job_generation_timestamp_seconds{goal}` | The scheduled time of the first job of the chain, for the last run that succeeded |
| `a4s_backup_verified_timestamp_seconds{workload}` | The same for the jobs that name a workload under `protects`: when the data was copied that has been restored since. There is none before the first time |
| `a4s_backup_expected_timestamp_seconds{workload}` | Since when there is a job that protects the workload |
| `a4s_goal_escalated{goal}` | 1 once everything that is done automatically was done and a copy still does not serve |
| `a4s_goal_image_current{goal}` | Whether every copy runs the image of the goal |
| `a4s_goal_held{goal}` | 1 for a goal whose file is gone and whose end waits for an approval |
| `a4s_git_history_refused` | 1 while the repository does not follow the commit that was applied last |
| `a4s_route_verified{route}` | Whether the route answers what the goal expects |
| `a4s_reconcile_oldest_pending_seconds` | How long the goal that waits longest has been waiting for a worker |
| `a4s_reconcile_running_seconds{goal}` | How long each goal that is being driven has been |
| `a4s_reconcile_duration_milliseconds{goal}` | How long that took the last time |
| `a4s_reconcile_busy_workers{lane}` | Goals that are being driven, as `repair` and as `deployment` |
| `a4s_deciding_seconds` | How long one goal has kept all others from deciding |
| `a4s_controller_backup_timestamp_seconds{destination}` | When the newest [archive of the controller](recovery.md) was taken that a destination has confirmed. 0 for never |
| `a4s_update_checked_timestamp_seconds` | When [the updater](upgrading.md#a4s-updates-itself) could last tell what this host should run |
| `a4s_update_pending`, `a4s_update_failed` | 1 while the wanted release does not run, and 1 if it went back |
| `a4s_update_available`, `a4s_update_security` | 1 while there is a later release, and 1 if that closes a known hole |
| `a4s_controller_epoch`, `a4s_controller_superseded` | How often control was taken over, and 1 if it was taken over from this one |
| `a4s_controller_memory_bytes` | What the server takes |
| `a4s_gpu_copies{node,gpu}` | How many copies have each [GPU](gpus.md). 0 is a free one, and more than 1 share it |
| `a4s_environment{environment}`, `a4s_build_info{version}`, `a4s_node_info{node,version}` | Always 1. What this is for, and which versions run |

`a4s node --metrics 100.64.0.7:7482` serves what only the node knows, on the same terms:

| Metric | Says |
| --- | --- |
| `a4s_allocation_memory_bytes{allocation}`, `a4s_allocation_memory_limit_bytes{allocation}` | What a copy takes and what it may. Files in the cache that nobody asked for again do not count: the kernel drops them when it needs the room. One with several containers has a series for each, as `copy.container` |
| `a4s_allocation_oom_kills{allocation}` | How many processes the kernel ended because of that limit |
| `a4s_allocation_restarts{allocation}` | How often the node has started it again by itself |
| `a4s_node_build_info{version}` | Always 1 |
| `a4s_node_reboot_required` | 1 while the host waits for a restart, on Debian and Ubuntu. a4s never restarts a host |

The counts of `a4s status` are there too. The reason why a goal is not met is not: it can name
things that a reader of metrics should not see. `a4s diagnose --event-log PATH --goal ID` gives it.

These conditions are worth an alert. A goal is not met for a moment in every update, and one that
keeps crashing is met in between. So the third one counts the minutes, out of the last 20. The last
two concern apps that keep running, so they can wait for the morning:

```promql
up{job="a4s"} == 0
a4s_node_connected == 0
sum_over_time((1 - a4s_goal_met - a4s_goal_waiting)[20m:1m]) > 10
time() - a4s_goals_checked_timestamp_seconds > 900
time() - a4s_git_read_timestamp_seconds > 900
a4s_git_rejected_files > 0
a4s_image_update_undone == 1
time() - a4s_image_checked_timestamp_seconds > 86400
```

For jobs it depends on how often each one runs. This is for backups that run every night and
have names that end in `-backup`:

```promql
time() - (a4s_job_success_timestamp_seconds{goal=~".*-backup"} or a4s_job_accepted_timestamp_seconds{goal=~".*-backup"}) > 129600
```

The second half is for one that never succeeded: it has as long as any other, counted from when it
was accepted.

The server cannot report that its own host is gone, nor that a site cannot be reached from
outside. Ask the public address of a site from another machine as well.

## Data requiring backup

| Path | Purpose | Recovery behavior |
|---|---|---|
| Event log (SQLite) | Intent, decisions, evidence, audit chain | Verified on open; world projection rebuilt from it |
| Node ledger JSONL | Successful idempotency results | Replay restores deduplication |
| Desired-state JSONL | Server-authorized intent the node supervises | Replay restores local supervision |
| Volume state JSONL | Single-writer volume ownership and generation | Replay prevents a second writer |
| Volume root | Durable workload data | Snapshot, off-host backup, verified restore |
| Allocation logs | Workload diagnostics | Not control authority |

[Recovering the controller](recovery.md) describes one archive with all of the control-plane
files, encrypted and taken to another machine every ten minutes. What follows is the event log
by itself.

The event log is the only authoritative controller state; everything else is
derived from it. Back it up with `a4s backup`, which uses `VACUUM INTO` and is
transactionally consistent without stopping writers, and records the chain head
outside the file so truncation is detectable:

```bash
a4s backup --event-log /var/lib/a4s/events.log --out /backups/events-$(date -u +%Y%m%dT%H%M%SZ).log
a4s backup --verify /backups/events-<stamp>.log
```

The verify step is what distinguishes a recovery point from a file that happens
to exist. Do not copy the database by hand while a writer is running.

Secret files are not in the event log. They are in `secret-files` next to it, encrypted, and
the server needs them to start a workload on a node that never ran it. Keep them in git, or
back up the directory. A node's age key needs no backup if every file is encrypted for an
offline recovery key too: a new node makes a new key, and the recovery key opens the files
to encrypt them for it.

containerd metadata and snapshots are external state. The control plane
reconciles them against durable goals and observations; they are not a
replacement for the event log.

## One writer for an event log

A server, standby or offline command
opening an owned log for writing fails immediately. Keep its adjacent
`.lock` file in place, even after shutdown. The OS releases the lock on exit.
Use a local filesystem with advisory locking and a single canonical path for
each log. Avoid hard links and stop readers as well as writers before restore.
History, planning, diagnosis and backup can read a live log.

## Failure response

### Event log corruption

Stop mutation. Preserve the corrupt database and an independent copy. Do not
edit rows through `sqlite3` to make startup pass: the hash chain exists to catch
exactly that, and an edit that satisfies SQLite still breaks the chain. Determine
whether the cause is storage failure, accidental edit, or compromise. Restore a
verified backup with `a4s restore`, which verifies the archive before touching
the destination and preserves the log it supersedes, then reconcile missing
dispatched actions against node ledgers before reissuing anything.

A restored log is as old as its backup, and so are the goals in it. Submit the current ones
before the server drives the old ones, or start it with the repository they come from: a workload
without volumes that was updated since would go back to its old version first. Copies that the
server remembers and that were replaced since are found with the first probe, and what runs is
taken over where it is what the goal asks for; see [copies](control-protocol.md#copies). Approvals
from after the backup are gone, too.

A store written by a newer schema is refused rather than interpreted. That is a
build mismatch, not corruption; see [upgrading](upgrading.md).

### Node ledger corruption

Stop the node. Preserve the file. Without the ledger, retries may reach the
backend again; the implemented container actions are individually idempotent,
but this is not a general recovery guarantee. Inspect exact containerd state
before restoring or reconstructing ledger data.

### Dispatched event without completion

Query the node's stored result by replaying the same authorized work; an exact
repeat returns the recorded evidence. If the envelope has expired, observe
containerd state and let the server reissue rather than fabricating an envelope.
Never assume failure solely from a missing completion event.

### Nothing is being placed and no action is failing

Check `a4s status` first. It prints a `holding back:` line whenever a safeguard
is deliberately slowing or stopping the cluster, and prints nothing extra when
none is. The line reports schedulable nodes against total, targets in backoff,
and disruptions inside the governor's window.

These states stop work on purpose, so none of them logs an error:

- **Nodes out of contact.** A node with no session takes no new allocations
  until it reconnects. After five minutes it counts as failed: it is cordoned if
  it holds a workload, and its stateless replicas are replaced on other nodes.
- **Most nodes out of contact.** When no node is answering, or more than two are
  silent and they are at least 55 percent of the inventory, nothing is replaced.
  Check the control plane's own network before the nodes.
- **Nodes cordoned.** New allocations will not land there. `a4s cordon --node ID
  --undo` returns one to service. If no node is schedulable, nothing can be
  placed anywhere. An automatic cordon is lifted once the node is back and its
  replaced copies are gone. A cordon an operator placed stays until it is lifted.
- **Targets in backoff.** A target that failed repeatedly may not be recreated
  until its delay passes. The delay grows with consecutive failures and clears
  when the target is observed ready, so fix the cause rather than waiting it
  out. Removal is never blocked.
- **Actions that keep failing.** An action a node refused or did not answer is
  tried again after 15 seconds, then less and less often, up to every ten minutes.
  Submitting a changed goal tries at once.
- **Disruption pacing.** Cross-domain change is serialized and rate-limited.
  A rollout crossing failure domains advances no faster than the cooldown.

`a4s diagnose --goal ID` names whichever of these applies and suggests the next
step. Raise `MaxDisruptionsPerWindow` only if the observed rate is intended;
it is a governor, and a cluster that regularly exhausts it is changing faster
than it can observe the results.

### Planned node maintenance

Work that keeps a node out of contact for less than five minutes, such as
upgrading its daemon or a quick reboot, needs no cordon. For anything longer,
cordon the node, then let the remediation agent drain it:

```bash
a4s cordon --node base --reason "replacing a disk" \
  --server http://127.0.0.1:8443 --key-id ID --operator-key /path
```

The command reports what is still running and names anything holding durable
data separately. Stateless allocations are moved automatically, one at a time,
subject to the availability floor and the disruption budget. One that fits on no
other node stays where it is, and `a4s diagnose` says so. So does a job until it
has ended. A plan that is being carried out stops at its next step, also in the
middle of a pull. A stateful
allocation is not: destroying it requires a `destroy-stateful` approval, because
recreating it elsewhere is a data move rather than a reschedule. Uncordon with
`--undo` when the work is done.

Cordon is recorded in durable history against the operator who issued it and
survives restart, so a machine somebody is working on does not return to the
scheduler because the control plane bounced.

### Retiring a node

Cordon the node and wait until `a4s cordon` reports it drained. Then stop its
daemon, remove its key from the server's `--node-keys` directory and its entry
from the scenario file, and restart the server.

History still mentions the node, so the server keeps it in the world without
capacity and logs a warning naming it. Stateless work still assigned to it is
replaced elsewhere, as for any lost node. Work with durable data stays assigned,
which is why the node has to be drained first. Copies that were given up on stop
counting toward the cluster ceilings.

### Running a standby

A follower shortens the window in which nothing can be changed. It is not
consensus: there is one writer, there is no election, and promotion is a
decision a person or a supervisor makes.

```bash
a4s standby --event-log /var/lib/a4s/replica.db \
  --anchor /shared/a4s/primary.anchor \
  --file /etc/a4s/scenario.json \
  --server http://primary:8443 --key-id ID --operator-key /path \
  --public-key /etc/a4s/control-1.pub --public-key-id control-1
```

The primary signs the end of every batch of records together with the nonce of the request.
The follower stores nothing that is not signed by the key it was given.

Two parts of that command are easy to get wrong and both fail quietly:

- **The anchor must be the primary's**, on storage both machines can reach. It
  is the outside witness of the true head, and it is read by the follower and
  never written. A replica-local anchor witnesses whatever the replica last
  ingested, so it agrees with itself and a copy an hour behind would promote.
  The anchor's directory must already exist: a4s never creates it, because a
  missing directory is what an unmounted share or a mistyped path looks like,
  and an empty local anchor contradicts nothing. Promotion through the server
  package also refuses an anchor that holds no witnessed head.
- **`--file` must supply the same base world the primary was started with.** The
  log carries node inventory, capacity, and approvals granted outside recorded
  history nowhere. A follower without it promotes into a server missing exactly
  those facts.

The follower re-derives every hash against its own chain rather than copying the
primary's, so agreement means it computed the same history. A divergence is not
stored and not retried: the process exits, because the two logs were never the
same history and a warning every few seconds would bury the one failure that
needs a person. An unreachable primary, by contrast, is retried indefinitely;
that is the case a standby exists for.

### Promoting a standby

Stop the primary, and make sure it stays stopped. Stop the standby. Take control over,
and then start an ordinary server on the replica's log and the same anchor:

```bash
a4s takeover --event-log /var/lib/a4s/replica.db \
  --anchor /shared/a4s/primary.anchor --reason "primary lost"
a4s server --event-log /var/lib/a4s/replica.db \
  --anchor /shared/a4s/primary.anchor --file /etc/a4s/scenario.json ...
```

If the primary is lost and the replica lacks the end of its history, `takeover` refuses, and
`--accept-loss` goes on without that. It moves the anchor aside, which stands for what is lost,
and begins another one.

`takeover` starts a new [epoch](control-protocol.md#controller-epochs). Until it has
been run, a server refuses to start on a replica. Promotion is deliberately not a mode of `a4s standby`. Starting a server runs
the same recovery, chain verification, and anchor check as any other start, so
there is no promotion-only path that nothing else exercises. A replica that is
behind is refused there:

```text
event log failed its anchor check: event log is at sequence 5 but the
anchor witnessed 6: the log was truncated or replaced
```

Catch the replica up and retry. Never delete the anchor to get past this: it is
the only thing standing between a stale promotion and a cluster that has
silently forgotten what it was doing.

If the old primary was only cut off and is still running, it finds records in
the anchor that it did not write, and stops reconciling and recording:

```text
another server is writing to this anchor: it witnessed sequence 41, and this
server last witnessed 38; stop one of them
```

The nodes are the other safeguard, and need no shared storage. One that has served
the new server refuses the old one, and tells it so. The old one then stops acting
altogether, and `a4s_controller_superseded` is 1. Until one of the two has happened,
an old primary still acts on the nodes that only it can reach.

### Controller unavailable

Existing tasks continue and the node keeps its desired state true, bounded by
the crash-loop budget and backoff. It will not accept expired or new
unauthorized work. Restart the server; recovery is the normal startup path.

### Node unavailable

A node out of contact for five minutes is cordoned, and its stateless replicas
are started on other nodes that have room. No command is needed, whether the
node comes back or not. [ADR 0006](decisions/0006-replace-stateless-work-of-a-lost-node.md)
explains the rule.

The old copies may still be running, because silence does not show that they
stopped. `a4s status` counts them in an `abandoned:` line, and
`a4s_abandoned_copies` exposes the same number. When the node returns under the
same identity key:

1. A copy that was replaced is stopped and deleted once its replacement has been
   measured ready. One that was never replaced is counted again as it is.
2. The automatic cordon is lifted when no abandoned copy is left.

These cases need an operator:

- **Durable data.** A workload with a volume or a database engine is pinned to
  the node holding its data and is never relocated on a missing heartbeat,
  because a duplicate writer is worse than an outage. Bring the node back, or
  recover through volume backup and an explicit ownership handoff.
- **`node_loss: "wait"`.** The replica stays assigned until its node returns. Use
  it for work that must never run twice at once. Updates stop it first then.
- **A job.** Whether a copy on the lost node finished cannot be known, so it counts
  as a failed attempt, and a retry may start elsewhere while it still runs.
- **A public route.** It moves to the replacement's node only while a
  `public-route` approval is live. Approve it again and point DNS at the new node.
- **A withdrawn goal.** Its abandoned copies are not removed, and they keep the
  automatic cordon in place. Submit the goal again, or stop the containers on the
  node and lift the cordon.
- **A full cluster.** Without room elsewhere, or under a cluster ceiling that the
  old copies already fill, no replacement starts. The replica is counted again
  when its node returns.
- **A machine that is gone for good.** Its copies count toward the cluster ceilings
  until it is [retired](#retiring-a-node).
- **A node that cannot remove its copies.** It stays cordoned and the removal is
  tried less and less often. `a4s diagnose` shows what the node reported.

`a4s diagnose --goal ID` names the reason a replica is not being replaced.

## Read-only inspection

If `ctr` is installed and configured for the same containerd socket, inspect
only the dedicated namespace:

```bash
ctr --namespace a4s containers list
ctr --namespace a4s tasks list
```

Confirm:

- Exactly one container exists for the allocation ID.
- It has `a4s.io/managed=true`, the expected workload, and exact image labels.
- The task PID matches returned evidence.
- Allocation output appears only under the configured log directory.
- The ledger is mode `0600` and contains no secret value.

Do not use broad cleanup commands from this document. Resolve exact test
container, task, and snapshot identities and use the disposable host's normal
recovery or teardown process. Orphans are discovered and reported, but their
removal is an authorized action rather than a node decision.
