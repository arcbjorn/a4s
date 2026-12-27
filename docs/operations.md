# Operations

How to install, run, observe and repair a4s. It is alpha software: begin on a Linux host
or VM that you can lose, with data that you can lose, and read
[project status](project-status.md) before going further.

## Approving rollback

Use the failing image as the grant subject and the workload's recorded
known-good digest as the target. An explicit `--to` on `a4s approve` must
match that digest. Supply `workload.rollback_attestation` in the goal
when signed images are required. Reissue older grants that lack either
image. Replaying a grant needs the same base world as its original log.

## Current process model

One binary provides both daemons and the operator CLI:

- `a4s server` opens the durable event log, rebuilds the world projection from
  it, accepts enrolled node connections on `--listen`, and serves the
  authenticated operator API on `--api`.
- `a4s node` opens containerd and its durable state, connects to
  `--server`, and executes signed capabilities. With `--server` empty it reads
  signed envelopes from standard input instead, which is a harness for isolating
  the runtime adapter rather than the normal path.
- `simulate` runs a finite reconciliation in one process using memory state.

The node supervises its own desired state on `--supervise-interval`, so
workloads survive a control-plane outage. Service units for both daemons are in
`init/systemd/`; both handle SIGTERM and unwind rather than dying mid-action.

## Host prerequisites

Confirm before starting:

- Linux architecture matches the built binary.
- containerd 2.x and runc are installed and healthy.
- A snapshotter is configured and can unpack the target image.
- The test image is pinned by a real registry digest.
- The operator can access the containerd socket.
- The node ID is unique for the experiment.
- System time is synchronized closely enough for short-lived envelopes.
- No production workload uses the `a4s` containerd namespace.

- The CNI plugins `bridge` and `host-local` are in `/opt/cni/bin`, and
  `iptables` or `nft` is installed for the plugins' outbound NAT. Every workload
  with a port needs them.
- Nothing else on the host uses the allocation subnet, `10.42.0.0/24` by
  default. K3s uses exactly that range for its first node.

`nft` and Caddy are needed only for the features that use them; see the
[support matrix](support-matrix.md).

Recommended dedicated paths:

```text
/etc/a4s/                     trusted keys, keyset, and configuration
/var/lib/a4s/                 event log, ledgers, volumes, encrypted secrets, and the node's age key
/var/log/a4s/allocations/     allocation stdout and stderr
/usr/local/bin/a4s            binary
```

Directories should be owned by the dedicated service identity when that
identity exists. The node needs privileged containerd socket access, so isolate
the experiment at the host level.

## Build artifact

On a trusted build host at the project root:

```bash
go test -race ./...
./scripts/build-release.sh <version>
```

The release script produces stamped binaries for linux and darwin on amd64 and
arm64 with a `SHA256SUMS` file, and refuses to build from a modified working
tree. Signing the checksums is a manual step: the script prints the `gpg`
command rather than running it, because the signing key belongs to a person.

For an ad hoc build, cross-compile directly:

```bash
GOOS=linux GOARCH=amd64 CGO_ENABLED=0 \
  go build -trimpath -o build/a4s-linux-amd64 ./cmd/a4s
```

## Key setup

Three separate identities are involved. Do not reuse one for another.

```bash
# Controller signing keyset. The private key stays on the server.
a4s keys init --keyset /etc/a4s/keyset.json --key-id control-1 --out /etc/a4s/control-1

# Node identity. The node proves possession of this during enrollment.
a4s keygen --out /etc/a4s/node-edge-1

# Operator key. Authority for API requests originates here.
a4s keygen --out ~/.a4s/ops
```

Distribute the keyset (public parts) to every node, `node-edge-1.pub` to the
server's `--node-keys` directory, and `ops.pub` to its `--operator-keys`
directory. A node absent from `--node-keys` cannot enroll.

Rotate the controller key with `a4s keys rotate` and retire the old one only
after every node holds the new keyset; see [upgrading](upgrading.md).

## Start the server

Prepare a trusted local scenario for the disposable host with its actual
node ID, capacity, labels and an intended test goal. The scenario supplies
the base world and can submit its goal on startup. Review any approvals
in that world. Keep the same base available for restart and restore.
The sample server unit needs the same `--file` argument. A key directory
by itself leaves a fresh server with zero schedulable nodes.

```bash
/usr/local/bin/a4s server \
  --event-log /var/lib/a4s/events.log \
  --file /etc/a4s/scenario.json \
  --signing-key /etc/a4s/control-1 \
  --key-id control-1 \
  --listen 0.0.0.0:8443 \
  --node-keys /etc/a4s/nodes \
  --api 127.0.0.1:8080 \
  --operator-keys /etc/a4s/operators \
  --environment production \
  --image-signers /etc/a4s/image-signers \
  --require-attestation \
  --log-format json
```

`--environment` says what the control plane is for, and a server does not start without it.
`production` refuses what a goal leaves open: a goal has to state its network policy, a user other than
root, the nodes it may run on and the node of its route, and its image has to be
[signed](security.md#supply-chain-requirements). A policy may be empty, which lets nobody in
and nothing out. A grant with `root` in the
[workload policy](control-protocol.md#grants-for-single-workloads) lets a workload start as root, and
`--require-signed-images=false` lifts the last rule, which goals with `update` need. A goal
that was accepted before goes on as it runs, and gets no new copies until it says what is
missing. With `test` none of this applies.

Recovery is the normal startup path: the world projection is rebuilt from the
event log every time. Check what a build recovered without starting the
listeners:

```bash
a4s server --event-log /var/lib/a4s/events.log --file /etc/a4s/scenario.json --status
```

Nodes always connect through an encrypted channel. Only ones of a very old version
do not, and `--require-encryption=false` would let them. The operator API has no TLS
of its own, so bind it to localhost or a trusted interface and reach it over an
authenticated tunnel: request authenticity does not depend on the transport, but
confidentiality does, and so does the integrity of most of what the server sends back.
The history a standby gets is signed.

A replication response carries at most 500 records and 1 MiB of JSON. Poll
again after the last received sequence until the server returns no records.
A failed read or a single record exceeding the response budget returns HTTP
500. Investigate the primary or use a verified backup to reseed the follower
before promotion.

## Start the node

This example and the supplied unit omit `--gateway-admin` and `--dns`. Gateway and
DNS are disabled by default. Verify those capabilities separately on disposable
hosts. Install `nftables`: a workload with a network policy is not placed on a node
without `nft`, nor on one that runs `--nft-dry-run`. It filters containers only and
never the host. The host's own rules are left alone too, unless you say otherwise below.

```bash
/usr/local/bin/a4s node \
  --node-id edge-1 \
  --server control:8443 \
  --identity-key /etc/a4s/node-edge-1 \
  --keyset /etc/a4s/keyset.json \
  --containerd /run/containerd/containerd.sock \
  --namespace a4s \
  --ledger /var/lib/a4s/node-ledger.jsonl \
  --desired-state /var/lib/a4s/desired-state.jsonl \
  --log-dir /var/log/a4s/allocations \
  --cni-bin /opt/cni/bin \
  --subnet 10.42.0.0/24 \
  --log-format json
```

Two options are worth adding on most nodes. `--dns 10.42.0.1:53`, the bridge's
address, makes the node their name server. Service names work then, and services on
[other nodes](node-runtime.md#services-on-other-nodes) can be reached. For that, give each
node its tailnet `address` and a free `gateway_port` in the server's inventory. Where
the host has a firewall that denies by default, open that port to the tailnet only:

```bash
ufw allow in on tailscale0 to any port 7443 proto tcp
```

`--open-host-firewall` is the other one, for the same hosts. ufw refuses what passes the
host, and Docker drops it, so containers have no way out and, beside Docker or
Kubernetes, none to each other. With this option the node lets them through, and nobody
else. See [the host's firewall](node-runtime.md#the-hosts-firewall).

`--registry-logins` names
the login for each private registry; see
[private registries](node-runtime.md#private-registries):

```bash
printf '{"username":"%s","password":"%s"}' "$USER_NAME" "$TOKEN" > pull.json   # mode 0600
a4s seal --secret ghcr-pull --version v1 --node edge-1 \
  --node-key /etc/a4s/nodes/edge-1.pub --in pull.json --out /var/lib/a4s/secrets
rm pull.json
echo '{"ghcr.io":{"secret":"ghcr-pull","version":"v1"}}' > /etc/a4s/registries.json
```

The node performs a five-second containerd health check before accepting work.
It refuses to start on invalid configuration, an unreadable key, unavailable
containerd, or a corrupt ledger replay.

Once running, a rejected or failed action produces a per-message result rather
than terminating the node. In the stdin harness it still exits on an undecodable
frame, because a malformed frame desynchronizes the stream.

## Install beside something else

`scripts/install-beside.sh` puts server, node, containerd and Caddy on one Linux host
that already runs containers of its own, for example a K3s node. Use it to try a4s on a
machine you know. It is not a production layout: server and node share the host.

```bash
# The first a4s is checked with the checksums of the release page, or with
# gh attestation verify a4s --repo arcbjorn/a4s
curl -fLO https://github.com/arcbjorn/a4s/releases/latest/download/install-beside.sh
curl -fL -o a4s https://github.com/arcbjorn/a4s/releases/download/v0.3.0/a4s-0.3.0-linux-amd64
chmod +x a4s install-beside.sh

./a4s update fetch --into parts            # all parts of the newest release, checked
sudo ./install-beside.sh parts
sudo ./remove-beside.sh --yes              # takes all of it away, with its data
```

From then on it [updates itself](upgrading.md#a4s-updates-itself).

- a4s gets its own containerd, CNI plugins and networks (`SUBNET`, `SERVICE_SUBNET`). It
  refuses to start on a host that already uses those networks, paths or ports.
- a4s itself may use `MEMORY_MAX`, 400 MB by default, and is the first to be stopped when
  the host runs out. Workloads have the limits of their goals.
- It opens the host's firewall for its containers and for nothing else, with
  [`--open-host-firewall`](node-runtime.md#the-hosts-firewall). The bridge plugin adds one
  outbound NAT rule per container. Removal takes all of them away.
- Ports 80 and 443 have to be free on the host. A K3s load balancer takes its own IPv4
  address before the host sees it, so a gateway of a4s can have IPv6 on the same machine.
- **Do not take K3s away with its own `k3s-killall.sh` or uninstall script.** They delete every
  NAT rule whose name starts with `CNI-` and all of `/var/lib/cni`, which the bridge plugin uses
  for a4s as well: the apps lose the internet and their addresses are given out twice. Stop its
  service and containers, and remove only its own rules (`KUBE-`, `FLANNEL-`) and networks (`cbr0`).

To use `kubectl` and Helm with it, put a [Kubernetes API in front](kubernetes-api.md).

## Submit a goal

Submit additional goals through the operator API. The workload and node
constraints must match your trusted inventory.

```bash
a4s submit --file examples/web-service.json \
  --server http://127.0.0.1:8080 --key-id ops --operator-key ~/.a4s/ops

a4s status --server http://127.0.0.1:8080 --key-id ops --operator-key ~/.a4s/ops
a4s events --server http://127.0.0.1:8080 --key-id ops --operator-key ~/.a4s/ops --limit 20
```

Replace the example's all-zero digest with a real one first; it satisfies format
validation but identifies no registry object.

The server records the goal and keeps driving it across restarts. To change it,
submit the new version under the same id. A second goal for the same workload,
volume, or route host is refused and the answer names the goal that has it.

There are two ways to end one:

```bash
a4s remove --goal homepage-public --reason "nobody uses it" \
  --server http://127.0.0.1:8080 --key-id ops --operator-key ~/.a4s/ops
a4s withdraw --goal homepage-public --reason "moved to another cluster" \
  --server http://127.0.0.1:8080 --key-id ops --operator-key ~/.a4s/ops
```

**`remove` stops the app:** its route goes first, then its copies. Its volumes stay, and a
copy that has one is stopped only with a `destroy-stateful` approval. `a4s diagnose` says what
it waits for. Submitting the goal again brings the app back.

**`withdraw` removes nothing.** The workloads keep running under their nodes'
supervision, but the server no longer replaces or updates them. While other
goals are being driven, a withdrawn workload that still answers keeps its
service name, and its network policy stays in force. Its route
stays as it was last published, so remove the route from the goal first if the
host should no longer be served. No further run of a job is started. Submitting
the goal again resumes it, and another goal may take the workload over. To remove one that was
withdrawn, submit it again first.

### Goals from a git repository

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

### Giving a service its secrets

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
   a4s secret --file web.enc.yaml $API    # sends it and prints sha256:...
   ```

4. Name that digest in the goal's [`secrets`](control-protocol.md#secrets) and submit the goal.
   With `--git-remote`, put the `.enc.yaml` next to the goals instead and name it with
   [`"from": "web.enc.yaml"`](control-protocol.md#files-beside-a-goal): the server takes the file
   from there and finds the digest itself.

To change a value, encrypt the file again and put its new digest in the goal, which `from` does
by itself. The copies are
replaced one at a time. To take a node away, remove it from the recipients **and change the
values**: it could open the file until now.

### Updating a service

Submit the changed goal. A service with one copy keeps answering: the new version
starts beside it as `NAME-1`, takes the requests over once it is ready, and is
replaced by `NAME-0` in the new version. If the new version never becomes ready,
the old one keeps serving and the goal says so. Submit a corrected goal, or the
previous one to go back at once.

This needs room for a second copy on a node that may run it. Without that the copy
is stopped first and the service is away for a few seconds. So is one with
`node_loss: "wait"`, which is the setting for work that must never run twice at
once, such as a bot that polls for its messages.

### Updates from an image registry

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
a4s events $API --limit 200 | grep updater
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

### Updating a service that has a volume

Its copy has to be stopped, let go of the volume, and be deleted before the new
one starts. Deleting it needs a `destroy-stateful` approval for that goal. Until
there is one the old version keeps running, and `a4s diagnose` names the
approval that is missing:

```bash
a4s approve --goal shop --scope destroy-stateful --reason "update to 2.4" \
  --server http://127.0.0.1:8080 --key-id ops --operator-key ~/.a4s/ops
```

The data stays on its volume and the new copy gets it back. The approval holds
for an hour, or for `--lifetime`, and only for the version of the goal that is
submitted now: submit the change first and approve it then. Add `--revoke` to end
it when the update is done.

A workload that is updated often can be allowed this for good. `replace_stateful` in the
server's [workload policy](control-protocol.md#grants-for-single-workloads) lets its copies be
replaced without an approval. Removing the goal still needs one.

### An init step that did not end well

A step with `rerun` set to `ask` that failed, or whose end nobody saw, blocks its goal. So does one
that used up its attempts. `a4s status --goal` names the attempt as `copy/step/attempt`:

```bash
a4s status --goal app --server http://127.0.0.1:8080 --key-id ops --operator-key ~/.a4s/ops
```

Find out what the step did, from its log (`COPY.STEP.log` in the node's log directory) and from the
data. Then say which it was:

```bash
a4s approve --goal app --scope resolve-init-step --subject al-abc/migrate/1 --decision succeeded \
  --reason "the migration had committed" --server http://127.0.0.1:8080 --key-id ops --operator-key ~/.a4s/ops
```

`succeeded` goes on with what comes after the step. `retry` lets it run once more. The decision
takes effect at once and cannot be withdrawn.

Changing something else in the goal does not get around the question. Changing the steps does,
because they are other steps then. The same is the way to have steps run again that are done, for
example after a volume was restored from before a migration: give one of them another variable.

A goal given to `a4s server --file` is applied when the file's goal changes, not
at every start, so it does not undo a later submission or withdrawal. Goals from
a git source are applied on every new commit and at every start, and win over
other changes. So a goal that was withdrawn comes back with the next commit unless its
[file is gone](#goals-from-a-git-repository) by then.

Each event log has a single writer. A server, standby or offline command
opening an owned log for writing fails immediately. Keep its adjacent
`.lock` file in place, even after shutdown. The OS releases the lock on exit.
Use a local filesystem with advisory locking and a single canonical path for
each log. Avoid hard links and stop readers as well as writers before restore.
History, planning, diagnosis and backup can read a live log.

Approve a gated decision through the running server. Use `a4s approve --scopes`
to list scopes, and add `--revoke` to withdraw a grant.

```bash
a4s approve --server http://127.0.0.1:8080 --goal homepage-public \
  --scope public-route --operator you --key ~/.a4s/ops.key --key-id ops \
  --lifetime 1h --reason "smoke test"
```

With the server stopped, replace `--server` with `--event-log` and the path of
its log to write the grant there directly.

### Serving a route

`--gateway-admin` names the admin API of a Caddy on the same host, as host and
port. a4s replaces that Caddy's whole configuration as soon as the node has a
route, so give it one that serves nothing else.

- `--gateway-upstreams` names a directory, best below `/run`, where the node keeps the
  addresses of the copies for Caddy to read. Caddy needs 2.8 or later and has to see
  that directory. If it cannot, it answers 502 and the goal says so. Replacing a copy
  then leaves Caddy's configuration alone. Without this option every replaced copy
  reloads Caddy, and a connection that arrives in those milliseconds can be closed
  without an answer. `scripts/install-beside.sh` sets it.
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

### Who asked for what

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
`install-beside.sh` does with `/var/log/a4s/gateway/access.log`. The lines go there instead of
the journal. Caddy starts a new file every 20 MB and keeps five old ones. Only Caddy's user and
root can read them. The directory has to be there and belong to Caddy's user: Caddy refuses
every configuration with a file that it cannot open, and goes on with the one it has.

What the containers print is in `/var/log/a4s/allocations`. A collector such as VictoriaLogs'
`vlagent` can send both:

```bash
vlagent -remoteWrite.url=http://logs.example.net:9428/insert/native -tmpDataPath=/var/lib/vlagent \
  -fileCollector.glob=/var/log/a4s/gateway/access.log -fileCollector.glob='/var/log/a4s/allocations/*.log'
```

### A password in front of a site

For a site that only operators use. The node with the gateway needs `--gateway-upstreams`,
and sops as in [giving a service its secrets](#giving-a-service-its-secrets).

1. Make a password that nobody can guess, and encrypt it for that node and the recovery key.
   sops opens an editor, so the password is in no command line:

   ```bash
   openssl rand -base64 24
   sops edit grafana-login.enc.yaml                 # password: "..."
   a4s secret --file grafana-login.enc.yaml $API    # prints sha256:...
   ```

2. Name it in the goal's `route` and submit the goal:

   ```json
   "login": {"user": "admin", "secret": "grafana-login", "version": "sha256:...", "key": "password"}
   ```

To change the password, encrypt the file again and put its new digest in the goal. The old one
stops working within seconds. Whoever is asked can be asked by a program too: `curl -u admin`.

[What the fields mean](control-protocol.md#a-login-in-front) is in the protocol. There is no
limit on how often somebody may guess, so do not choose a password that is a word.

### Running jobs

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

### Backing up the data of an app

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
  check that goes on succeeding with an old copy. See [monitoring](#monitoring).

Encrypt the store's password for the node that runs the job, and keep a copy of it
somewhere else. It is of no use if it is lost together with the machine.

### Restoring the data of an app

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
   a4s approve --goal shop --scope destroy-stateful --lifetime 15m --reason "restore" \
     --server http://127.0.0.1:8080 --key-id ops --operator-key ~/.a4s/ops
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

## Smoke-test sequence

Expected evidence for one stateless replica reaching a published route:

```text
image.present
allocation.created
network.attached
allocation.running
allocation.ready
zone.published
route.published
route.reachable
```

`allocation.running` means the OCI task started; `allocation.ready` is a
separate measurement from a process, TCP, or HTTP probe and carries an expiry.
Do not treat running as ready.

Trace how any of it happened, or why it did not:

```bash
a4s explain --event-log /var/lib/a4s/events.log --target homepage-0
a4s diagnose --event-log /var/lib/a4s/events.log --goal homepage-public
a4s plan --file examples/web-service.json --event-log /var/lib/a4s/events.log
```

`plan` reuses the kernel's own simulation, so a dry run cannot drift from what
execution would do.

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

## Monitoring

`a4s server --metrics 100.64.0.7:7481` answers `GET /metrics` in the Prometheus text format,
which VictoriaMetrics and Prometheus read. Without the option nothing is served there.

A scraper cannot sign requests, so this address asks for no signature. It names your goals and
nodes and says how they are, and it changes nothing. The server refuses an address that is not
a loopback, private or tailnet one. If the host does not have the address yet, as right after a
boot, the server starts without it and keeps trying. `scripts/install-beside.sh` takes the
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

## Restart and replay test

A kill, a restart and a reboot must each bring the workload back with the same
address, the same volume and all of its files. Stop the server first: none of
this may depend on it.

1. Kill the workload's process on the host with `kill -9`. The node starts it
   again within one `--supervise-interval`.
2. Restart containerd, then the node. The task keeps its PID through both.
3. Reboot. The first supervision pass starts every allocation that should run.
   Enable `a4s-node.service` before.

Then, with the server running again:

1. Preserve the ledger and desired-state file.
2. Restart only `a4s node`.
3. Confirm the server's redispatched actions do not create a second container
   or task, and that orphan discovery reports anything left behind.
4. Submit a different envelope reusing a committed idempotency key and confirm
   rejection.
5. Restart the server and confirm the projection rebuilds from the event log at
   the same revision without redoing work.

Deduplication keys on a digest of the authorized work rather than the whole
envelope, so a legitimate retry returns the stored result while a key reused for
different work is refused. Expired envelopes are rejected before ledger lookup,
so an exact replay after expiry fails rather than returning historical evidence;
the server reissues instead.

Kill a container out from under the node with the server stopped, and confirm
the supervisor restarts it within the crash-loop budget.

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

## Productionization sequence

Remaining before running production traffic:

1. Turn on the confinement that is off by default: `--run-as`, `--apparmor`,
   `--read-only-root`, and `--user-namespace`. Each can break an image not
   written for it, so adopt them per workload rather than fleet-wide.
2. Give the gateway a way to verify snapshot provenance independently.
3. Rotate secrets without replacing the allocation.
4. Run sustained-failure and penetration testing beyond the verified round trip.

See the [security model](security.md) for what each of these leaves open.

## Service units

`init/systemd/a4s-server.service` runs the control plane as an unprivileged
`a4s` user with `ProtectSystem=strict`, an empty capability set, and a
`@system-service` syscall filter. It needs only its state directory and its keys.

`init/systemd/a4s-node.service` cannot be unprivileged: it drives containerd,
creates network namespaces, and installs nftables rules in them. Its
`CapabilityBoundingSet` names exactly the capabilities that work needs and drops
the rest, which is the meaningful confinement available to a process that must be
able to do those things.

Do not harden the node unit with `PrivateTmp`, `ProtectHome`, `ProtectSystem` or
any other setting that gives it a mount namespace of its own. The network
namespaces it creates are mounts, and containerd would not see them.

Both units keep their state in `/var/lib/a4s`, the server as `a4s` and the node
as root, and systemd gives the directory to whichever starts last. On a host that
runs both, give the server another `StateDirectory` and matching paths.

Both stop with SIGTERM and are given 30 seconds to unwind. Stopping either is not
an outage: containers keep running, though with `--dns` they cannot look up names while the
node is stopped. The node holds no workload process as a child.
