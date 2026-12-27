# Recovering the controller

What has to exist outside of a machine to rebuild it, how it gets there, and how to go on
from it. The data of apps is not part of this: that is
[a job of its own](apps.md#backing-up-the-data-of-an-app).

CI does what this page says on every change: it installs a4s, runs an app, packs the controller, wipes the
machine, and rebuilds it from the archive and the offline key. Do it once yourself as well, before you rely on it.

## What is in an archive

The event log says what should run and what was observed. It does not say who the controller
is, which nodes it knows, or where the encrypted secrets are. `a4s recovery create` packs all
of it into one file:

- the event log, copied while it is in use and verified, and its external anchor
- the files and directories under `include`: the inventory, the workload policy and the container
  ceiling, the controller's signing key, the public keys of nodes and operators, the keyset, the
  node's identity and age key, encrypted secret files, and what the node remembers about its
  copies, volumes, init steps and finished actions
- who owned each directory and file, and who could do what with it
- the version of a4s, and the digest of each program under `binaries`. The programs are stored
  once per version beside the archives

The anchor is read first and the log last, so a node never remembers something the log has not
heard of. Lines that are being written at that moment are left out. No file in it may be larger
than 256 MiB, the event log included. One that is makes `create` fail, and the age of the newest
archive says so.

An archive is encrypted for the age keys under `recipients` and signed with the controller's
key. The machine it is stored on cannot read it, and neither can the one that made it.

## Set it up

1. Make a recovery key **on a machine that is neither the controller nor the store**, and keep
   it offline, with a second copy somewhere else. Without it no archive can be opened.

   ```bash
   age-keygen -o a4s-recovery.key     # prints the public key
   ```

2. Give the public key to the installer. It can run again on a host that has a4s:

   ```bash
   curl -fsSL https://github.com/arcbjorn/a4s/releases/latest/download/install.sh | sudo RECOVERY_KEY=age1... bash
   sudo systemctl start a4s-recovery        # the first archive, without waiting for the night
   ```

   This writes `/etc/a4s/recovery.json` once and starts `a4s-recovery.timer`. Every day an archive goes to
   `/var/lib/a4s-recovery/archives`, and the last 14 stay.

3. Keep `/etc/a4s-server/control-1.pub` with the recovery key. A restore asks for it.

4. **Send the archives to another machine.** As long as they are on the same disk they are no backup. On the machine
   that stores them, let one SSH key start the receiver and nothing else. In `~a4s-recovery/.ssh/authorized_keys`:

   ```text
   command="/usr/local/bin/a4s recovery receive --dir /srv/a4s-recovery --keep 144 --keep-days 30",restrict ssh-ed25519 AAAA... controller
   ```

   It can be asked to take a file, to name what it has and to hand a file out. It cannot be
   asked to delete or replace one. How long archives stay is decided here: the newest `--keep`,
   and the first of each day for `--keep-days`. The program that an archive needs stays with it.

   Then name that machine in `/etc/a4s/recovery.json`:

   ```json
   "send": [{"name": "elsewhere", "host": "backup.example.com", "user": "a4s-recovery",
             "identity": "/etc/a4s/recovery-ssh", "known_hosts": "/etc/a4s/recovery-known-hosts"}]
   ```

   The receiver reads each archive back from its disk before it confirms it. Any backup of files that takes
   `/var/lib/a4s-recovery` along will do as well: what is in there is encrypted.

5. Watch the age of the newest archive that each destination confirmed:

   ```promql
   time() - a4s_controller_backup_timestamp_seconds > 129600
   ```

## Check an archive

Where the recovery key is, and not on the controller:

```bash
a4s recovery fetch --host backup.example.com --user a4s-recovery \
  --identity-file KEY --known-hosts FILE --out .
a4s recovery verify --from a4s-<host>-<time>.tar.gz.age \
  --identity a4s-recovery.key --public-key control-1.pub
```

This decrypts it, checks the signature, every file and the chain of the event log, compares the
log with its anchor, and rebuilds the world from it. With `--binaries DIR` it also fails if the
program that the archive needs is not in that directory or is damaged. Every archive that stays
keeps its program, on the machine that made it and on the one that receives it.

## Rebuild the controller

**First make sure the old controller is stopped, if it can be reached at all.** A restored one
starts a new [epoch](control-protocol.md#controller-epochs), and a node that has served it
refuses the old one from then on. But a node that only the old one reaches still obeys that.

1. On a new machine, get the newest archive, the program that its `verify` output names (`release-<digest>.gz`), the
   recovery key and `control-1.pub`.
2. [Install a4s](install.md). That makes new accounts and services, and new keys, which the next step replaces.
3. Stop it, and put the archive over it:

   ```bash
   sudo systemctl stop a4s-node a4s-server a4s-caddy a4s-containerd
   sudo a4s recovery restore --from ARCHIVE --identity a4s-recovery.key \
     --public-key control-1.pub --binaries . --replace --reason "host lost"
   ```

   `--replace` moves the files that are in the way aside. Nothing is written if a server still runs on the event
   log, if the program is missing, or if an account does not exist that something belonged to.
4. Start it again. Apps come back by themselves:

   ```bash
   sudo systemctl daemon-reload
   sudo systemctl start a4s-containerd a4s-caddy a4s-server a4s-node
   sudo a4s status
   ```

5. Volumes are empty on a new machine. Restore the data of each app
   [with a job](apps.md#restoring-the-data-of-an-app) before the app is started, or it
   starts with nothing.
6. Delete the recovery key from this machine.

If only the controller moves and the node stays where it is, limit the restore to the
controller's files, and point the node at the new address:

```bash
a4s recovery restore ... --only /etc/a4s-server,/var/lib/a4s-server
```

## If the first archive was a bad one

Restore another one with `--replace`. The epoch it begins comes after that of the event log and
of the node it finds on this machine (`controller_state`), so a node that has served the first
one takes the second. It cannot know about other machines. If their nodes refuse the controller
and it says that another one has taken over, stop it, run
[`a4s takeover`](operations.md#promoting-a-standby) on its event log, and start it again.

## After a restore

- What happened after the archive was taken is lost to the controller and not to the node. What
  runs there is [taken over](control-protocol.md#copies) if it is what the goal asks for. If the
  goal has changed since, submit the present one first: without it a workload that has no
  volumes goes back to its old version. Goals from git come back by themselves.
- A job does not repeat a run that the node still knows about. One that is not known there any
  more may run twice for its last scheduled time.
- `verify` says so if history went on while the archive was made.
- An approval that was revoked since the archive was taken stands again, until it expires.
  Revoke it once more.
- Archives of the old controller stay readable. The new one makes its own from the next run.
