# Recover the control plane

Create encrypted archives of the control plane, store them on another host, and rebuild a lost server from one. Archives
do not contain volumes: [back up the data](apps.md#back-up-data) of each workload separately.

CI tests this procedure on new machines. Test it yourself before you rely on it.

## Archive contents

| Content | Details |
| --- | --- |
| Event log and its anchor | Copied while the server runs, and verified |
| Files and directories in `include` | Keys, inventory, settings, systemd units, encrypted secrets, certificates of the gateway, and the state of the node agent. Owners and permissions are kept |
| Programs in `binaries` | The `a4s` binary, stored once per version as `release-DIGEST.gz` beside the archives |

An archive is encrypted for the recovery key and signed with the server signing key. Neither the server nor the storage
host can read it. A single file, including the event log, can have at most 256 MiB. If one is larger, no archive is
created.

## Set up archives

1. On a computer that is neither the server nor the storage host, create a recovery key with
   `age-keygen -o a4s-recovery.key`, which prints the public key. Keep the file offline, with a second copy. **Without
   it, no archive can be opened.**
2. On the server, run the installer with the public key, and create the first archive:

   ```bash
   curl -fsSL https://github.com/arcbjorn/a4s/releases/latest/download/install.sh | sudo RECOVERY_KEY=age1... bash
   sudo systemctl start a4s-recovery
   ```

   The installer writes `/etc/a4s/recovery.json` once and enables a daily timer. The last 14 archives stay in
   `/var/lib/a4s-recovery/archives`.
3. Store `/etc/a4s-server/control-1.pub` with the recovery key. A restore requires it.
4. On the storage host, install the `a4s` binary and create a user. Add an SSH key to `~/.ssh/authorized_keys` of that
   user that can only start the receiver:

   ```text
   command="/usr/local/bin/a4s recovery receive --dir /srv/a4s-recovery --keep 144 --keep-days 30",restrict ssh-ed25519 AAAA... server
   ```

   The receiver keeps the newest `--keep` archives and the first archive of each day for `--keep-days`. The server
   cannot delete or replace an archive there.
5. On the server, add the storage host to `/etc/a4s/recovery.json`. `identity` is an SSH key without a passphrase, and
   `known_hosts` must contain the host key. Test it with `sudo systemctl start a4s-recovery`.

   ```json
   "send": [{"name": "offsite", "host": "backup.example.com", "user": "a4s-recovery",
             "identity": "/etc/a4s/recovery-ssh", "known_hosts": "/etc/a4s/recovery-known-hosts"}]
   ```

6. Add an alert for archives older than 36 hours. The metric has the last archive that each destination confirmed, and
   `local` for the server itself: `time() - a4s_controller_backup_timestamp_seconds > 129600`.

Instead of steps 4 and 5, you can copy `/var/lib/a4s-recovery` with another backup tool. For an archive every 10 minutes
instead of daily, use [`a4s-recovery.timer`](../init/systemd/a4s-recovery.timer).

## Verify an archive

Run this where the recovery key is, and not on the server:

```bash
a4s recovery fetch --host backup.example.com --user a4s-recovery \
  --identity-file SSH_KEY --known-hosts KNOWN_HOSTS --out .
a4s recovery verify --from ARCHIVE --identity a4s-recovery.key --public-key control-1.pub
```

`fetch` gets the newest archive, or the file in `--name`. `verify` checks the signature, all files, the event log and
its anchor, and prints the name of the required program. With `--binaries DIR`, it fails if that program is not in
`DIR`. It also reports if the event log changed while the archive was created. In that case, check the replicas with
`a4s status` after a restore.

## Rebuild the control plane

**Stop the old server first, if you can reach it.** Nodes that have connected to the restored server reject the old one.
A node that only the old server can reach continues to obey it.

1. Copy the newest archive, its program `release-DIGEST.gz`, `a4s-recovery.key` and `control-1.pub` to a directory on a
   new host with the same CPU architecture.
2. [Install a4s](install.md). This creates the required users and services.
3. Stop a4s and restore the archive over it:

   ```bash
   sudo systemctl stop a4s-node a4s-server a4s-caddy a4s-containerd
   sudo a4s recovery restore --from ARCHIVE --identity a4s-recovery.key \
     --public-key control-1.pub --binaries . --replace --reason "host lost"
   ```

   `--replace` renames existing files to `FILE.superseded-TIME`. If the new host has another address, update it in the
   systemd units and in `/etc/a4s-server/inventory.json`.
4. Restore the volumes, which are not in the archive. Create `/var/lib/a4s/volumes/NAME` with its data for each volume,
   owned by the `user` of the workload. **A workload with an empty directory starts without its data**, and one without
   the directory does not start. If only a job can read the backup, create an empty directory and
   [restore the data](apps.md#restore-data) after step 5.
5. Start a4s. Workloads start automatically:

   ```bash
   sudo systemctl daemon-reload
   sudo systemctl start a4s-containerd a4s-caddy a4s-server a4s-node
   sudo a4s status
   ```

6. Delete the recovery key from this host.

To move only the server while its nodes stay in place, add `--only /etc/a4s-server,/var/lib/a4s-server` to `restore`.
Then set `--listen` on the server and `--server` on each node to the new address.

## After a restore

- **Goals:** submit goals that changed after the archive was created. Otherwise, a workload without volumes returns to
  its old version. Goals from Git update automatically.
- **Replicas:** nodes keep replicas that match their goal. See [replica identity](control-protocol.md#replica-identity).
- **Approvals:** an approval that was revoked after the archive was created is valid again. Revoke it with
  `a4s approve --revoke`.
- **Jobs:** the last scheduled run of a job can run twice if its node no longer has a record of it.

## Troubleshooting

| Problem | Action |
| --- | --- |
| `these accounts do not exist here` | Install a4s before you restore |
| `these exist already, and nothing was written` | Stop a4s and add `--replace` |
| `already has a writer` | A server runs on this event log. Stop it |
| `the archive is not signed by the controller key` | Use the `.pub` file of the server that created the archive |
| `open stored binary` | Fetch the program that `verify` prints, with `a4s recovery fetch --name release-DIGEST.gz` |
| You need another archive | Stop a4s and restore it with `--replace` |
| Nodes on other hosts reject the server after a second restore | Stop the server, run [`a4s takeover`](operations.md#promote-a-standby) on its event log, and start it |
