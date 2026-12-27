# Running apps

What to do with an app from its first goal to its last backup. [Getting started](getting-started.md) has the
first steps, and [examples](../examples) have whole goals. Everything about the host is in
[operations](operations.md).

## Submit a goal

```bash
sudo a4s submit shop.json --wait       # hand it over, and return when it is met
sudo a4s status                        # every goal, in one line each
sudo a4s status shop                   # one of them, with its conditions
sudo a4s diagnose shop                 # why it is not met
sudo a4s logs shop --follow            # what it prints, for the copies on this host
```

Which server is asked and as whom is in `/etc/a4s/client.json` on a host from the installer. On another
machine write `~/.config/a4s/client.json`, or give the flags `--server`, `--key-id` and `--operator-key`:

```json
{"server": "http://127.0.0.1:7480", "key_id": "ops", "operator_key": "/home/you/.config/a4s/ops"}
```

The operator API has no TLS of its own. Reach it over SSH (`ssh -L 7480:127.0.0.1:7480 host`) or a private network.

The server records the goal and keeps driving it across restarts. To change it, submit the new version
under the same id. A second goal for the same workload, volume, or route host is refused, and the
answer names the goal that has it. [Every field of a goal](goal-reference.md) has a page of its own.

There are two ways to end one:

```bash
sudo a4s remove shop --reason "nobody uses it"
sudo a4s withdraw shop --reason "moved to another cluster"
```

**`remove` stops the app:** its route goes first, then its copies. Its volumes stay, and a
copy that has one is stopped only with a `destroy-stateful` approval. `a4s diagnose` says what
it waits for. Submitting the goal again brings the app back.

**Many at once take a while.** a4s takes no more than twelve copies away in ten minutes, whoever asks for it, so
that a mistake or a loop does not end everything. What waits for that is `leaving` in `a4s status`.

**`withdraw` removes nothing.** The workloads keep running under their nodes'
supervision, but the server no longer replaces or updates them. While other
goals are being driven, a withdrawn workload that still answers keeps its
service name, and its network policy stays in force. Its route
stays as it was last published, so remove the route from the goal first if the
host should no longer be served. No further run of a job is started. Submitting
the goal again resumes it, and another goal may take the workload over. To remove one that was
withdrawn, submit it again first.

## Approve a step

Some steps need a person: making a route public, stopping an app with data, going back to an older version.
A goal that waits for one says so in `a4s diagnose`. Submit the change first and approve it then, because an
approval is for one version of a goal.

```bash
a4s approve --scopes                                           # what can be approved
sudo a4s approve --goal shop --scope public-route --reason "launch"
sudo a4s approve --goal shop --scope public-route --revoke     # withdraw it
```

It holds for an hour, or for `--lifetime`. With the server stopped, `--event-log` and the path of its log
write it there directly.

## Goals from a git repository

With `--git-remote` the server reads every goal document below `--git-path` and applies the
ones of each new commit. The repository describes what should run, so it also decides what
should not. **Deleting a goal's file stops the app:** its route goes first, then its copies,
and nothing else is touched. The volumes stay, and their data with them. A copy of a workload with a
volume is stopped only with a `destroy-stateful` approval, as in an update.

- The goal is driven until nothing is left of it. If a node with a copy is away, that is once
  it is back. `a4s diagnose` says what it waits for.
- To let an app run on without a4s, withdraw its goal first and delete the file then.
- `a4s remove` ends such an app at once. Delete the file as well: while it is there, the next
  commit brings the app back.
- Bringing the file back brings the app back, also while it is being taken away.
- Only goals that came from the repository end like this. One that an operator submitted as
  well, or changed since, is the repository's too.
- Nothing ends while a goal file in the commit cannot be read, since it could be the one that
  is missing. Nor does anything if the repository has no goal at all: that is taken for a wrong
  path or branch. Both show as `a4s_git_rejected_files`. To stop the last app, use `a4s remove`.
- Another `id` is another goal. The old one is taken away first and the new one starts when
  that is done, so the app is gone for a moment.
- Deleting the file of a job ends the run that is going on.
- **In production a goal does not end because its file is gone.** It goes on, and
  `a4s_goal_held{goal}` is 1, until an operator approves its end:
  `a4s approve --goal shop --scope remove-goal ...`. The file may also come back.
- **The repository only moves forward.** A commit that does not have the last applied one among
  its ancestors is refused as a whole, since a branch that was pushed over would bring back old
  goals. `a4s_git_history_refused` is 1 then. If it was meant,
  `a4s accept-commit --commit <whole id> --reason TEXT` lets that one commit in.

Check goals before they are merged, in the pipeline of their repository:

```bash
a4s check --goals goals/ --inventory inventory.json --against ../before/goals/
```

It judges them the way the server would, and all together: names, hosts and volumes that two
goals claim, room on the nodes, jobs that follow nothing, workloads with data that no job
protects. A workload whose data is itself a copy, such as a backup store, is named under
`--copies`, and `--workload-policy` takes the file that the server has. With `--against` it says what a change takes away: a goal that is gone, another `id`
for the same workload, a host that is no longer served, a volume that is dropped, init steps
that will run again. Such a change
fails the check unless `--allow-disruptive` is given.

Which image of a goal with `update` was accepted is in the event log and not in git.
`a4s releases` lists it, and `--release-manifest FILE` has the server keep it in a file.

## Updating a service

Submit the changed goal. A service with one copy keeps answering: the new version
starts beside it as `NAME-1`, takes the requests over once it is ready, and is
replaced by `NAME-0` in the new version. If the new version never becomes ready,
the old one keeps serving and the goal says so. Submit a corrected goal, or the
previous one to go back at once.

This needs room for a second copy on a node that may run it. Without that the copy
is stopped first and the service is away for a few seconds. So is one with
`node_loss: "wait"`, which is the setting for work that must never run twice at
once, such as a bot that polls for its messages.

## Updating a service that has a volume

Its copy has to be stopped, let go of the volume, and be deleted before the new
one starts. Deleting it needs a `destroy-stateful` approval for that goal. Until
there is one the old version keeps running, and `a4s diagnose` names the
approval that is missing:

```bash
a4s approve --goal shop --scope destroy-stateful --reason "update to 2.4"
```

The data stays on its volume and the new copy gets it back. The approval holds
for an hour, or for `--lifetime`, and only for the version of the goal that is
submitted now: submit the change first and approve it then. Add `--revoke` to end
it when the update is done.

A workload that is updated often can be allowed this for good. `replace_stateful` in the
server's [workload policy](control-protocol.md#grants-for-single-workloads) lets its copies be
replaced without an approval. Removing the goal still needs one.

## Updates from an image registry

A goal with [`update`](control-protocol.md#update-fields) follows its image by itself. The
server asks for a newer one every `--update-interval`, ten minutes unless set, through a node
that runs the app. So it uses the logins and certificates that the node pulls with, and the
server needs neither.

```json
"update": {"versions": "1"}
```

1. A new image is **on trial**. It is rolled out like any change, with a stand-in or a canary.
   A stand-in takes over only after it has served for a minute, or for half the trial if that
   is shorter. So an app with one copy that starts and soon ends is undone unnoticed.
2. It passes once the goal has been met for the whole `trial` without interruption, ten
   minutes unless set.
3. It fails if the rollout gets no further for that long, if copies keep coming and going, or
   if no copy at all has served for a minute after one had. Then the server **goes back** to
   the image from before by itself. One interruption is forgiven, and makes the trial longer.
4. A failed image is tried once more after 24 hours, in case the cause was the day and not the
   image. After that only another image is. To have it tried at once, change anything else in
   the goal's document.

An image is not tried at all if

- the registry has lost a part of it, or has none for the processor of the node that was asked;
- the app has one copy that serves and no node has room for a second one. By hand such an app
  is stopped first and is gone for a moment. By itself, a bad image would leave it gone for
  the whole trial.

The server logs that, and goes on asking. An app with one copy and `node_loss` set to `wait`
may never run twice, so it is always stopped first, also for an image that then fails.

Each step is in history with its reason:

```bash
a4s events --limit 200 | grep updater
```

The document in git keeps naming the image it was written with, and a commit does not take an
update back. Change the image in it, or the tag or versions it follows, and the document wins.
Taking `update` out of it returns to the image it names, so write the one that runs into it.

**An app that keeps data** follows its registry with `"with_data": true`, without a trial and
without a way back. The history says so: "for good because it may change the data". Have
its data copied before each new version, as in [postgres.json](../examples/postgres.json).

A trial shows only what readiness shows. An image that answers its check and does the rest
wrong passes. One that ends after it took over costs the requests of up to a minute, and of
the time that the image from before takes to start.

## Going back to the image from before

If an update of the image fails after it was rolled out, the kernel can go back to the last image that it saw
work. It asks first:

```bash
sudo a4s approve --goal shop --scope rollback --workload shop --reason "bad deploy"
```

The command reads both images from the server and prints them. An explicit `--to` has to match the one that is
known to work. The rollback holds while the approval does and the goal asks for the failed image. Submitting the
goal with the image from before ends it, and is the simpler way if you have it. Where images have to be signed, the
goal carries `workload.rollback_attestation` for that one.

## Serving a route

`--gateway-admin` names the admin API of a Caddy on the same host, as host and
port. a4s replaces that Caddy's whole configuration as soon as the node has a
route, so give it one that serves nothing else.

- `--gateway-upstreams` names a directory, best below `/run`, where the node keeps the
  addresses of the copies for Caddy to read. Caddy needs 2.8 or later and has to see
  that directory. If it cannot, it answers 502 and the goal says so. Replacing a copy
  then leaves Caddy's configuration alone. Without this option every replaced copy
  reloads Caddy, and a connection that arrives in those milliseconds can be closed
  without an answer. `install.sh` sets it.
- [Copies on other nodes](node-runtime.md#copies-on-other-nodes) are reached as well, if
  both nodes have `--dns`, and an `address` and a `gateway_port` in the inventory. A
  name in public DNS can then stay on one node, wherever the copies run.
- The workload is told who asks in `X-Real-IP` and `X-Forwarded-For`. Whatever a visitor
  writes there is replaced. **With a proxy such as Cloudflare in front, every request seems to
  come from that proxy**, until the node is told to believe it:
  `--gateway-trusted-proxies 173.245.48.0/20,...` with all of its
  [address ranges](https://www.cloudflare.com/ips/), and `--gateway-client-header
  CF-Connecting-IP`. The header counts only on connections from these ranges. Do not list a
  range that visitors can come from: they could claim any address.
- If the name in DNS leads to one node, say so with `"node"` in the goal's `route`. Without
  it a4s takes the first node by name that has a copy, and does not come back to a node
  that was lost.
- To move a public route, change `node` in the goal, approve `public-route` again, and
  then make the name lead to the new node. The old gateway serves the route until the new
  one answers, which it cannot before it has a certificate, and it gets that only once
  the name leads to it. Do not wait long with the name: Caddy asks for the certificate
  less and less often, every few minutes at first and only after hours later on. Whoever
  comes to the new node before that is refused. The old gateway goes on for ten more
  minutes after the new one answers, for those who still know the old address. Give the
  name a lifetime of five minutes or less in time.
- An update of the workload waits until such a move is over.
- Caddy is still reloaded when a route appears, disappears or changes its host, port,
  exposure, [`hsts`](control-protocol.md#https-only), [login](#a-password-in-front-of-a-site), `max_body_kb` or
  [blocked requests](control-protocol.md#blocked-requests), when it gets more copies than it ever had, when its last copy goes or its
  first one comes, and at every step of a canary.
- Published routes are kept in `--route-state`. A node or a Caddy that restarts
  has them back within about ten seconds, without the server.
- A tailnet route answers Tailscale's addresses and the node itself. Everybody
  else's connection is closed. Do not put a proxy in front of it: Caddy would see
  the proxy's address instead of the client's.
- Tailnet hosts get a certificate of Caddy's own authority, which clients have to
  be told to trust. `--tls-internal` does the same for public hosts and is for
  tests.
- Caddy gets public certificates and retries by itself, except when one was issued
  and could not be downloaded twice in a row. The node then makes it start over after
  5 minutes, an hour, 6 hours and from then on once a day, and logs that it did. Each
  time can use up two certificates, and Let's Encrypt issues five for the same name in
  a week. Starting over reloads Caddy, which ends open WebSocket connections.
- Another host in the goal, or no route at all, takes the old one out of the
  gateway.
- If the gateway answers with an error or not at all, the goal is unmet and
  `a4s diagnose` says what the request found.

## A password in front of a site

For a site that only operators use. The node with the gateway needs `--gateway-upstreams`,
and sops as in [giving a service its secrets](#giving-a-service-its-secrets).

1. Make a password that nobody can guess, and encrypt it for that node and the recovery key.
   sops opens an editor, so the password is in no command line:

   ```bash
   openssl rand -base64 24
   sops edit grafana-login.enc.yaml                 # password: "..."
   a4s secret --file grafana-login.enc.yaml    # prints sha256:...
   ```

2. Name it in the goal's `route` and submit the goal:

   ```json
   "login": {"user": "admin", "secret": "grafana-login", "version": "sha256:...", "key": "password"}
   ```

To change the password, encrypt the file again and put its new digest in the goal. The old one
stops working within seconds. Whoever is asked can be asked by a program too: `curl -u admin`.

[What the fields mean](control-protocol.md#a-login-in-front) is in the protocol. There is no
limit on how often somebody may guess, so do not choose a password that is a word.

## Who asked for what

The gateway writes a line of JSON for every request, where Caddy logs everything else. Under
systemd that is the journal:

```bash
journalctl -u a4s-caddy -o cat --since -1h | grep '"http.log.access' |
  jq -r '[.ts, .request.client_ip, .status, .request.method, .request.host + .request.uri] | @tsv'
```

- It has the visitor's address, the headers, the size and the time taken. Caddy masks
  `Authorization` and cookies. **The rest of the address is written as it was sent**, with
  whatever secret an app puts into its links.
- The requests with which the node checks its routes are left out, from Caddy 2.8 on.
- How long it is kept is for the journal to say, `SystemMaxUse=` in `journald.conf`. The
  journal also drops lines of a service that writes more than 10000 in 30 seconds, unless
  `LogRateLimitBurst=` of its unit says otherwise.
- `--gateway-access-log=false` turns it off.

**For a collector that reads files**, give the node `--gateway-access-log-file`, as
`install.sh` does with `/var/log/a4s/gateway/access.log`. The lines go there instead of
the journal. Caddy starts a new file every 20 MB and keeps five old ones. Only Caddy's user and
root can read them. The directory has to be there and belong to Caddy's user: Caddy refuses
every configuration with a file that it cannot open, and goes on with the one it has.

What the containers print is in `/var/log/a4s/allocations`. A collector such as VictoriaLogs'
`vlagent` can send both:

```bash
vlagent -remoteWrite.url=http://logs.example.net:9428/insert/native -tmpDataPath=/var/lib/vlagent \
  -fileCollector.glob=/var/log/a4s/gateway/access.log -fileCollector.glob='/var/log/a4s/allocations/*.log'
```

## Giving a service its secrets

Install [sops](https://github.com/getsops/sops/releases) 3.12 or later on every node, in the
`PATH` of its unit, and compare its checksum. On the machine where secrets are written, age
1.3 or later is needed as well.

1. Make one recovery key with `age-keygen -pq`, and keep it offline. It opens every file if
   the nodes are gone.
2. Note the public key of each node. The node writes it to its key file and says so in its log:

   ```bash
   sudo grep 'public key' /var/lib/a4s/age-key.txt
   ```

3. Put the recipients in `.sops.yaml`: the nodes that run the workload, and the recovery key.
   Then encrypt. The public keys are long, about 2000 characters each.

   ```yaml
   creation_rules:
     - path_regex: web\.enc\.yaml$
       age: age1pq1<edge-1>,age1pq1<edge-2>,age1pq1<recovery>
   ```

   ```bash
   sops edit web.enc.yaml                 # DB_PASSWORD: "..."
   a4s secret --file web.enc.yaml    # sends it and prints sha256:...
   ```

4. Name that digest in the goal's [`secrets`](control-protocol.md#secrets) and submit the goal.
   With `--git-remote`, put the `.enc.yaml` next to the goals instead and name it with
   [`"from": "web.enc.yaml"`](control-protocol.md#files-beside-a-goal): the server takes the file
   from there and finds the digest itself.

To change a value, encrypt the file again and put its new digest in the goal, which `from` does
by itself. The copies are
replaced one at a time. To take a node away, remove it from the recipients **and change the
values**: it could open the file until now.

## Running jobs

A goal with a `schedule` runs when it is due, in UTC. The
[protocol](control-protocol.md#scheduled-workloads) has the rules.

- `a4s plan` shows when the next run is due, and `a4s simulate` tries one at the
  scenario's `observed_at`.
- A failed run leaves the goal unmet until a later run succeeds. The server's log
  and `a4s diagnose` give the exit code. What the job wrote is in its log on the
  node, `<allocation>.log` in `--log-dir`. Later runs append to the same file.
- A drain waits for a running job, until its deadline at the longest.
- To run a job now, submit it under another goal and workload name with a `cron`
  that is due in the next minutes, and withdraw it afterwards.

## An init step that did not end well

A step with `rerun` set to `ask` that failed, or whose end nobody saw, blocks its goal. So does one
that used up its attempts. `a4s status --goal` names the attempt as `copy/step/attempt`:

```bash
a4s status --goal app
```

Find out what the step did, from its log (`COPY.STEP.log` in the node's log directory) and from the
data. Then say which it was:

```bash
a4s approve --goal app --scope resolve-init-step --subject al-abc/migrate/1 --decision succeeded \
  --reason "the migration had committed"
```

`succeeded` goes on with what comes after the step. `retry` lets it run once more. The decision
takes effect at once and cannot be withdrawn.

Changing something else in the goal does not get around the question. Changing the steps does,
because they are other steps then. The same is the way to have steps run again that are done, for
example after a volume was restored from before a migration: give one of them another variable.

## Backing up the data of an app

A backup is a job. It reads the app's volume while the app runs, and there is nothing to
approve. Any tool that comes as an image will do; this uses [restic](https://restic.net).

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

- **Copy a database with its own tool first.** Files that are being written make a backup
  that may not open. So this is two jobs. The first one, `shop-copy` at 01:30, has the image of the app
  or of the database, reads the app's volume and writes a finished copy into a volume of its
  own, `shop-copies`. The second one follows it with `after` and sends that away.
- **Name the copy after its run.** Both jobs have the same `A4S_JOB_GENERATION`. Let the first
  write its file under that name and the second ask for exactly that one, and it can never send
  the one from the day before. See
  [jobs that follow each other](control-protocol.md#jobs-that-follow-each-other).
- **PostgreSQL** and other servers are asked for a dump. The simplest way is their socket: give
  the server a second volume for it, mounted at `/run/postgresql`, and let the job share that
  one instead of the data. This needs no password, no name and no network, because the job
  runs on the same node. The official image works with `"user": "999:999"`.
- **SQLite** can be read like that with its backup API and `mode=ro`, as long as the app runs.
  In WAL mode it needs the two files next to the database, which a last clean exit removes. A
  read-only mount cannot make them again, so the copy of an app that is stopped fails.
- **Set `user` to the one the app runs as.** Nobody else can read its volume.
- **The store has to be on another machine.** A volume on the same node is not a backup.
- **Read it back in the same job**, as above. A backup that was never restored is a guess.
- **Watch it.** A failed run leaves the goal unmet. `a4s_backup_verified_timestamp_seconds`
  says how old the newest copy is that was restored and looked at, for each workload under
  `protects`. It is the one number to watch: it also covers a job that never starts, and a
  check that goes on succeeding with an old copy. See [monitoring](operations.md#monitoring).

Encrypt the store's password for the node that runs the job, and keep a copy of it
somewhere else. It is of no use if it is lost together with the machine.

## Restoring the data of an app

The app gives way to a job that writes into its volume, and comes back afterwards. All of it
happens under the app's own goal, so nobody else can get at the volume in between.

1. Write down the image and settings the app has now, or have them in git.
2. Submit the app's goal with the image and secrets of the backup, a command that restores,
   the same `user`, no route or port, and a `schedule` that is due in a few minutes and not again
   soon, like `"30 14 26 12 *"`:

   ```bash
   restic restore latest:/copies --target /data --delete
   ```

   `--delete` removes what is not in the backup, such as the other files of a SQLite database.
3. Approve stopping the app. Until then it runs on:

   ```bash
   a4s approve --goal shop --scope destroy-stateful --lifetime 15m --reason "restore"
   ```

4. The app stops, and the job runs when it is due. `a4s diagnose` says how it ended, and what
   it wrote is in its log on the node.
5. Submit the app's own goal again. That is another version of it, so a public route needs its
   `public-route` approval once more, given after this. Taking the job away needs none.

A database server that runs does not have to give way. Two jobs restore it: one gets the dump
from the backup into a volume of its own, and one shares that volume and the socket of the
server, and loads the dump. Nothing needs an approval then. If the data itself is broken, let the
server start on a new volume first, by giving its volume another name in the goal.

If goals come from git, both changes are commits to the app's file. A backup that is due in
the meantime fails or copies what is there at that moment. The ones from before stay.
