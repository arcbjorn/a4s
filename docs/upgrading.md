# Upgrading and rolling back

How a host gets a new version, by itself or by hand, and how it goes back if that goes wrong.

## a4s updates itself

A release holds everything a host runs: a4s, containerd, runc, the CNI plugins, Caddy and
sops, as one tested set with one signature. On a host from the [installer](install.md):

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

The same steps for one binary that you built yourself. What follows is the same by hand, and what a control
plane on more than one host needs. The [changelog](../CHANGELOG.md) says what is special about a version.

## Before upgrading

Save the base inventory, goal documents, keys and external anchor separately.
A backup preserves event history, including submitted goals and recorded
approvals. Keep the same base world for replay.

Take a verified backup while the server is running.

```bash
a4s backup --event-log /var/lib/a4s-server/events.log --out /backups/events-$(date -u +%Y%m%dT%H%M%SZ).log
a4s backup --verify /backups/events-<stamp>.log
```

The verify step is not optional. It re-derives the hash chain and checks the
recorded head, which is what distinguishes a recovery point from a file that
happens to exist.

Record what is running, so a later comparison is possible:

```bash
sudo a4s status > before.txt
a4s version --json
```

## Order of operations

Check action compatibility before a rolling upgrade. A new server can
issue actions an older node cannot execute.

1. Stop the server. Nodes continue supervising their local desired state.
2. Replace the server binary and verify recovery with the same base scenario
   while the daemon is stopped. Compare the recovered revision with the
   recorded revision and account for any intervening events.

   ```bash
   a4s server --event-log /var/lib/a4s-server/events.log --file /etc/a4s-server/inventory.json --environment production --status
   ```

3. Start the server. `--status` in the previous step lists how many goals it
   recovered and names any it suspended. Nodes reconnect within about
   30 seconds.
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

## Rolling back a4s itself

If a new a4s build misbehaves:

1. Stop the server.
2. Restore the binary you were running before.
3. If the log has since been written by a newer schema, the older build refuses
   it rather than misreading it. Restore the backup you took:

```bash
a4s restore --from /backups/events-<stamp>.log --event-log /var/lib/a4s-server/events.log
```

Use the older build for this. A node that has served a later [epoch](control-protocol.md#controller-epochs)
refuses an older server. Roll the nodes back too, and move their `--controller-state` file away.

`restore` verifies the archive before touching the destination and preserves
any existing log alongside the restored one, so a bad restore does not destroy
the history it was meant to recover.

Nodes can be rolled back the same way: replace the binary and restart. A node
holds no authoritative state beyond its idempotency ledger and desired-state
cache, both of which are safe to replay against.

## After upgrading

```bash
sudo a4s status
sudo a4s events --limit 20
```

Compare the recovered revision, allocation count, and route count against what
you recorded. A lower allocation count after an upgrade means workloads were
lost, not that the upgrade succeeded quietly.
