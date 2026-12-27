# Manage workloads

Deploy, update, expose, schedule and back up workloads. For installation see [Install a4s](install.md), and for every
field of a goal the [goal reference](goal-reference.md).

## Submit a goal

```bash
sudo a4s submit shop.json --wait       # submit, and wait until the goal is met
sudo a4s status                        # all goals
sudo a4s status shop                   # one goal, with its conditions
sudo a4s diagnose shop                 # why the goal is not met
sudo a4s logs shop --follow            # container output on this host
```

To change a workload, submit the new version under the same `id`. a4s rejects a second goal for the same workload,
volume or route host.

On a host from the installer, the CLI reads its connection settings from `/etc/a4s/client.json`. Elsewhere, create
`~/.config/a4s/client.json` or use `--server`, `--key-id` and `--operator-key`:

```json
{"server": "http://127.0.0.1:7480", "key_id": "ops", "operator_key": "/home/you/.config/a4s/ops"}
```

The operator API has no TLS. Connect through SSH (`ssh -L 7480:127.0.0.1:7480 HOST`) or a private network.

## Remove a workload

| Command | Effect |
| --- | --- |
| `sudo a4s remove GOAL` | Removes the route, then the replicas. Volumes are kept. A workload with a volume requires a `destroy-stateful` approval |
| `sudo a4s withdraw GOAL` | Stops managing the workload and leaves it running. Its route and network policy stay as they are |

Submit the goal again to restore or resume it. a4s removes at most 12 replicas in 10 minutes. Goals that wait for this
limit show the state `leaving`.

## Deploy from Git

Set `--git-remote` and `--git-path` on the server. It then applies every goal in that directory on each new commit.

- Deleting a goal file removes the workload. In production this also requires approval:
  `a4s approve --goal GOAL --scope remove-goal`. Until then the metric `a4s_goal_held` is 1.
- Volumes are always kept.
- Changing the `id` of a goal removes the old workload and then creates the new one.
- If any goal file cannot be read, or the directory has no goals, nothing is removed. The metric
  `a4s_git_rejected_files` reports it.
- Rewritten history is rejected, and `a4s_git_history_refused` is 1. To accept one commit:
  `a4s accept-commit --commit ID --reason TEXT`.
- `a4s remove` takes effect immediately, but the next commit restores the workload while its file exists.

Validate goals in CI before you merge:

```bash
a4s check --goals goals/ --inventory inventory.json --against ../before/goals/
```

`a4s check` applies the rules of the server to all goals together: conflicting names, hosts and volumes, node capacity,
GPUs, and stateful workloads without a backup job. With `--against` it fails if a change removes a workload, route or
volume, unless you add `--allow-disruptive`.

## Approve a change

Some changes require a signed approval by an operator:

| Scope | Required to |
| --- | --- |
| `public-route` | Expose a workload to the internet |
| `destroy-stateful` | Stop or replace a workload that has a volume |
| `remove-goal` | Remove a workload whose file was deleted from Git |
| `rollback` | Run the last known-good image instead of the one in the goal |
| `resolve-init-step` | Decide about an init step with an unknown result |
| `move-volume`, `restore-volume` | Move a volume, or overwrite it from a snapshot |

```bash
sudo a4s approve --goal shop --scope public-route --reason "launch"
sudo a4s approve --goal shop --scope public-route --revoke
```

An approval applies to the current version of the goal and expires after one hour, or after `--lifetime`. Submit the
change first, then approve it. `a4s diagnose` names the missing approval.

## Run several replicas

`"replicas": 3` runs three interchangeable replicas. a4s stops at most one at a time, and distributes requests to the
ready ones.

### Give each replica its own volume

Databases that replicate themselves, such as PostgreSQL or MongoDB, need a volume and a name for each replica. Set
`each` for every volume, or use `--replicas` together with `--volume`:

```bash
a4s new db --image IMAGE --port 5432 --replicas 3 --volume db-data:/data --from db --to db:5432 > db.json
```

```json
"replicas": 3,
"volumes": [{"name": "db-data", "mount_path": "/data", "each": true}]
```

| Replica | Volume | Name, also from other nodes | Host name |
| --- | --- | --- | --- |
| 0 | `db-data` | `db-0.db.a4s.internal` | `db-0` |
| 1 | `db-data-1` | `db-1.db.a4s.internal` | `db-1` |
| 2 | `db-data-2` | `db-2.db.a4s.internal` | `db-2` |

- a4s runs the replicas. **Replication between them is up to the database**, which has to be configured for it. A tested
  example with PostgreSQL is in [`scripts/test-install.sh`](../scripts/test-install.sh), under `replicas`. It has no
  passwords and no automatic failover.
- `db.a4s.internal` leads to all ready replicas. The name of a replica leads to it as long as it runs, ready or not.
- Replicas go to different nodes while there is room. To require it, set `"placement": {"max_per_domain": 1}`.
- A workload with one replica keeps its volume when you add replicas. With fewer replicas, the volumes of the others
  remain and are used again later. Removing a replica requires [approval](#update-a-stateful-workload), like an update.
- A leftover volume with such a name that belonged to another workload is not used. The goal then waits and names it.
- A replica stays with the node that has its volume, also during a cordon. If the node fails, the other replicas
  continue.
- `"start_order": "by_replica"` starts a replica for the first time only when all replicas with a lower number are
  ready.
- From other nodes, only the first port of the first container can be reached.

### Run one replica on each node

For agents that collect logs or metrics, use `--every-node`, or in the goal:

```json
"replicas": 1,
"placement": {"every_node": true}
```

- Nodes that you add later get a replica automatically. `allowed_nodes` and `required_labels` limit the nodes.
- The goal is met when every node that answers runs its replica. A node that fails does not block updates on the others.
- A cordon does not stop the replica. An update on a cordoned node waits until the node is back in service.
- A node that cannot run the replica, for example because it has no room, is named in `a4s status`. The others get
  theirs. Updates wait until that node has a replica, or until you exclude it.

## Update a workload

Submit the changed goal. a4s starts the new version, waits until it is ready, switches traffic, and stops the old
version. If the new version does not become ready, the old one keeps serving.

This requires capacity for one additional replica. Without it, or with `node_loss: "wait"`, a single replica is stopped
first and the service is unavailable for a few seconds.

### Update a stateful workload

A workload with a volume is always stopped before the new version starts. This requires approval, although the data is
kept:

```bash
sudo a4s approve --goal shop --scope destroy-stateful --reason "update to 2.4"
```

To allow it permanently for one workload, set `replace_stateful` in the
[workload policy](control-protocol.md#workload-grants).

### Follow an image registry

With [`update`](control-protocol.md#update-fields), a4s checks the registry every 10 minutes (`--update-interval`) and
deploys new images automatically:

```json
"update": {"versions": "1"}
```

| Phase | Behavior |
| --- | --- |
| Trial | The new image is rolled out like any other update |
| Success | The goal was met for the whole `trial`, 10 minutes by default |
| Failure | The rollout does not progress, or no replica serves for one minute. a4s returns to the previous image and retries the failed one once, after 24 hours |

- An image is skipped if the registry lacks a part of it, or if a single-replica workload has no capacity for a second
  replica.
- The goal in Git keeps its original image. To override an update, change the image, tag or version range in the goal.
- For a workload with data, set `"with_data": true`. There is no trial and no rollback. Back up the data before each
  version, as in [postgres.json](../examples/postgres.json).
- A trial verifies readiness only. An image that passes its probe and misbehaves otherwise is accepted.

```bash
sudo a4s events --limit 200 | grep updater
```

### Roll back an image

Submit the previous version of the goal. If you do not have it, approve a rollback to the last image that a4s observed
as ready:

```bash
sudo a4s approve --goal shop --scope rollback --workload shop --reason "bad deploy"
```

The rollback applies while the approval is valid and the goal names the failed image. If signed images are required, the
goal must contain `workload.rollback_attestation`.

## Serve a route

A `route` publishes a workload over HTTPS through Caddy, which obtains and renews certificates.

| `exposure` | Reachable from | Certificate |
| --- | --- | --- |
| `public` | Anywhere. Requires a `public-route` approval | Let's Encrypt. The name must resolve to the node, with port 80 reachable |
| `tailnet` | Tailscale addresses and the node itself | Caddy's internal authority. Clients must trust it |

- The workload receives the client address in `X-Real-IP` and `X-Forwarded-For`. Values sent by clients are replaced.
- **Behind a proxy such as Cloudflare,** set `--gateway-trusted-proxies` to all [address
  ranges](https://www.cloudflare.com/ips/) of the proxy and `--gateway-client-header CF-Connecting-IP` on the node
  agent. Do not list ranges that clients can connect from.
- If DNS points to one node, set `route.node` to that node.
- If the gateway returns an error, the goal is not met and `a4s diagnose` shows the response.

See the control protocol for [logins](control-protocol.md#route-login), [blocked
requests](control-protocol.md#blocked-requests) and [HTTPS-only routes](control-protocol.md#https-only-routes), and the
[node runtime](node-runtime.md) for gateway options.

### Move a public route

1. Change `route.node` in the goal, submit it, and approve `public-route` again.
2. Change the DNS record to the new node. Use a TTL of 5 minutes or less.

The old gateway serves the route until 10 minutes after the new one responds. Change DNS promptly: the new gateway
cannot obtain a certificate before, and Caddy retries less often over time. Workload updates wait until the move is
complete.

### Protect a route with a login

Add HTTP basic authentication in front of a route:

1. Encrypt a generated password for the node of the route, with `sops` set up as in [Use secrets](#use-secrets):

   ```bash
   openssl rand -base64 24
   sops edit grafana-login.enc.yaml                 # password: "..."
   sudo a4s secret grafana-login.enc.yaml           # prints sha256:...
   ```

2. Reference it in the `route` of the goal and submit the goal:

   ```json
   "login": {"user": "admin", "secret": "grafana-login", "version": "sha256:...", "key": "password"}
   ```

Login attempts are not rate limited. Use a generated password.

### Read the access log

The gateway writes one JSON line per request to `/var/log/a4s/gateway/access.log`. Files rotate at 20 MB, and five are
kept. Caddy masks `Authorization` headers and cookies. URLs are logged unchanged, including any secrets in them.

```bash
sudo jq -r '[.ts, .request.client_ip, .status, .request.method, .request.host + .request.uri] | @tsv' \
  /var/log/a4s/gateway/access.log
```

A log collector can read this file and `/var/log/a4s/allocations/*.log`, the output of all containers.

## Use secrets

Secrets are files encrypted with [sops](https://github.com/getsops/sops) for the nodes that use them. The control plane
stores and forwards them, but cannot decrypt them.

On a single server, one command creates or changes a file. It asks for the value:

```bash
sudo a4s secret web.enc.yaml --set DB_PASSWORD
```

The file can be decrypted only on this server. For several nodes, or to be able to decrypt it after the loss of a
server, set up the recipients first:

1. Create a recovery key and keep it offline. It can decrypt all secrets if the nodes are lost:

   ```bash
   age-keygen -pq -o recovery.key
   ```

2. Read the public key of each node that runs the workload:

   ```bash
   sudo grep 'public key' /var/lib/a4s/age-key.txt
   ```

3. List the recipients in `.sops.yaml` and encrypt the file:

   ```yaml
   creation_rules:
     - path_regex: web\.enc\.yaml$
       age: age1pq1<edge-1>,age1pq1<edge-2>,age1pq1<recovery>
   ```

   ```bash
   a4s secret web.enc.yaml --set DB_PASSWORD      # or: sops edit web.enc.yaml
   ```

Store the file next to the goal and set [`"from": "web.enc.yaml"`](control-protocol.md#files-beside-a-goal) in the
[`secrets`](control-protocol.md#secrets) of the goal. This works with Git and with `a4s submit`, which uploads the file.

To rotate a value, encrypt the file again and submit the goal. Replicas are replaced one at a time. To revoke a node,
remove it from the recipients **and change the values**, because it could decrypt them before.

Requires sops 3.12 or later, which the installer includes, and age 1.3 or later for `-pq`.

## Run jobs

A goal with a `schedule` runs a container to completion:

| Field | Runs |
| --- | --- |
| `"cron": "0 6 * * *"` | On a schedule, in UTC |
| `"once": true` | One time, and again when the workload changes |
| `"after": "NAME"` | After each successful run of another job |

- A failed run leaves the goal not met until a later run succeeds. Set `retries` to retry within a run.
- `deadline` limits the duration. Runs do not overlap by default.
- `sudo a4s status` shows the time of the last successful run, and `sudo a4s logs GOAL` the output of all runs.
- To run a scheduled job immediately, submit it under another goal and workload name with `"once": true`.

See [scheduled workloads](control-protocol.md#scheduled-workloads) for the complete rules.

### Recover from a failed init step

A step with `"rerun": "ask"` that failed or was interrupted blocks its goal, and so does a step without remaining
attempts. `sudo a4s status GOAL` shows the attempt as `REPLICA/STEP/ATTEMPT`.

1. Determine what the step did, from its log and the data.
2. Record the result:

   ```bash
   sudo a4s approve --goal app --scope resolve-init-step --subject al-abc/migrate/1 --decision succeeded \
     --reason "the migration had committed"
   ```

`succeeded` continues after the step. `retry` runs it once more. The decision cannot be revoked. To run completed steps
again, change the steps, for example by adding a variable.

## Back up data

A backup is a job that reads the volume of a running workload. This example uses [restic](https://restic.net):

```json
{
  "name": "shop-backup",
  "image": "docker.io/restic/restic@sha256:<64 digits>",
  "replicas": 1,
  "resources": {"cpu_millis": 500, "memory_mb": 512},
  "user": "10001:10001",
  "command": ["sh", "-ec"],
  "args": ["restic backup --host shop /copies\nrestic restore latest:/copies --target /scratch/check --delete\ncmp /copies/shop.db /scratch/check/shop.db"],
  "env": [{"name": "RESTIC_CACHE_DIR", "value": "/scratch/.cache"}],
  "secrets": [{"name": "restic", "version": "sha256:<64 digits>", "env": ["RESTIC_REPOSITORY", "RESTIC_PASSWORD"]}],
  "volumes": [
    {"name": "shop-scratch", "mount_path": "/scratch"},
    {"name": "shop-copies", "mount_path": "/copies", "read_only": true, "shared": true}
  ],
  "schedule": {"after": "shop-copy", "deadline": "1h", "retries": 2, "protects": ["shop"]}
}
```

Requirements for a reliable backup:

- **Export databases first.** Do not copy files that are being written. Use a first job, `shop-copy`, that exports the
  database to its own volume, and a second job that uploads the export, connected with `after`.
- **Match the runs.** Both jobs receive the same `A4S_JOB_GENERATION`. Use it in the file name, so that the second job
  never uploads an old export. See [dependent jobs](control-protocol.md#dependent-jobs).
- **Run as the user of the workload.** Other users cannot read its volume.
- **Store backups on another host.**
- **Verify the restore in the job**, as in the example. List the workload in `protects`.
- **Alert on age.** `a4s_backup_verified_timestamp_seconds` is the time of the last verified backup. See
  [monitoring](operations.md#monitoring).
- **Keep the repository password in a second place**, outside the host.

| Database | Method |
| --- | --- |
| PostgreSQL | Share the volume with the server socket, mounted at `/run/postgresql`, and run `pg_dump`. This needs no password or network access. The official image uses `"user": "999:999"` |
| SQLite | Use the backup API with `mode=ro` while the workload runs. In WAL mode, a read-only copy of a stopped workload fails |

## Restore data

Restore by temporarily replacing the workload with a job that writes to its volume:

1. Save the current goal.
2. Submit the same goal with the backup image and secrets, the same `user`, no route or port, a `once` schedule, and a
   restore command:

   ```bash
   restic restore latest:/copies --target /data --delete
   ```

   `--delete` removes files that are not in the backup.
3. Approve the replacement. Until then the workload keeps running:

   ```bash
   sudo a4s approve --goal shop --scope destroy-stateful --lifetime 15m --reason "restore"
   ```

4. Wait until `sudo a4s status` reports a successful run. If it fails, check `sudo a4s logs shop`.
5. Submit the original goal. A public route requires a new `public-route` approval.

To restore a running database server, load the dump with a second job that shares the server socket. This requires no
approval.
