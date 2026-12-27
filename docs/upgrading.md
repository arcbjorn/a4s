# Upgrade a4s

Update a host to a new release, automatically or by hand, and return to the previous version if necessary. The
[changelog](../CHANGELOG.md) lists changes that need action.

## Automatic updates

A release contains a4s, containerd, runc, the CNI plugins, Caddy and sops as one tested and signed set. The updater
replaces the parts that differ, checks the result, and rolls back if something that worked before no longer works.

**Prerequisite:** the server must serve metrics, because the updater compares them before and after the update. The
installer enables them since v0.5.0. On a host installed with an earlier version and without `METRICS`, run the
[installer](install.md#settings) again instead of `a4s update apply`.

```bash
a4s update check                 # running, wanted and newest version
sudo a4s update plan             # parts and services that would change; changes nothing
sudo a4s update apply v0.5.0     # update; without a version, to the newest release
sudo a4s update rollback         # return to the previous version and its event log
```

### Set the version in Git

To update hosts without a command, start the server with `--git-release FILE`. `FILE` is a path in the repository of
[`--git-remote`](apps.md#deploy-from-git), outside the goals directory. It names one version, as in
`{"version": "v0.5.0"}`, or follows a channel:

```json
{
  "channel": "stable",
  "window": {"days": ["tue", "wed"], "start": "02:00", "end": "04:00"},
  "after": {"metrics": "http://100.64.0.7:7481/metrics", "for": "2h"}
}
```

| Field | Description | Default |
| --- | --- | --- |
| `version` | Exactly this release. Cannot be combined with `channel` | |
| `channel` | `stable`: the newest release that is not a preview | |
| `window` | Period in UTC in which an update may start. `days` (`mon` to `sun`) is optional. A window that crosses midnight belongs to its first day | Any time |
| `after` | Update only after another host has run the version successfully for the time in `for`, at most 720h | No condition |
| `attempt` | Number. Increase it to retry a version that was rolled back | `0` |

The host in `after` must run the same version, report no failed update, and meet all its goals. The time restarts if one
of these conditions fails. No update starts while that host does not answer.

The server writes the content of the file to `/var/lib/a4s-server/wanted-release.json`. `a4s-update.path` then starts
`a4s-update.service`, and `a4s-update.timer` starts it every 15 minutes. Without `--git-release`, the service only
checks once a day for a newer release. `sudo systemctl disable --now a4s-update.timer a4s-update.path` stops that as
well.

The server cannot install programs. The updater accepts only later releases, signed with a key that is built into the
running version. Access to the server or repository therefore allows choosing a release, but not adding a program.

## How an update works

1. **Check.** The updater verifies the signature of the release and the [version rules](#version-compatibility). It
   downloads the changed parts and verifies their checksums. The disk needs 200 MB plus four times the size of these
   parts.
2. **Test.** The new version reads a copy of the event log with the options and user of this host. If that fails, the
   update stops and nothing has changed.
3. **Save.** It stops the server, and saves the event log and all files that it replaces.
4. **Replace.** It restarts the server, then the node agent. It restarts containerd and Caddy only if they changed.
   Parts that a4s does not have on this host are skipped.
5. **Verify.** Everything that worked before must work again within 90 seconds (`--patience`):
   - The services run, and the server reports the new version.
   - The same nodes are connected, the same goals are met, and the same routes respond.
   - Caddy has the configuration of the same host names.
6. **Roll back** if step 5 fails: the updater restores the files and the event log, and verifies the old version in the
   same way. **Goals, approvals and decisions since step 3 are lost.** If the old version fails as well, the updater
   reports it. The saved files stay in `/var/lib/a4s-update/back`.

Containers keep running, and use a new runc from their next start. If Caddy changes, new connections fail for about 0.1
seconds. The updater does not change systemd units. The changelog says when a version needs a new flag.

- **After a rollback,** the version is not installed again automatically. A later version, a higher `attempt` or
  `a4s update apply` ends that. The same applies after `a4s update rollback`.
- **After an interruption,** such as a power failure, the next run restores the old version. The run after that tries
  again once.
- The three most recent rollback points are kept.

## Version compatibility

| Component | Rule |
| --- | --- |
| Next version | The same or the next minor version, and never an older one. The signed release can name another minimum version |
| Server and node | Upgrade the server first. A node can be one minor version behind the server, and never ahead |
| [Standby](operations.md#run-a-standby) | Upgrade it by hand, before the server |
| Node on a host without a server | `a4s update` does not support it. [Upgrade it by hand](#upgrade-manually) |

## Monitor updates

With `--update-status /var/lib/a4s-update/status.json`, which the installer sets, the server exports the
[update metrics](operations.md#monitoring). Recommended alerts:

| Condition | Expression |
| --- | --- |
| An update was rolled back | `a4s_update_failed == 1` |
| A wanted version does not run, for several days | `a4s_update_pending == 1` |
| A newer release fixes a security issue | `a4s_update_security == 1` |
| The updater does not run | `time() - a4s_update_checked_timestamp_seconds > 86400` |

`a4s update check` prints the reason for a pending version after `waits`.

## Upgrade manually

For a build that is not a release, on a host with server and node, use the script from the repository. It runs the same
steps for the `a4s` binary only, and rolls back if a goal that was met is no longer met. Without `--metrics`, it only
checks the services and the node connection.

```bash
sudo ./scripts/upgrade.sh --check ./a4s     # test the build with a copy of the event log
sudo ./scripts/upgrade.sh ./a4s
```

For other hosts, upgrade one component at a time:

1. Back up the event log. Keep the archive and its `.manifest.json` together, with copies of the inventory and keys:

   ```bash
   sudo a4s backup --event-log /var/lib/a4s-server/events.log --out /var/backups/a4s/events.log
   sudo a4s backup --verify /var/backups/a4s/events.log
   sudo a4s status > before.txt
   ```

2. Stop the server, replace its binary, and check that the new version reads the event log and suspends no goal. Add
   `--workload-policy` if the server uses it.

   ```bash
   sudo systemctl stop a4s-server
   sudo install -m 755 a4s /opt/a4s/bin/a4s
   sudo -u a4s a4s server --event-log /var/lib/a4s-server/events.log \
     --file /etc/a4s-server/inventory.json --environment production --status
   ```

3. Start the server. Nodes reconnect within about 30 seconds.
4. On each node, replace the binary and restart `a4s-node`. Complete this within five minutes, or the server
   [replaces its stateless replicas](operations.md#a-node-is-unavailable).
5. Compare `sudo a4s status` with `before.txt`. Fewer replicas or routes mean that the upgrade lost workloads.

## Rotate the server signing key

Nodes read the keyset only when they start, so restart them after each change.

1. Create the new key. Nodes with the new keyset accept both keys.

   ```bash
   sudo a4s keys rotate --keyset /etc/a4s/keyset.json --key-id control-2 --out /etc/a4s-server/control-2
   sudo chown a4s:a4s /etc/a4s-server/control-2 /etc/a4s-server/control-2.pub
   ```

2. Copy the keyset to every node and restart `a4s-node` there.
3. Set `--signing-key` and `--key-id` in `a4s-server.service`, and `signing_key` and `key_id` in
   `/etc/a4s/recovery.json`. Restart the server. Store `control-2.pub` with the recovery key.
4. Run `sudo a4s keys retire --keyset /etc/a4s/keyset.json --key-id control-1` and repeat step 2.

**Do not retire a key before every node has the new keyset.** Nodes without it reject the server. The installer always
sets `control-1`, so repeat step 3 after you run it. `a4s keys list --keyset /etc/a4s/keyset.json` prints the state of
all keys.

## Roll back manually

An older version rejects an event log that a newer version has upgraded. Restore the backup from before the upgrade:

1. Stop the server and the node agent: `sudo systemctl stop a4s-server a4s-node`.
2. Install the previous binary: `sudo install -m 755 a4s-previous /opt/a4s/bin/a4s`.
3. [Restore the event log](operations.md#restore-the-event-log) with that binary. Everything recorded since the backup
   is lost.
4. Start `a4s-node`. On other nodes, replace the binary and restart `a4s-node`.

If a node rejects the server because of a later [epoch](control-protocol.md#controller-epochs), stop the server, run
`a4s takeover` again, and start it.
