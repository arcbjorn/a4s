# Operate a4s

Monitor, back up and repair an a4s host, maintain its nodes, and run a standby server. See also
[Install a4s](install.md), [Upgrade a4s](upgrading.md) and [Recover the control plane](recovery.md).

```bash
sudo a4s status                                  # goals, and safeguards that delay changes
sudo a4s diagnose GOAL                           # why a goal is not met
sudo a4s events --since 1h                       # decisions and results
```

## Monitoring

`a4s server` and `a4s node` serve `GET /metrics` in the Prometheus text format, on `127.0.0.1:7481` and `127.0.0.1:7482`
after a default installation. To change the addresses, set `METRICS` and `NODE_METRICS` in the
[installer](install.md#settings), or `--metrics` on the programs.

This address requires no authentication and exposes the names and states of goals and nodes. Only loopback, private and
tailnet addresses are accepted. If the address does not exist yet, for example after a boot, a4s starts and retries.

Metrics that end in `_timestamp_seconds` are Unix times. Metrics that describe a state are 1 if it is true, and 0 if
not.

### Goals and replicas

| Metric | Description |
| --- | --- |
| `a4s_goal_met{goal}` | The goal was met at the last check. 0 for a suspended goal |
| `a4s_goal_waiting{goal}` | The goal is not met on purpose while its replicas serve: a canary is held, a route has moved, or a new image is on trial |
| `a4s_goal_held{goal}` | The goal file was deleted from Git, and the removal needs an approval |
| `a4s_goal_escalated{goal}` | Automatic repair is exhausted, and a replica still does not serve |
| `a4s_goal_image_current{goal}` | All replicas run the current version of the goal. Not for jobs |
| `a4s_route_verified{route}` | The route returns the expected response |
| `a4s_goals_checked_timestamp_seconds` | Last check of all goals. The metrics above are as old as this |
| `a4s_goals`, `a4s_goals_suspended`, `a4s_allocations`, `a4s_routes` | Number of goals, suspended goals, replicas and routes |
| `a4s_allocation_repair_restarts{allocation}` | Restarts of a replica that the server knows of |

### Nodes

| Metric | Description |
| --- | --- |
| `a4s_node_connected{node}` | The node is connected. One series for each node in the inventory |
| `a4s_node_info{node,version}` | Version of each connected node |
| `a4s_nodes`, `a4s_connected_nodes`, `a4s_nodes_schedulable`, `a4s_nodes_cordoned` | Number of nodes by state |
| `a4s_abandoned_copies` | Replaced replicas that may still run on lost nodes |
| `a4s_targets_backing_off`, `a4s_recent_disruptions` | Active [safeguards](#a-goal-is-not-met) |
| `a4s_gpu_copies{node,gpu}` | Replicas that use each [GPU](gpus.md) |

`a4s node` serves these metrics for its own host:

| Metric | Description |
| --- | --- |
| `a4s_allocation_memory_bytes{allocation}` | Memory of a replica without inactive file cache. For several containers, one series each, as `REPLICA.CONTAINER` |
| `a4s_allocation_memory_limit_bytes{allocation}` | Memory limit |
| `a4s_allocation_oom_kills{allocation}` | Processes that the kernel stopped because of this limit |
| `a4s_allocation_restarts{allocation}` | Automatic restarts by the node agent |
| `a4s_model_tokens_today{workload,model,kind}` | Tokens since midnight UTC. `kind` is `input`, `cached_input`, `cache_write` or `output`. `model` is `PROVIDER/MODEL` |
| `a4s_model_requests_today{workload,model}` | Completed requests |
| `a4s_model_cost_millis_today{workload,model}` | Cost in thousandths of a currency unit, for models with a `price` |
| `a4s_model_tokens_limit{workload}`, `a4s_model_cost_millis_limit{workload}` | Daily [budget](agents.md#set-a-budget) |
| `a4s_node_reboot_required` | The host needs a reboot (Debian and Ubuntu). a4s never reboots a host |
| `a4s_node_build_info{version}` | Version of the node agent |

### Jobs, backups, Git and images

| Metric | Description |
| --- | --- |
| `a4s_job_success_timestamp_seconds{goal}` | Last successful run. Absent until a run succeeds |
| `a4s_job_accepted_timestamp_seconds{goal}` | When the goal of the job was accepted |
| `a4s_job_generation_timestamp_seconds{goal}` | Scheduled time of the last successful run. For [dependent jobs](control-protocol.md#dependent-jobs), that of the first job |
| `a4s_backup_verified_timestamp_seconds{workload}` | Scheduled time of the newest backup that a job with `protects` verified. Absent until then |
| `a4s_backup_expected_timestamp_seconds{workload}` | When a job started to protect the workload |
| `a4s_controller_backup_timestamp_seconds{destination}` | Newest [archive](recovery.md) that a destination confirmed. 0 if none |
| `a4s_git_read_timestamp_seconds` | Last successful read of the repository |
| `a4s_git_rejected_files` | Rejected files in the applied commit |
| `a4s_git_commit_info{commit}` | Always 1, for the applied commit. A pipeline can wait for its commit here, then for `a4s_goal_met` |
| `a4s_git_history_refused` | The repository does not contain the last applied commit in its history |
| `a4s_image_checked_timestamp_seconds{goal}` | Last successful registry check for a goal with `update` |
| `a4s_image_update_undone{goal}` | The newest image failed, and the previous one runs |

### Server

| Metric | Description |
| --- | --- |
| `a4s_build_info{version}`, `a4s_environment{environment}` | Always 1 |
| `a4s_uptime_seconds`, `a4s_controller_memory_bytes` | Uptime and memory of the server |
| `a4s_world_revision`, `a4s_events` | Revision of the state, and number of events |
| `a4s_controller_epoch`, `a4s_controller_superseded` | Number of takeovers, and whether another server has taken over |
| `a4s_reconcile_oldest_pending_seconds` | Longest time that a goal has waited for a worker |
| `a4s_reconcile_running_seconds{goal}`, `a4s_reconcile_duration_milliseconds{goal}` | Duration of the current and of the last run |
| `a4s_reconcile_busy_workers{lane}` | Busy workers, with the lanes `repair` and `deployment` |
| `a4s_deciding_seconds` | How long one goal has blocked the decisions for all others |
| `a4s_reconciliations_total`, `a4s_reconciliations_paced_total`, `a4s_reconcile_failures_total` | Runs, delayed runs and failed runs |
| `a4s_operator_requests_total_accepted`, `_denied`, `_replayed` | Requests to the operator API |
| `a4s_update_checked_timestamp_seconds` | Last successful run of the [updater](upgrading.md#automatic-updates) |
| `a4s_update_pending`, `a4s_update_failed` | The wanted version does not run, or was rolled back |
| `a4s_update_available`, `a4s_update_security` | A newer release exists, or fixes a security issue |

### Recommended alerts

| Condition | Expression |
| --- | --- |
| The server is down | `up{job="a4s"} == 0` |
| A node is not connected | `a4s_node_connected == 0` |
| A goal was not met for 10 of the last 20 minutes | `sum_over_time((1 - a4s_goal_met - a4s_goal_waiting)[20m:1m]) > 10` |
| Goals are not checked | `time() - a4s_goals_checked_timestamp_seconds > 900` |
| The repository is not read | `time() - a4s_git_read_timestamp_seconds > 900` |
| Files in Git are rejected | `a4s_git_rejected_files > 0` |
| A new image failed | `a4s_image_update_undone == 1` |
| A registry does not answer | `time() - a4s_image_checked_timestamp_seconds > 86400` |
| A nightly backup is overdue | `time() - (a4s_job_success_timestamp_seconds{goal=~".*-backup"} or a4s_job_accepted_timestamp_seconds{goal=~".*-backup"}) > 129600` |

The third expression tolerates short interruptions during updates and still detects a workload that keeps failing. The
last one also covers a job that never succeeded. Adapt its name pattern and time to your jobs. Alerts for
[archives](recovery.md#set-up-archives) and [updates](upgrading.md#monitor-updates) are on their pages.

a4s cannot report that its own host is down. Check your public routes from another host as well.

## Read-only access

A reader key lets a dashboard or an agent see what runs and why something does not, without any right to change it.

```bash
a4s keygen --out dashboard                                             # dashboard, and dashboard.pub
sudo install -m 644 dashboard.pub /etc/a4s-server/readers/             # the file name is the name of the key
sudo systemctl restart a4s-server                                      # workloads go on running
```

The private key belongs to the program that reads. The server serves the view on the addresses of `--metrics` and
`--api`:

| Request | Answer |
| --- | --- |
| `GET /v1/view` | Version and environment, nodes, all goals with their state, replicas, images, limits and jobs, and the commits that changed them |
| `GET /v1/view/GOAL` | One goal, what stands in its way, and its last 100 events |

A reader key gets nothing else. The view leaves out the content of settings files, commands, environment variables and
the names of secrets. The reason for a failure is there, in the words of `a4s status`. Where a message quotes one of
these settings, or an address with a login, the view has `…` instead. `a4s status` shows the whole message.

Requests are signed like those of an operator. In Go, use the client:

```go
client := &operatorapi.Client{Address: "http://127.0.0.1:7481", KeyID: "dashboard", Key: key}
overview, err := client.Overview(ctx)
```

[infra-dashboard](https://github.com/archellir/infra-dashboard) is a web page made with it.

An installation from before v0.9.0 needs the directory, and `--reader-keys /etc/a4s-server/readers` in
`a4s-server.service`. The [installer](install.md) adds both.

## Logs

| Source | Location |
| --- | --- |
| a4s services | `journalctl -u a4s-server -u a4s-node -u a4s-containerd -u a4s-caddy` |
| Workloads on this host | `sudo a4s logs GOAL --follow`, or `/var/log/a4s/allocations/REPLICA.log` and `REPLICA.CONTAINER.log` |
| Requests to the gateway | `/var/log/a4s/gateway/access.log` |
| Decisions and results | `sudo a4s events --goal GOAL` |

The node agent rotates workload logs at 10 MiB (`--log-max-bytes`) and keeps 3 old files (`--log-keep`). A rotation can
lose a few lines. The files stay after a workload is removed.

## Data to back up

| Data | Path | Backup |
| --- | --- | --- |
| Event log and anchor: goals, decisions, approvals | `/var/lib/a4s-server` | [Archive](recovery.md) |
| Encrypted secret files | `/var/lib/a4s-server/secret-files` | Archive, or Git |
| Keys, inventory and settings | `/etc/a4s`, `/etc/a4s-server` | Archive |
| State of the node agent | `/var/lib/a4s/*.jsonl` | Archive |
| Volumes | `/var/lib/a4s/volumes` | [One job for each workload](apps.md#back-up-data) |

The event log is the only authoritative state of the server. containerd needs no backup. The age key of a node needs
none if all secret files are also encrypted for an offline key.

To back up only the event log while the server runs:

```bash
sudo a4s backup --event-log /var/lib/a4s-server/events.log --out /var/backups/a4s/events.log
sudo a4s backup --verify /var/backups/a4s/events.log
```

`--out` replaces an existing file. Keep the backup and its `.manifest.json` together. **Do not copy the live database
file.** Only one process can write to an event log. Keep it on a local file system, under one path without hard links,
and do not delete its `.lock` file.

### Restore the event log

```bash
sudo systemctl stop a4s-server
sudo a4s restore --from /var/backups/a4s/events.log --event-log /var/lib/a4s-server/events.log
sudo a4s takeover --event-log /var/lib/a4s-server/events.log --anchor /var/lib/a4s-server/anchor.jsonl \
  --accept-loss --reason "restored from backup"
sudo chown a4s:a4s /var/lib/a4s-server/events.log
sudo systemctl start a4s-server
```

`restore` verifies the backup first and keeps the current event log beside it. `takeover` replaces the anchor, which
refers to newer events. Goals and approvals from after the backup are lost, see
[After a restore](recovery.md#after-a-restore).

## Maintain a node

Work that takes less than five minutes, such as a reboot, needs no preparation. Before longer work, cordon the node:

```bash
sudo a4s cordon --node NODE_ID --reason "replace a disk"
sudo a4s cordon --node NODE_ID --undo                       # after the work
```

The command prints the replicas that still run there. Run it again until it reports that the node is drained.

- Stateless replicas move one at a time, within the availability and disruption limits. A replica that fits on no other
  node stays, and so does a job until it ends.
- Replicas with volumes stay, so a node with one does not become drained. To move such a workload, remove it, submit it
  for another node, and [restore its data](apps.md#restore-data) there.
- A cordon is recorded in the event log and survives restarts of the server.

To remove a node permanently, cordon it and wait until it is drained. Stop its node agent, delete its key from
`--node-keys` and its entry from the inventory, and restart the server. Until you do this, the replicas of a lost node
count toward the cluster limits.

## Run a standby

A standby follows the event log of the server on another host, so that you can replace a lost server faster. There is no
automatic failover: promotion is manual.

```bash
a4s standby --event-log /var/lib/a4s/replica.log --anchor /shared/a4s/anchor.jsonl \
  --file /etc/a4s/inventory.json --server http://primary:7480 --key-id ID --operator-key PATH \
  --public-key /etc/a4s/control-1.pub --public-key-id control-1
```

| Flag | Requirement |
| --- | --- |
| `--anchor` | The anchor file of the primary, on storage that both hosts can access. **A local file cannot detect an outdated replica.** The directory must exist. The standby only reads the file |
| `--file` | The same inventory as the primary. The event log does not contain it, and a standby without it is promoted without nodes |
| `--public-key` | The public signing key of the primary. The standby rejects events without its signature |
| `--server` | The operator API of the primary, with an operator key. It has no TLS, so use a private network or a tunnel |

The standby verifies every event and also copies the encrypted secret files. It polls every 5 seconds (`--interval`) and
retries while the primary is unreachable. If the event logs differ, it exits with an error.

## Promote a standby

1. Stop the primary, and make sure that it does not start again. Stop the standby.
2. Take over control:

   ```bash
   a4s takeover --event-log /var/lib/a4s/replica.log --anchor /shared/a4s/anchor.jsonl --reason "primary lost"
   ```

3. Start `a4s server` with this event log and anchor, and otherwise the flags, keys and inventory of the primary.
4. Set `--server` on each node to the new address, unless the address moved with the server.

A server does not start on a replica before `takeover`, which starts a new
[epoch](control-protocol.md#controller-epochs). If the replica is behind, `takeover` fails with
`event log is at sequence 5 but the anchor witnessed 6`. Let the standby catch up and retry. If the primary is lost, add
`--accept-loss` to continue without the missing events. **Do not delete the anchor to bypass this check.**

If the old primary still runs, it stops acting when it finds events of the new server in the shared anchor. It also
stops when a node that has connected to the new server rejects it, and sets `a4s_controller_superseded` to 1. Until
then, it can still act on nodes that only it can reach.

## Failure response

### A goal is not met

Run `sudo a4s diagnose GOAL`. It prints the cause and the next step. These safeguards delay changes on purpose and log
no error. `a4s status` shows active ones after `holding back:`. An action without a result in the event log has not
necessarily failed. The server proposes what is still missing, so do not repeat actions by hand.

| Cause | Effect | Action |
| --- | --- | --- |
| A node is not connected | No new replicas there. After five minutes, its stateless replicas are replaced | See [A node is unavailable](#a-node-is-unavailable) |
| No node is connected, or more than two and at least 55% are missing | Nothing is replaced | Check the network of the server first |
| A node is cordoned | No new replicas there | `a4s cordon --node NODE_ID --undo`. Automatic cordons end when the node is back and clean |
| A replica fails repeatedly | The next attempt waits 15 seconds, doubling up to 10 minutes | Fix the cause. The delay ends when the replica is ready |
| A node rejects an action or does not answer | Same delays | Fix the cause, or submit a changed goal to retry immediately |
| Too many disruptions | At most 12 in 10 minutes, and one failure domain at a time with 30 seconds between | Wait. The limits are not configurable |

### The server is unavailable

Workloads continue. Node agents restart failed containers, up to 5 times in 10 minutes, and accept no other changes.
Restart `a4s-server`. If its host is lost, [rebuild the control plane](recovery.md#rebuild-the-control-plane).

### A node is unavailable

After five minutes without contact, the server cordons the node and starts its stateless replicas on other nodes. The
old replicas may still run, and `a4s status` counts them after `abandoned:`. When the node returns, replaced replicas
are removed as soon as their replacements are ready. Replicas that were not replaced are used again. Then the cordon
ends. See [ADR 0006](decisions/0006-replace-stateless-work-of-a-lost-node.md).

Act in these cases:

| Case | Behavior and action |
| --- | --- |
| Workload with a volume or database engine | Not replaced, because two writers can corrupt data. Bring the node back, or restore a backup |
| `node_loss: "wait"` | Not replaced until the node returns |
| Job | The run counts as failed, and a retry can start while the old one still runs |
| Public route | Moves only with a valid `public-route` approval. Approve it and point DNS to the new node |
| Withdrawn goal | Its old replicas and the cordon stay. Submit the goal again, or stop the containers and lift the cordon |
| No capacity on other nodes, or a cluster limit is reached | Not replaced. Add capacity |
| The node does not return | [Remove it](#maintain-a-node) |

### The event log is damaged

1. Stop the server and copy `/var/lib/a4s-server` to another disk. **Do not edit the database:** any change breaks the
   hash chain.
2. Find the cause: storage failure, manual change or compromise.
3. [Restore the event log](#restore-the-event-log).

If the error names a newer schema version, the event log is not damaged. It was written by a newer version of a4s, see
[Roll back manually](upgrading.md#roll-back-manually).

### The ledger of a node is damaged

The node agent does not start. Keep a copy of `/var/lib/a4s/node-ledger.jsonl` and compare the containers of the node
with `a4s status` before you restore the file from an archive. Without the ledger, the node can repeat actions.
Container actions are safe to repeat, but there is no general guarantee.

## Inspect containers

These commands only read. The namespace `a4s` contains one container for each replica, or for each container of a group.

```bash
ctr="sudo /opt/a4s/bin/ctr --address /run/a4s-containerd/containerd.sock --namespace a4s"
$ctr containers list
$ctr tasks list
```

Do not delete containers, tasks or snapshots by hand. Submit or [remove](apps.md) the goal instead.
