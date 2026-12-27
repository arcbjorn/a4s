# Control protocol reference

This document describes the implemented `a4s.io/v1alpha1` control vocabulary
and the current node envelope. It is a behavioral reference, not a generated
schema. The Go types in `control/types.go` and `node/envelope.go` remain the
executable source of truth. Some capabilities are library-only; see
[project status](project-status.md).

## Design rules

- Desired outcomes are represented as goals, not Kubernetes-style object
  graphs.
- Observed state is revisioned and supplied to agents as a world snapshot.
- Agents return proposals but never execute actions.
- The deterministic kernel authorizes the entire ordered proposal before its
  first mutation.
- Node mutation uses short-lived, signed, typed action envelopes.
- Completion requires evidence; agent reasoning is never evidence.
- Every mutating action must be safe to repeat with the same semantic identity.

## Scenario document

The current CLI accepts a `Scenario` JSON document:

```json
{
  "goal": {},
  "world": {}
}
```

The decoder rejects unknown fields. The operator API receives goals and
approvals separately. The trusted local `server --file` option imports the
scenario's base world, including inventory and any approvals. It also
submits the file goal on first use and when that goal changes. With
`--status` it only inspects recovered state.

## Goal

```json
{
  "api_version": "a4s.io/v1alpha1",
  "id": "web-public",
  "objective": "Keep one healthy web replica publicly reachable.",
  "workload": {
    "name": "web",
    "image": "registry.example/web@sha256:<64 lowercase hex characters>",
    "replicas": 1,
    "port": 8080,
    "resources": {
      "cpu_millis": 100,
      "memory_mb": 128
    }
  },
  "route": {
    "host": "web.example.com",
    "port": 443,
    "exposure": "public"
  },
  "constraints": {
    "required_labels": {
      "pool": "edge"
    },
    "allowed_nodes": ["edge-1"]
  }
}
```

### Goal fields

| Field | Required | Current rule |
|---|---:|---|
| `api_version` | yes | Exactly `a4s.io/v1alpha1` |
| `id` | yes | Lowercase DNS-style label, maximum 63 characters |
| `objective` | yes | Non-whitespace human-readable outcome |
| `workload` | yes | One stateless OCI service specification |
| `route` | no | One `tailnet` or `public` route |
| `constraints` | yes in Go shape | May contain labels or allowed-node IDs |
| `update` | no | Which newer image of the same repository replaces this one |
| `kubernetes` | no | Where the goal stands in Kubernetes, and the objects it was made from |

### Kubernetes fields

| Field | Meaning |
|---|---|
| `namespace` | The namespace that its objects are in, or go to |
| `objects` | The objects that [`a4s convert`](kubernetes.md) made the goal from. At most 64, with 256 KiB together |

Nothing is decided by them: no agent, no check of the kernel and no node reads them, and
changing them replaces no copy. It is a new version of the goal all the same, so approvals have
to be given again. A Secret in `objects` has no values, and what looks like a credential
is refused there as in the rest of a goal.

### Update fields

| Field | Meaning |
|---|---|
| `tag` | Follow this tag to whatever image it points at, such as `latest` |
| `versions` | Follow the highest release among the tags like `v1.4.2` or `1.4.2`: `"*"` for all, `"1"` for 1.x.y, `"1.4"` for 1.4.x. A tag with anything after the numbers is none. It never goes back to a lower one |
| `trial` | How long a new image has to get any further, and then to serve, before it is kept. Between `1m` and `24h`, `10m` unless set |
| `with_data` | `true` for a workload that keeps data. Then there is no trial and **no way back**, see below |

A goal names one of `tag` and `versions`. `image` stays required and names a digest: it is what
runs until the registry has something else, and the repository it names is the only one that
is asked.

The server keeps what came of it in `updated` beside the goal it drives: the image the document
named, the one before a trial, and the images that failed. A submitted goal with `updated` is
refused. Every image that runs is a digest in history, as without `update`, and the kernel
authorizes each step to it.

A workload with `containers` follows its registry with all of them at once, its init steps
included, and they all have to run the same image.

**A workload that keeps data** needs `with_data`. The new image may change the data, and an
older one could not read it any more. So the new image replaces the old one for good, once the
goal is met with that. If it does not work, the app is down until the registry has a newer one
or somebody changes the goal. Put a copy of the data before it with an
[init step](#init-steps) that runs `per_change`, and let the workload policy grant
`replace_stateful`, or every update waits for a `destroy-stateful` approval.

Refused with `update`: a workload with durable data that does not say so; several images; a schedule, since nothing shows whether the image works until the next
run; an agent, since it would be taken from its task; an attestation, since that names one
digest; and any goal on a server with `--require-signed-images`.

When an image is not tried, what to do with one that failed, and what the trial does not see is in
[operations](apps.md#updates-from-an-image-registry).

### Route fields

| Field | Required | Rule |
|---|---:|---|
| `host` | yes | The name that is asked for |
| `aliases` | no | More names for the same route. See [several names](#several-names) |
| `port` | yes | 1 through 65535 |
| `exposure` | yes | `tailnet` or `public` |
| `node` | no | The node whose gateway serves the route, for a name in DNS that leads there. See [which gateway serves a route](#gateway-snapshots) |
| `block` | no | Requests that the gateway answers itself, with 404. See [blocked requests](#blocked-requests) |
| `hsts` | no | What browsers are told about HTTPS. See [HTTPS only](#https-only) |
| `path` | no | Where below the host the route begins. See [several goals on one host](#several-goals-on-one-host) |
| `max_body_kb` | no | The most a request may send, in KiB. A larger one is answered with 413. Without it there is no limit |
| `login` | no | A user and a password that every visitor is asked for. See [a login in front](#a-login-in-front) |
| `expect` | no | What the route has to answer to count as one that does. See [expected answers](#expected-answers) |

### Expected answers

Without `expect` a route counts as answered as soon as the workload answers anything. A new
image that serves an error on every page would pass its trial. So a goal can say what somebody
who opens the site has to see, up to eight times:

```json
{"expect": [
  {"contains": "Welcome", "headers": {"X-Frame-Options": "DENY"}, "certificate_days": 10},
  {"path": "/api/health", "status": 200, "within_ms": 1500}
]}
```

| Field | Rule |
|---|---|
| `path` | A plain path below that of the route. Empty is where the route begins |
| `status` | 200 unless set. A redirect is an answer and is not followed |
| `contains` | Text in the first 256 KiB of the answer |
| `headers` | Each with its exact value, or `*` for any |
| `within_ms` | At most 5000, until the whole answer is there |
| `certificate_days` | For how long the certificate still has to be valid. Only for a public route: the gateway issues the others itself, for hours |

The gateway's node asks for each of them whenever it measures the route, by name, through the
gateway and with the password of the login. If one is not met, the route does not answer: the
goal is not met, says which one it was, and an image on trial is undone in the end. The
gateway goes on serving the route all the same.

### Several names

```json
{"host": "example.com", "aliases": ["www.example.com", "example.org"], "port": 443, "exposure": "public"}
```

- Everything the route has counts for all of its names. The workload sees in `Host` which one
  was asked for. a4s does not lead visitors from one name to another.
- Every name has a certificate of its own, so it has to lead to the gateway's node in DNS. The
  goal is met once all of them answer, and those that do are served meanwhile.
- A name belongs to one goal, whether it is the `host` there or an alias. With a `path`,
  goals can share it, and only the shared name has to have the same `node`, `port` and
  `exposure`.
- **Another name for a public route needs the `public-route` approval again.** Taking one away
  does not.
- At most 16, in small letters. `*.example.com` is everything right below that name.
- Messages, actions and evidence go on naming the route by its `host`.

### HTTPS only

`hsts` puts a `Strict-Transport-Security` header on every answer of the route. A browser that
has seen it asks for the host over HTTPS only, for as long as `max_age` after its last visit:

```json
{"hsts": {"max_age": "8760h", "include_subdomains": true}}
```

| Field | Required | Meaning |
|---|---:|---|
| `max_age` | yes | From `0s` to `17520h`, which is two years. `8760h` is one |
| `include_subdomains` | no | Every name below the host as well, whoever serves it |

The gateway's own answers have it too, such as the 404 of a blocked request, but not the
error it sends when a copy does not answer. It takes the place of what the workload sends.
A route on port 80 cannot have it. Changing it replaces no copy.

Visitors keep what they were told. Leaving the field out again tells them nothing: set
`max_age` to `0s` and leave it so until they have come by. Begin with a few minutes
where you are not sure that everything works over HTTPS.

### Several goals on one host

With `path`, a goal takes a part of a host and leaves the rest to others:

```json
{"host": "tools.example.com", "path": "/reports", "node": "edge-1", "port": 443, "exposure": "public"}
```

- `/reports` and everything below it goes to this workload, and `/reports2` does not. The
  longest path that fits wins. Capital and small letters are the same.
- The workload gets the path unchanged, `/reports` included.
- `path` is made of plain letters, digits and any of `. _ ~ -`, with no slash at its end.
- All goals of a host name the same `node`, `port` and `exposure`, and each public one needs
  its own `public-route` approval. To change one of the three, withdraw the goals with a
  `path` first, and submit them again after it.
- `block`, `hsts`, `login` and `max_body_kb` count for the goal they are in and for no other. A
  login for the host does not protect a path that another goal has. A `block` path has to
  be below the `path` of its route.
- If no goal has the rest of the host, it is answered with 404.
- Actions, evidence and messages name such a route by host and path together.

### A login in front

`login` has the gateway ask for a user and a password before anything reaches the workload,
in the window that every browser has for it (HTTP Basic, RFC 7617). It is for sites that only
their operators use:

```json
{"login": {"user": "admin", "secret": "grafana-login", "version": "sha256:<64 hex digits>", "key": "password"}}
```

| Field | Required | Rule |
|---|---:|---|
| `user` | yes | Letters, digits, and any of `. _ @ -`. At most 64. No secret: it is in the goal |
| `secret` | yes | What the secret is called |
| `version` | yes | The digest of an [encrypted file](#secrets), or the version of a secret sealed for the node with the gateway |
| `key` | for a file | The entry of the file whose value is the password |
| `except` | no | Up to 16 paths that everybody may ask for. A `*` at the end stands for whatever follows |

- The password is stored itself and not as a hash. It has 12 to 72 characters, all of them
  plain letters, digits and signs. Nothing but its length slows down whoever guesses.
- Every path asks for it, and every answer that is not a [blocked request](#blocked-requests)
  comes after it. The workload never sees the password: the gateway takes the `Authorization`
  header away. A program that has to send one of its own to the workload cannot use the route,
  except under a path in `except`: there only the password itself is taken out.
- `except` cannot name the place where the route begins, because that is where the node finds
  out whether anybody is turned away. Another exception on a public route needs the
  `public-route` approval.
- A path that can be read in two ways is not open, such as `/admin/../open/x`, one with `//` or a
  backslash, or one that is encoded twice. It needs the password.
- A route on port 80 cannot have a login.
- The route counts as answered when the gateway turns away a request without the password
  and gets an answer from the workload with it.
- If the node cannot open the password, a route that is new is not published, and the goal
  says why. After a reboot such a route answers 503 and lets nobody in.
- Changing the login replaces no copy. Taking it away from a public route needs the
  `public-route` approval again, because it lets everybody in.

### Blocked requests

A route passes everything on, unless `block` names it. The gateway decides that before
it looks for a copy, so what is blocked never reaches the workload:

```json
{"block": [
  {"path": "/_next/image*"},
  {"header": "X-Debug"},
  {"header": "Next-Action", "unless": "[0-9a-f]{42}"}
]}
```

| Field | Meaning |
|---|---|
| `path` | An exact path, or everything that begins like it if it ends in `*`. Capitals, escapes such as `%69`, doubled slashes and `..` make no difference |
| `header` | A header that the request has, whatever its value |
| `unless` | A regular expression for that header. A value that matches it as a whole is passed on. If the header is there several times, all of them together count as the value |

A request is blocked if it has everything that one of the rules names. There can be 32
rules. One that would block the start page for everybody is refused, because a4s asks
for that page to see whether the route answers. Changing the rules replaces no copy.

### Workload fields

| Field | Rule |
|---|---|
| `name` | Lowercase DNS-style label |
| `image` | Immutable reference ending in an exact lowercase SHA-256 digest |
| `replicas` | At least 1 |
| `port` | 1 through 65535 |
| `resources.cpu_millis` | Positive integer |
| `resources.memory_mb` | Positive integer |
| `gpu` | Optional. `count` from 1 to 64, `kind` such as `nvidia.com/gpu`, `memory_mb`, and `shared`, which needs `memory_mb`. With `containers` it is in one of them, and in no init step. See [GPUs](gpus.md) |
| `command`, `args`, `env`, `files`, `user` | Optional. See [starting the process](#starting-the-process) |
| `volumes` | Optional. See [volumes](#volumes) |
| `privileged` | Must be false in v1alpha1 |
| `stateful` | Requires a declared volume and exactly one replica |
| `health` | Optional. When a copy that runs and does not serve is repaired. See [copies that run and do not serve](#copies-that-run-and-do-not-serve) |
| `node_loss` | `replace` or `wait`. Empty means `replace` for a workload without durable data. A workload with durable data always waits and refuses `replace`. `wait` also means that two copies never run at once during an update |
| `replace` | `stop_first` for a workload that must never run twice at once, not even for an update. Empty or `start_first`: a single copy without volumes is replaced by one that starts beside it, where there is room |
| `containers` and what goes with them | Optional. The long form, see [several containers](#several-containers) |

`objective` is preserved in the accepted-goal event and can guide an agent, but
hard authorization derives from structured fields and policy.

### Starting the process

| Field | Meaning |
|---|---|
| `command` | Replaces the image's entrypoint, and with it the image's default arguments |
| `args` | Replaces the image's default arguments and follows the entrypoint |
| `env` | List of `{"name", "value"}` added to the image's environment |
| `files` | List of `{"path", "content"}` bound read-only at an absolute path |
| `user` | Who the process runs as, in place of the image's user: `"999"`, or `"999:999"` with a group. Numbers only. A node with `--run-as-user` uses that for everything |

Each list holds at most 128 entries, and all of them together at most 64 KiB.
Names and paths may not repeat. A file may not sit under `/proc`, `/sys` or
`/dev`, and may not replace `/etc/hosts` or `/etc/resolv.conf`, which the node
writes. No two of a workload's files, secrets and volumes may share a path, and
`/.a4s` belongs to a4s.

A file's text may lie [beside the goal](#files-beside-a-goal) instead.

**None of these may hold a secret.** A goal is kept in plain text in the event
log for as long as the log exists, and the container runtime keeps the
environment on disk. Validation refuses variable names that say they hold one
(`DB_PASSWORD`, `API_TOKEN`), URLs with a password in them, and private keys.
That catches a mistake. It cannot recognize every secret, so it is not a
control to lean on. Put the value in a [secret](#secrets).

Changing any of them replaces the allocation, like a new image does.

### Files beside a goal

A goal document can name a file that lies beside it instead of holding what is in it:

```json
"configs": [{"name": "rules", "from": "alerts/rules.yaml"}],
"secrets": [{"name": "web", "from": "web.enc.yaml", "format": "map"}]
```

| Where | `from` stands for |
|---|---|
| an entry of `configs` or `files` | `content`: the text of the file |
| an entry of `secrets`, and `login` of a route | `version`: the digest of the encrypted file |

- Whoever reads the document puts it in: the server's git source, `a4s submit` and
  `a4s check`. The operator API refuses a goal in which such a name is left. History holds the
  text and the digest, so an earlier goal can be read and submitted without the files.
- A commit that changes the file changes the goal, and its copies are replaced.
- The name is relative to the document and cannot lead out of its directory. If the file cannot
  be read, the goal is refused and what runs stays as it is.
- An encrypted file has `.enc.` in its name and can only be named in a secret. Anything else can
  only be named as text. `from` together with `content` or `version` is refused.
- A git source reads every `.json` file as a goal, so a config needs another extension.

### Several containers

A workload is written in one of two forms. The short one is a single container, as above. The
long one has `containers`, and can say more about each. A replica is one allocation in either
form: one address, one set of volumes, one place in every rollout. `image`, `port`,
`resources`, the launch settings and the attestations are then in the containers and must be
empty beside them. [containers.json](../examples/containers.json) and
[postgres.json](../examples/postgres.json) are complete goals.

| Field of the workload | Rule | Left out |
|---|---|---|
| `containers` | 1 to 8. The first port of the first one is the port of the service | the short form |
| `init` | Up to 8 [steps](#init-steps) that are over before the containers start | none |
| `volumes` | As below, without `mount_path`. `owner` (`uid`, `gid`, `mode`) counts when the volume is made and never again. `readers` lists up to 8 workloads that may read it | the first container that writes to it owns it |
| `secrets` | `name` and `version`, and `format`: `raw` for one value, `map` for a JSON object of them. An encrypted file is always a `map` | `raw` |
| `configs` | Up to 128 text files, 64 KiB each and 192 KiB together. `executable` for a script | none |
| `scratch` | In memory with a `size_mb` of 1 to 1024: it belongs to one container, is empty whenever that starts, and counts toward its memory limit. Or with `on_disk`: all containers and steps of a copy share it, it stays until the copy is replaced, and nothing limits its size | none |
| `services` | Further names below `cluster.local`, each with `ports`: a connection to `port` arrives at `to`. For apps from Kubernetes. A name belongs to one goal | none |
| `dns` | `search`: domains that are tried behind a short name | none |
| `revision` | Any text. Another one replaces the copies | none |
| `host_paths` | Directories of the node. Each needs a [grant](#grants-for-single-workloads) | none |
| `termination_seconds` | 1 to 110, for all containers together | 30 |

| Field of a container | Rule | Left out |
|---|---|---|
| `name` | Lowercase letters, digits and single dashes. Unique among containers and steps | required |
| `image`, `attestation`, `rollback_attestation` | As for the short form, for each container | image required |
| `command`, `args`, `workdir` | At most 64 entries of 4 KiB; an absolute path | the image's |
| `env` | `name` with a `value`, a `secret` (`name`, and `key` for a map), or `from`: `copy`, `address` or `node` for what is only known there, `nothing` for an empty text | none |
| `ports` | TCP, unique in the workload | none |
| `requests`, `limits` | A node is charged the requests. The cgroup gets the limits | limits are the requests |
| `user` | `uid`, `gid` and up to 16 `groups`, in numbers. Uid 0 needs a grant | required |
| `add_capabilities` | From a closed list, each with a grant. The process has them as any user | none |
| `writable_root` | Lets it write to the files of its image | read-only |
| `mounts` | Up to 32. Each names one `volume`, `config`, `secret`, `scratch` or `host_path`, and a `path`. `sub_path` mounts a part of a volume or of scratch on the disk, and makes it as a directory if it is not there. A link on the way to it is refused. `executable` is for a script from a secret. With `files` in the place of a source it is a directory with exactly these: each has a `name` below the path, and a `config`, or a `secret` with its `key`. It is laid out like a volume of Kubernetes, where every file is a link | none |
| `shm_mb`, `stop_signal` | 1 to 4096; `TERM`, `INT` or `QUIT` | 64, `TERM` |
| `ready` | For the first container: `kind` `http`, `tcp`, `process` or `exec`, `port` by name, `path` and `headers` for http, `command` for exec, `timeout_seconds`, `failures`, `successes` | a connection to the port, or a running process |

What a node is charged for an allocation is the larger of all containers together and the
largest step, because the steps are over by then.

`ready` is asked where the copy runs, and the node counts. A copy that was ready stays so until
`failures` probes in a row have failed (3), so one missed probe on a busy machine takes nothing
out of service. A process that is gone is not ready at once.

A container sees only the entries of a secret that it takes. Its variables are set by the
node's own program at the last moment, as in the short form, and are in nothing that containerd
stores.

**Refused by name, because nothing carries them out yet:** `startup`, `live`,
`pre_stop_seconds`, `ready.period_seconds`, `dns.servers` and `runtime` together with `containers`, and
a step for every change in a workload with several replicas. The table is in `control/support.go`.

The command of an `exec` probe is part of the digest. A node runs the one that the copy was made with,
as the user of the container and within its limits. The question from the server does not
contain it, so nothing here can be used to run something else. What it prints is thrown away.

A `schedule` goes with exactly one container, without init steps and without `ready`: a job is
judged by how it ends. That is the way to give a job a directory of the node or a capability.

Everything in the group, the versions of its secrets and the way its volumes are mounted make
up its digest (`v1:` and a SHA-256). A copy whose digest is not that of the goal is replaced.
An attestation, `readers`, `owner` and `replace` are not part of it. Copies in the short form
are compared part by part as before, so none is replaced because of an upgrade.

A rollback approval replaces the image of every container and is possible if they all run the
same one. With several images nobody knows which one failed: submit the old goal again.

### Init steps

A step is a container that has to end with exit code 0 before the workload starts. The steps
run in their order, with the volumes, secrets, address and network policy of the copy.

| Field | Rule | Left out |
|---|---|---|
| `run` | `per_allocation`: every copy does it. `per_change`: it is done once for a version of the steps, like a migration | `per_allocation` |
| `rerun` | `allowed`: it does no harm to run it again. `ask`: a person has to look first | `ask` |
| `max_attempts` | 1 to 10, for `allowed` | 1 |
| `timeout_seconds` | 1 to 86400. The node ends a step that takes longer | 600 |

The version of the steps is a digest of all of them in their order, without the versions of
secrets. A changed migration therefore runs the backup before it again, and a new password
repeats neither.

**No attempt is made twice.** The server writes `init.intended` to history before the node hears
of an attempt, and the node writes the attempt to a journal on disk before it makes a process.
While the end of an attempt is not known, the kernel allows no other one, for no copy of the
workload, and refuses to stop or delete the copy it belongs to.

| What happened | What a4s does |
|---|---|
| The answer to the start was lost | The node says that it was started, and does not repeat it |
| The node never heard of the attempt | It says so, and the same attempt is made |
| The step failed, `allowed`, attempts left | The next attempt |
| The step failed otherwise | The goal is blocked and names the attempt |
| The copy was replaced since, by any change of the goal | For a step done once per change, the question stays and no other copy runs it. New steps are a new version and have none |
| The goal goes back to steps that were done before | Nothing runs. The last 32 versions of the steps are remembered |
| The server was restored from an older backup and takes a running copy over | The node answers that the steps are over, because the containers had been started |
| The machine was restarted during the step | The node says that nobody knows. With `ask` the goal is blocked |
| The node with the step is lost | No other copy runs the step until somebody has decided. Of several replicas, each does a step `per_allocation` of its own and waits for none |

A blocked attempt is decided by an operator, for good, with an
[approval](apps.md#an-init-step-that-did-not-end-well).

### Volumes

A volume is a directory on one node that outlives the containers using it.

```json
{"volumes": [
  {"name": "shop-copies", "mount_path": "/copies"},
  {"name": "shop-data", "mount_path": "/data", "read_only": true, "shared": true}
]}
```

| Field | Meaning |
|---|---|
| `name` | What it is called in the whole cluster. It belongs to one goal |
| `mount_path` | Where the process finds it |
| `read_only` | The process cannot write to it |
| `shared` | It is the volume of another goal, which this one only reads, also while its owner writes. For a workload with a `schedule` or with `containers`, and only together with `read_only` |
| `readers` | The workloads that may read this volume. A workload with containers has to be among them. A job may read a volume that names no readers, and none that names only others |

- **Who can use the files.** Before a container starts, its own volumes are given to the
  user its process runs as, with everything in them that belonged to the user before. A
  shared one is left alone. It can be read by its owner's user, so a job that reads it has
  to set the same `user`.
- **Where it runs.** On the node that has the volume. A workload whose volumes are on two
  nodes cannot run, and says so.
- **A shared volume has to exist.** It is never made for the goal that only reads it.
- **A socket in it is more than a file.** A read-only mount does not keep a job from connecting
  to one. Sharing the directory of a database's socket is how a backup can ask for a dump, and
  it lets the job do what the database allows its user.
- Nothing in a4s deletes a volume.

### Secrets

Values are kept in files that [sops](https://getsops.io) encrypted, next to the goals in
git or wherever a team keeps them. A goal names such a file by its digest and says which
entries the workload gets, as files or as environment variables:

```json
{"secrets": [
  {"name": "db", "version": "sha256:<64 digits>", "key": "DB_PASSWORD", "mount_path": "/run/secrets/db"},
  {"name": "api", "version": "sha256:<64 digits>", "env": ["API_TOKEN", "SMTP_PASSWORD"]}
]}
```

| Field | Meaning |
|---|---|
| `name` | What the reference is called in evidence. It need not be the name of the file |
| `version` | `sha256:` and the digest of the encrypted file, which `sha256sum` prints and `a4s secret` too |
| `key` and `mount_path` | One entry, as a read-only file at that path. The better way where the application can read a file |
| `env` | Entries that the process gets as environment variables of the same name |

- **The digest vouches for the file.** Anybody can encrypt a file for a node, because
  that takes only its public key. A file with another digest is refused, by the server
  and by the node.
- **The entries** are the top level of the file, or `stringData` if it is a manifest of a
  Kubernetes Secret. Their values must be text. A number or a yes is refused rather than
  passed on changed, as sops would do with `1.50`, and so is what is not text: encode
  that, for example in base64.
- **Which nodes can open it** is decided by who it was encrypted for. On another node the
  mount fails, and the goal says so. The kernel does not know it beforehand.
- **Environment variables** are set at the last moment, by the node's own program, which
  then becomes the process. The value is in no goal, no event, and not in what containerd
  keeps on disk. Every process of the container can read it afterwards. A variable of the
  image with the same name is replaced, and one that `env` sets as well is refused.
- A change of the file is another digest, and with it a new goal, which replaces the
  copies one at a time.

A `version` that is not a digest names a secret that `a4s seal` sealed for the node. It has
only a `name` and a `mount_path`.

### Scheduled workloads

A workload with a `schedule` is a job. It is started when it is due, and what
counts is how it ends: exit code 0 is a success and anything else is not.

| Field | Meaning |
|---|---|
| `cron` | When a run is due, in UTC. This, `after` or `once` |
| `after` | The workload of another job. This one runs once for each run of that one that succeeds. See [jobs that follow each other](#jobs-that-follow-each-other) |
| `once` | It runs one time, as soon as the goal is accepted, and again when the workload changes. Restarting a server or a node is no reason to |
| `protects` | The workloads whose data a success of this job proves to be restorable, for [monitoring](operations.md#monitoring) and `a4s check` |
| `deadline` | How long one run may take, retries included. One hour unless set |
| `retries` | How many failed copies one run may replace. None unless set |
| `completions` | How many copies have to succeed. One unless set, and equal to `replicas`: every copy has its own share of the work |
| `concurrency` | What happens when a run is due during another. `forbid`, the default, skips it. `replace` stops the old one. `allow` is refused, because copies are named after their workload |

- **When a run is due.** From the moment the schedule was accepted. A time that
  passed while nobody was looking is made up for, once, however many passed.
  Updating the goal does not change that moment. Another `cron`, or withdrawing
  the goal, does.
- **What it runs under.** Deadline, retries and completions are fixed when the run
  starts, and a goal that changes them applies to the next one. A retry uses the
  image and settings the goal has by then. Nothing stops a running copy except its
  deadline or `replace`: not a changed goal, and not a cordon, which waits for it.
- **What a failure is.** Another exit code, or an end nobody saw: the node was
  restarted or lost in the meantime. The copy is replaced while the run has
  retries and time left, 15 seconds later and twice as long after each failure.
- **What remains.** A copy is removed as soon as it has ended, and its log stays
  on the node. The world keeps the latest run of each job.
- **When the goal is met.** While nothing is due, during a run, and after a
  success. After a failed run it is not, until a later run succeeds.

The kernel works out which run is due and holds the plan to it, so an agent
cannot start a job early, twice, or with more retries.

The process of a copy is started at most once, whatever is lost on the way. A run
can still do its work twice, because a retry follows a copy that failed late, or
one on a lost node that is running there still. A job that must not be repeated
sets `retries` to 0. A scheduled workload cannot have a route, a database engine or
an agent runtime.

A job may have [volumes](#volumes), which also keeps it to one copy. When a copy has
ended it lets go of them and is removed, without the approval that a service with a
volume needs: the next run finds the data where it was.

#### Jobs that follow each other

A backup takes several steps: write a copy, take it to another machine, restore it from there
and look at it. By the clock alone, a copy that takes longer than usual would have the others
work on the one from the day before, and all of them would succeed.

With `after` the second job starts when the first has succeeded, and the third after the
second. Every copy of a job has the environment variable `A4S_JOB_GENERATION`, and every job
of a chain has the same value in it: the scheduled time of the first, like
`20260702T000000Z`. Put it into the name of what is written, and ask for exactly that name.

- If a job fails, nothing after it runs. What the last one reported stays about the generation
  it was about.
- Runs that succeed while the next job is busy are skipped, but for the latest.
- A job does not follow a run from before its own goal was accepted.
- A job that follows one that does not exist never runs, and neither does a circle. `a4s check`
  finds both.

If the day of month or day of week begins with `*`, both must match, including
any step. Otherwise either day field can match. For example, `0 0 */2 * 1` runs
on Mondays with an odd day of month and `0 0 1-31 * 1` runs every day at midnight.

### Ownership

A workload name, a volume, and a route host each belong to one goal. A goal
that names one another goal has is refused at admission, whichever way it was
submitted, with the name of that goal. The first one keeps it until it is
withdrawn or changed to no longer name it. A suspended goal keeps what it names
too.

History from before this rule can hold two goals for one workload. On start the
goal that has stood longest is driven and the other is suspended, with the
reason in the server's log. A goal that no longer validates does not take part in
that, so it cannot keep a valid one from being driven.

The server keeps a copy of what it accepted. Nothing that happens to the
submitted document afterwards changes it.

### When a goal is met

- Enough replicas are measured ready and match the workload: image, resources,
  port, launch settings, secret versions, and where each secret and volume is
  mounted. For an agent, its budget and its tools too.
- Every reachable node that runs one has reported enforcing the policy the goals
  imply now, if this goal declares a network policy.
- The route is recorded on a node that serves it, if the goal declares one.

A goal that is leaving, because its file was deleted from the repository, is the other way
round. It is met when no node that is in the inventory has a copy of the workload or its
route any more. The kernel lets no copy be stopped before the route is gone, nor any at all while
one with a volume lacks its `destroy-stateful` approval.

A copy that does not match is drift, and the rollout agent replaces it. An
attachment that was recorded before nodes reported its place is taken to be
where the goal wants it, so an upgrade does not restart every service.

### Network policy

A workload with a `policy` is denied everything the policy does not list, in both
directions. One without a policy is not filtered.

```json
"policy": {
  "ingress": [{"from_workload": "web"}],
  "egress": [{"to_workload": "db", "port": 5432}, {"to_cidr": "0.0.0.0/0", "port": 443}]
}
```

- Always open: the workload to itself, the node to the workload (probes and the
  gateway come from there), and the node's resolvers on port 53.
- A workload is named, never its addresses. The name means all its copies, wherever
  they run. The caller's node says which workload is calling, and the node with the
  copy decides. See
  [services on other nodes](node-runtime.md#services-on-other-nodes).
- `from_cidr` is matched against the address of the caller's node when the caller is
  on another one.
- A rule with a port is about TCP.
- A wide `to_cidr` leaves out private networks, the tailnet (`100.64.0.0/10`) and
  link-local addresses, where cloud providers hand out credentials. `0.0.0.0/0`
  means the internet. An address inside has to be named by a range of its own.
- Taking a permission away also ends the connections it allowed.
- A refused outgoing connection fails at once. A refused incoming one is dropped.

### Network policy ports

An omitted ingress port resolves to the workload's declared TCP port.
A goal with neither is refused at admission. CIDR egress requires an explicit
port unless the entire IPv4 prefix belongs to one of the private ranges
`10.0.0.0/8`, `172.16.0.0/12` or `192.168.0.0/16`.

## World

A `World` is a materialized snapshot of accepted observations and approvals:

| Field | Meaning |
|---|---|
| `revision` | Monotonic version against which proposals are bound |
| `nodes` | Node identity, labels, total and used resources, GPUs, image presence, health |
| `allocations` | Materialized workload replicas and their phases |
| `abandoned` | Copies of given-up replicas that a lost node may still run, by `node/allocation` |
| `routes` | Materialized service routes, each with the node that serves it |
| `approvals` | Separately authenticated operator decisions |

The simulation accepts the starting world from JSON. Against a running server,
agents never submit a replacement world: the projection is rebuilt from durable
events and expiring observations.

### Approval

An approval contains `id`, `goal_id`, `scope`, `issued_by`, and `granted`.
Public exposure currently requires a granted approval with scope
`public-route` for the exact goal ID.

**It is for one version of the goal.** The server counts the versions of each goal, from 1. Any
change of the document is a new generation, one of its `objective` too; submitting the same
document again is none, nor is what the server does to a goal that follows a registry, and a
withdrawn goal goes on from where it was. The signed grant names the generation it is for. The
server refuses one for another generation, and a grant stops counting once the goal is changed.
Grants from before this name none and count for nothing. An approval in the inventory file
belongs to no version and counts for all of them.

`GET /v1/goals/{goal}` and `a4s status --goal` show the current generation.

The fact that simulation JSON contains both the goal and approval does not mean
a caller may self-approve in production. Against a running control plane an
approval is a separately authenticated record: `a4s approve` issues an
Ed25519-signed grant with a mandatory expiry, checked against the world's
observation time and appended to durable history before the projection is
updated.

A grant's `issued_at` may not be more than 30 seconds ahead of the verifier's
clock, because the lifetime ceiling is measured from it. Under one approval id,
a grant is accepted only if it was issued after that id's last grant and its
last revocation (`revoked_at`, recorded by the projection). This refuses a
replay of the original grant after a revocation and a replay of the revocation
itself, which is signed as the same document type, while an operator who
re-approves signs a later grant. A revocation takes effect at the later of the
verifier's clock and its own signed issue time.

Approvals are validated for shape at admission. One that belongs to another goal
is inert rather than an error, because authorization matches on goal id.

### Grants for single workloads

A file on the server, `--workload-policy`, says which workloads may have what others are
refused. [workload-policy.json](../examples/workload-policy.json) is an example. It grants
nothing to anybody else, it is checked when a goal is submitted and again for every copy, and a
goal cannot refer to it.

| Field | Allows |
|---|---|
| `goal`, `workload` | Who it is for |
| `root` | Uid 0. In [production](install.md#the-server) a workload in the short form needs it too, if its `user` is root or left out |
| `capabilities` | Those that `add_capabilities` may name |
| `host_paths` | A `path` and everything below it, to read, or also to `write` to. None that has something of the kernel, of containerd or of a4s in it |
| `replace_stateful` | Replacing a copy with volumes without a `destroy-stateful` approval each time. Ending the workload still needs one |
| `end_stateful` | Ending a workload with volumes without that approval, when its goal is removed. The volumes stay |

Each node has a ceiling of its own on top, `--container-ceiling`, with `root`, `capabilities` and
`host_paths`. Without the file it allows none of them. It never gives away a directory with its own
keys, secrets or records in it, wherever they are configured to be.

`a4s plan`, `a4s simulate` and `a4s check` take the server's file with `--workload-policy` too. Without it they
judge a goal as if nothing were granted.

### How a goal is

At the end of every run the server works out how the goal is and writes that to history when it
has changed, as `goal.status`. `generation` says which version of the goal it is about.

| Condition | True when | Reasons |
|---|---|---|
| `accepted` | The goal is driven | `Driven`, `Leaving` |
| `current` | Every copy is what this version asks for | `UpToDate`, `Updating`, `Incomplete` |
| `available` | Enough copies serve, of whichever version | `EnoughCopies`, `TooFewCopies`, `RunSucceeded`, `RunFailed` |
| `routed` | A request through the gateway is answered. Only for a goal with a route | `Answers`, `DoesNotAnswer` |
| `blocked` | Nothing more happens until somebody does something | `Met`, `Working`, `Paced`, `RollbackNeeded`, `InitStepUnresolved`, `PolicyUnenforced`, `RunFailed`, `RepairsExhausted`, `TookTooLong`, `NotMet` |

`last_transition` moves only when the condition changes. The message is from when the reason
became this one. Nothing is authorized by a condition, and it does not advance the revision.

### Copies

The id of an allocation is that of its slot, and passes to the copy that replaces it. Every
copy has a `uid` as well: `al-` and 26 characters of a hash of the history's epoch, the goal, the
slot and the revision of the plan. Once a plan is authorized, the control plane puts the uid into
every action that is about a copy. A node refuses an action for another copy than the one it
has, and names the copy in its answers. An answer about another one is refused. To stop, to
detach or to delete a copy that is not there any more is done already, and leaves the one in
its place alone.

**After the server's history was restored from an older backup** the two can disagree about which
copy is in a slot. When a node answers a probe for another copy than the server remembers, the
remembered one is certainly gone and is dropped (`allocation.superseded`). Then the server asks
for a copy as if there were none, and the node looks at what runs there:

| In the slot | What the node does |
|---|---|
| A copy that is what the action asks for | It is taken over as it runs, with its new uid |
| Another copy, without volumes | It is removed first, so the goal that was restored counts |
| Another copy, with volumes | The node refuses. Submit the goal it was made from, and it is taken over |
| The copy of a job, for the same run | It is taken over with how it ended, so nothing runs twice |
| The copy of a job, for another run | It makes room once it has ended |

## Agent and proposal

An agent exposes an authenticated descriptor:

```text
id + role + declared capabilities
```

The kernel does not trust the descriptor's declared capability list as the
grant. It indexes its own policy grants by authenticated agent ID.

A proposal contains:

| Field | Meaning |
|---|---|
| `id` | Proposal identity |
| `agent_id` | Must equal the authenticated descriptor ID |
| `goal_id` | Must equal the evaluated goal |
| `based_on_revision` | Must equal the current world revision |
| `reasoning` | Audit explanation; never authorization or evidence |
| `actions` | Ordered, typed mutation plan |
| `expected_evidence` | Checks required after actions execute |

The default kernel allows at most eight actions per proposal. Action IDs must
be nonempty and unique within the proposal. Each evidence check must name a supported kind
and a nonempty target and expect `true` or `false`. Every `depends_on` ID must refer to
an earlier action that has already been simulated.

Every action is confined to its goal before its kind-specific validator runs: a
named `workload` must be the goal's, an allocation target must belong to the
goal's workload, a volume must be one the goal declares, and a
`create_allocation` target must be exactly `AllocationID(workload, replica)`.
An action on an existing allocation must also name the node that holds it.
The action is sent to the node it names, and a node that never held the
allocation could truthfully report it stopped while it keeps running elsewhere.

## Implemented actions

### `pull_image`

Required semantic fields: `id`, `kind`, `target`, `node`, and `image`.

Kernel rules:

- Node exists and is healthy.
- Image exactly matches the goal's pinned image.

Node behavior:

- An image that is on the node already, in full and unpacked, is used as it is. Its registry
  is not asked, because the digest in the name leaves nothing to ask for.
- Pull and unpack any other through containerd.
- Compare the pulled target digest with the requested digest.
- Return `image.present` evidence.

### `create_allocation`

Required semantic fields: `id`, `kind`, `target`, `workload`, `node`, `image`,
`replica`, `resources`, and `port` and `launch` when the goal has them. For a goal with `gpu` that and
`devices`, the names of the GPUs that this copy gets.

Kernel rules:

- Allocation does not already exist in the simulated world.
- Node is healthy and satisfies allowed-node and label constraints.
- Image is present on that node and equals the goal image.
- Workload, resource request, port, and launch settings equal the goal.
- Node has remaining capacity.
- `gpu` equals the goal, and `devices` are as many as it asks for, all of one kind, each once, and each in the
  inventory of the node. Nobody else has one of them, or all who do share it and what they take fits. Copies
  that a lost node may still run count, and so does what other goals are about to place.
- Replica index is within the goal's desired replica count.
- For a job, a run is due or going on, it still needs this replica, and `job`
  names its time, completions, retries and deadline.

Node behavior:

- Record the allocation durably: image, resources, port, and launch settings.
  The actions that follow add its volumes, secrets, and address to that record.
  For a workload with containers that is the whole `group`, and the evidence repeats
  its `digest`. The kernel compares both with the goal.
- Refuse GPUs that are not in its own `--gpus`, that no file on the host describes, or that another
  allocation of its own holds. The evidence repeats `devices`, and without them the copy is refused.
- Build no container. A container's mounts and namespace are fixed when it is
  built, and none of them exist yet.
- Return `allocation.created` evidence with the port and a fingerprint of the
  launch settings, which is what later shows that a goal has changed. The
  settings themselves are not in the evidence.

### `create_volume`, `attach_volume`, `detach_volume`

Volumes are explicit durable objects with a name, a home node, an owner, and a
generation. The thing that must not be lost has to be nameable independently of
the process using it.

Kernel rules:

- A volume is created on exactly one node. Creating the same name elsewhere
  would silently produce two divergent copies of what the operator thinks is one
  volume.
- A volume may be attached to one allocation at a time. Two processes writing
  one local filesystem is corruption, not scaling, so a workload declaring
  volumes is limited to a single replica.
- A job may read a volume that another goal declares, with `shared`. That is a mount
  and not an attachment: owner and generation stay as they are, the node mounts it
  read-only whatever the reference says, and it says in its evidence that it did so.
  No other action on that volume is authorized for the goal, not even to create it.
- A volume is attached only on the node holding its data. Local storage stays
  local.
- A volume is released only from a stopped allocation, and only by its current
  owner, also when the goal has changed and no longer names the volume. Detaching a running writer would pull storage out from under a live
  process.
- An allocation holding volumes cannot be deleted until it releases them, which
  would otherwise orphan the storage.
- Destroying a stateful allocation, other than an ended copy of a job, requires a
  granted `destroy-stateful` approval. Losing durable data is the one outcome reconciliation cannot undo.

### Ownership fencing

Every ownership change increments the volume's generation, and an allocation
records the generation it attached at. Starting requires those to match.

That is what makes a partition safe. A node that loses contact still believes it
owns its volume; if ownership moves on, the generation advances, and the stale
writer is refused when it tries to start. Releasing also advances the
generation, so a writer detached while unreachable cannot resume against the
generation it remembers.

A missing heartbeat is never treated as evidence that a writer stopped. Placement
proposes nothing for a workload whose data is unreachable rather than starting a
second copy elsewhere. Work without durable data is different; see
[`abandon_allocation`](#abandon_allocation).

### `snapshot_volume` and `restore_snapshot`

Snapshotting an attached volume is refused: a copy taken from a live writer may
be internally inconsistent, and an operator would later trust it for restore.
The volume must be quiesced first.

A snapshot is identified and checksummed. The checksum is what makes it a backup
rather than a guess, because it is the only way a restore can tell intact data
from rot. Snapshots are immutable: re-taking one under an existing id returns
the original rather than silently changing what a verified id refers to.

Restore rules:

- Only a snapshot this cluster took and verified may be restored, so an operator
  cannot name arbitrary content and have it written over data.
- The volume must be detached. Restoring over a live writer would replace the
  filesystem underneath a running process.
- A granted `restore-volume` approval is required. Restore overwrites durable
  data irreversibly, so like destruction it needs a separately authenticated
  decision.

Restore, backup, verification, transfer and adoption must identify a snapshot
and its exact nonempty recorded checksum. The kernel checks the observed
revision and the simulated plan. Successful evidence must return the same
snapshot and checksum. A failed verification can report an unreadable copy
without a checksum. A legacy verification without a checksum can be replayed
but establishes no verification time.

The node verifies the recorded checksum before overwriting anything, then stages
the restored copy and verifies it again before swapping it in. Restoring a
corrupt snapshot would destroy the only remaining copy and replace it with
something unusable, which is worse than the failure being restored from.

### `verify_backup`

A backup nobody has restored is a guess. `verify_backup` proves a snapshot is
recoverable by restoring it into scratch space, checksumming the result, and
discarding it.

It never touches the live volume, so it is safe to run on a schedule against a
volume in active use. A restore test that could damage the data it protects
would be worse than no test. Verification needs no approval, because it changes
nothing.

It sources the local snapshot when present and the off-host backup otherwise,
covering whichever copy a real recovery would use. A failure is evidence too: it
records the backup as not verified, with a reason, which is exactly what an
operator needs before depending on it. A success records when the backup was
proven recoverable.

The storage agent proposes re-verification for the volume whose last check is
most overdue, one at a time. `StaleBackups` reports which volumes are due.

### `prune_snapshots`

Snapshots accumulate without bound, and a full disk on a volume node is itself a
data-availability failure. `prune_snapshots` removes snapshots beyond a retention
count.

What is never pruned:

- The most recent `retain` snapshots.
- The last-known-good snapshot, which is the recovery point an operator reaches
  for.
- Any snapshot that has been backed up off-host, so its backup record does not
  dangle.
- The last snapshot standing, whatever retention says. A volume with no recovery
  point is the state pruning must never produce.

Retention below one is refused by the kernel, and the node applies the same
floor from what is on disk rather than trusting the controller's list. A volume
mid-move cannot be pruned, since the moving snapshot could be the one removed.

A dry run reports exactly what it would remove and changes nothing, which the
roadmap requires before a real prune. The preview matches the subsequent real
prune.

### `backup_snapshot`

A snapshot that exists only on its volume's own node does not survive the loss
of that node, which is the failure backups exist for. `backup_snapshot` ships a
verified snapshot to a store outside the node.

Rules:

- Only a snapshot already recorded and checksummed is shipped. The node
  re-verifies before sending, so a snapshot that rotted on local disk is not
  propagated as though it were good.
- The store must not live inside the volume root. A backup on the same disk as
  its data is lost with that disk, so the configuration is refused rather than
  discovered during an incident.
- A backup is as immutable as the snapshot it holds.

When a restore names a snapshot whose local copy is gone, the node fetches it
from the backup store and verifies it exactly as it would a local one. Restore
evidence records which source was used, because after an incident an operator
needs to know whether recovery came from local state or off-host backup.

### `mount_secret`

Required semantic fields: `id`, `kind`, `target`, `workload`, `node`, and
`secret`.

Kernel rules:

- Allocation exists and is still in `created` phase. Credentials must be in
  place before the process starts.
- The reference must be one the goal declared, exactly: name, version, mount path,
  key and variables. An agent cannot mount material the operator did not authorize for
  this workload, cannot take more from the same file, and cannot substitute a different
  version.

Node behavior:

- Take the encrypted file that comes along with the action, if its digest is the version
  that the action names, and keep it for the time after a reboot. The file is not part of
  the signed action, and not of the event log.
- Decrypt it with sops and the node's age key, or a sealed one with the node's identity
  key. sops runs without a network, and with nothing in its environment but that key.
- Write it to a tmpfs directory and bind it read-only into the container. The
  file is readable by any uid, because an image that does not run as root could
  not read it otherwise. The directory above it is open to root alone, so no
  other user of the host gets to the file.
- Return the existing mount as an idempotent repeat rather than re-fetching.
- Return `secret.mounted` evidence carrying name, version, and as `mounted_at` the path
  inside the container and the key, or the names of the variables.

The action carries a reference, never material, so a proposal remains safe to
log in full and to show a model. A workload cannot start until every declared
secret is mounted at the declared version and path; rotating a secret means
changing the goal, which registers as drift and replaces the copies one at a
time.

Releasing happens as part of `delete_allocation`, because a deleted workload
must not leave credentials readable on the node.

### `attach_network`

Required semantic fields: `id`, `kind`, `target`, `workload`, and `node`.

Kernel rules:

- Allocation exists and is still in `created` phase. Attaching after start would
  leave the container running in the wrong namespace.
- Workload equals the allocation's workload.

Node behavior:

- Create the allocation's network namespace with a working loopback, then run
  the configured CNI plugins in order to give it an interface and an address.
- Return the existing attachment as an idempotent repeat rather than creating a
  second namespace, which would strand the first. This holds after a restart of
  the node process too.
- Clear what an interrupted attach left before trying again, and leave nothing
  behind when a plugin fails.
- Reject an empty or malformed address rather than recording it.
- Return `network.attached` evidence carrying the address and namespace.

Each node owns a local allocation subnet and assigns addresses without
coordinating with any other node. Cross-node traffic goes through service
gateways rather than depending on cluster-wide address transparency, so
assignment never needs consensus.

Detachment is not a separately proposed action. It happens as part of
`delete_allocation`, because a deleted allocation must never leave a namespace
or address behind, and an agent could forget to propose the teardown.

### `start_allocation`

Required semantic fields: `id`, `kind`, `target`, and `workload`.

Kernel rules:

- Allocation exists in `created` phase.
- The allocation must already have an address, also without a port. Starting
  first would leave it unreachable, and a job or an agent that serves nothing
  would have no way to reach what it works with.
- Workload equals both the goal and allocation workload.
- Proposal declares an `allocation_ready` check for the target, `agent_ready` for
  an agent, or `job_started` for a job.
- A copy of a job belongs to a run that is going on.

Node behavior:

- For a job, record the attempt before starting anything. A second start of the
  same copy starts nothing.
- Read the allocation's record and check that everything in it is in place: the
  network, each volume, each secret, each file. Refuse to
  start when something is missing. A workload that runs without its volume
  writes its data into a container that will be deleted.
- Build the container from that record and start it. A container left by an
  earlier attempt is kept when its spec is the same and replaced when it is
  not. One a4s does not own is refused.
- Clear a task that has exited, or was never started, and start a new one.
- Return the existing running task as an idempotent repeat.
- Return `allocation.running`, which is not readiness evidence.

A node repeats exactly this without the server when a task has exited, when a
container is gone, and for every allocation after a reboot. It asks for the
address the allocation had before and fails if it cannot get it, because routes,
service names and firewall rules all hold the old one.

No executor returns readiness. The memory executor reports `allocation.running`
exactly as the real node does; an independent prober supplies
`allocation.ready`. See "Evidence and projection" below.

### `stop_allocation`

Required semantic fields: `id`, `kind`, `target`, and `workload`.

Kernel rules:

- Allocation exists and is in the `running` phase.
- Workload equals the allocation's workload.
- Stopping a ready allocation must leave at least the availability floor of
  ready replicas serving. The floor is the goal's replica count minus one, or
  zero for a single replica.
- The only ready copy of a service that can be updated beside itself is not
  stopped while a new copy is there, or could be placed. See
  [updating a single copy](#updating-a-single-copy).
- While another copy serves, no copy is stopped before every reachable gateway and
  resolver was given the current ones, and one that serves has to be left out of
  those. See [updating several copies](#updating-several-copies).
- Not to know is no reason to stop. While the last measurement of any copy that served
  has run out, for instance because a slow action kept everybody waiting, no copy is
  stopped until it was measured again.
- With fewer copies serving than the availability floor, and never fewer than one, a
  copy that does not serve stays while a new one is starting. It also stays for 30
  seconds after it was first measured not to serve, in case it missed just that one.

Availability is counted across every replica currently serving the workload,
whatever image it runs. Counting only replicas matching the goal's new image
would read as zero availability at the start of every rollout.

A copy of a job has no floor. It may be stopped only when its run is over or
replaced.

The kernel applies this floor independently of the proposing agent. An agent
that respects its own budget is convenient; an agent that cannot exceed the
budget is a safety property.

#### Updating a single copy

A service with one replica has no other copy to answer while it is replaced. So
the new version is first started beside it as a stand-in, `NAME-1`:

1. The stand-in is created as soon as the running copy no longer matches the
   goal. The kernel admits one, only while it is needed, and prefers the node the
   copy runs on.
2. Once it is measured ready, routes and names lead to it alone. One with an
   image [on trial](apps.md#updates-from-an-image-registry) has to stay
   ready for a minute first, or for half the trial if that is shorter.
3. `NAME-0` is stopped and created again in the new version.
4. Once that one is ready, routes and names lead back to it, and the stand-in is
   removed. The goal is met only then.

`max_per_domain` does not count for such a workload. It has nothing to be spread from,
and the stand-in may have to run beside it.

A version that never becomes ready, or whose image cannot be fetched, stops at the
first step, and the old one keeps serving. If the goal changes again after the
second step, the stand-in keeps serving until the newest version does. But if its
image failed on trial, or only `NAME-0` runs the one the goal names now, it is
`NAME-0` that keeps serving.

The copy is stopped first, with a gap, when no node has room for a second one or a
cluster ceiling forbids it, and for a workload that has durable data, is an agent,
or sets `node_loss` to `wait`. A workload that must never run twice at once needs
that setting. If the new version would fit nowhere even then, nothing is stopped.

#### Updating several copies

With two replicas or more nothing is started in addition. One replica is replaced
after the other, and each time in this order:

1. As soon as enough others are measured ready to keep the availability floor, the
   replica that is next is left out of the route and of the names. The ones that are
   ready are all in there, also one that was replaced a moment ago.
2. Once the gateways and resolvers in reach were given that, it is stopped and created
   again in the new version.

If one of the others fails between the two steps, requests go to the replica again. It
also keeps them while it cannot be stopped: a stateful one without an approval, after
a version that crashed, or when no node could filter its successor. A node that is
being emptied gives up its copies in the same order.

#### Holding a canary

A goal with a `canary` replaces its copies in steps when its image changes. Other
changes, such as settings or files, are rolled out without one.

- A step of `s` percent runs on that share of the replicas, rounded up. At least one
  replica stays on the old version until the last step.
- A step begins once its copies are ready and the hold of the step before is over. Only
  after its own `hold_for` is the next old copy replaced. With the steps 10, 50 and 100
  that makes two holds.
- The kernel refuses to stop an old copy before that, whoever proposes it. The goal
  counts as held back until a given time, not as stuck.
- A new copy that is found not to serve starts its hold again, and nothing else is
  replaced meanwhile. A time in which nobody measured does not count and takes nothing
  back, unless it is five minutes or more.
- Not held are copies on a node an operator cordons, copies beyond the replica count, and
  copies that do not serve while the service is short of ready ones.
- Neither is the way back: to the version whose copies were created first, or to the
  image of an approved rollback. That one gets as many requests as its copies can carry,
  at once.

The share is that of the step, with one limit. A copy is not given more than it would get
with one replica missing. So the new version gets more than its step when too few old
copies are left for the rest, such as between two steps, and less while it has too few.

Node behavior:

- Signal the task, wait up to the kill deadline, then kill it.
- Report the observed exit code and whether a kill was required.
- Clear local running intent, so the supervisor stops restarting it.
- An already-absent task is reported as `already_gone` rather than an error.

### `delete_allocation`

Required semantic fields: `id`, `kind`, `target`, and `workload`.

Kernel rules:

- Allocation exists and is not running. Stop is a required prior step, so a
  workload is never destroyed without the operator observing it stop.
- Workload equals the allocation's workload.
- Attaching a volume marks the allocation stateful. This survives detach,
  so deletion still requires `destroy-stateful` approval.
- The rollout agent proposes stop, detach and delete as one plan. A plan is
  authorized as a whole, so without that approval nothing is stopped and the
  old version keeps running. The volume itself is never deleted, and the
  replacement attaches it again.

Node behavior:

- Refuse to delete a container a4s does not own.
- Remove the container and its snapshot, and the files the node wrote for it.
- Succeed when the container is already absent, so a replayed delete is safe.
- Forget local desired state for the allocation.

Deletion releases the node capacity that creation charged.

### `abandon_allocation`

Required semantic fields: `id`, `kind`, `target`, `workload`, and `node`.

Stops counting on a replica whose node is lost, so that placement can start
another. The control plane settles it without reaching the node, and remembers
the copy under `abandoned`.

Kernel rules:

- The node holds the allocation, is cordoned, and has been out of contact for at
  least five minutes.
- The allocation has no unexpired readiness measurement.
- The workload has no durable data and does not set `node_loss` to `wait`.
- Some node is answering, and the silent ones are not both more than two and at
  least 55 percent of the inventory. Nodes the operator removed are not counted.
- A replacement fits on another node now, beside those of other replicas given up
  on and not replaced yet, unless the goal no longer wants the replica.

The replacement carries the same allocation id. It is never created on a node
that still holds an abandoned copy of that id. An abandoned copy counts toward
the cluster ceilings until it is removed or its node leaves the inventory, and it
protects its image from collection.

### `reclaim_allocation`

Required semantic fields: `id`, `kind`, `target`, `workload`, and `node`.

Counts an abandoned copy again. The control plane settles it without reaching the
node, and the replica is not ready until it is measured.

Kernel rules:

- The node is answering and holds an abandoned copy of the allocation.
- Nothing replaced it, and the goal still wants the replica.

### `remove_abandoned`

Required semantic fields: `id`, `kind`, `target`, `workload`, and `node`.

Stops and deletes an abandoned copy on the node that holds it. The action names
the node because the replacement has the same id.

Kernel rules:

- The node is answering and holds an abandoned copy of the allocation.
- The replacement is on another node and ready, or the goal no longer wants the
  replica.

Node behavior is that of `stop_allocation` followed by `delete_allocation`. Both
succeed when there is nothing left to do, so a replay is safe.

### `publish_route`

Required semantic fields: `id`, `kind`, `target`, `workload`, `node`, `port`,
`exposure`, and `route`, which lists the copies to forward to.

Kernel rules:

- Goal requests the exact route, and `node` is the one it names, if it names one. While
  that one cannot serve, the gateway that did so far is kept up to date.
- Workload equals the goal workload, and no other workload has the host.
- `route` names exactly the copies that are ready and that node reaches. The kernel
  works the list out again and never takes it from the proposal.
- At least one of them is on that node, or on one that was told to let its gateway in.
- Every desired allocation is ready, for a route that is not served yet. One that
  is served is brought up to date with whatever is ready.
- Public exposure has a granted `public-route` approval. Giving a gateway that
  serves the route already the new addresses needs none. Taking a `login` away does.
- Proposal declares a `route_reachable` check for the host.

Node behavior:

- Refuse an address this node did not hand out itself.
- Hand the gateway a complete snapshot of all routes rather than an incremental
  edit, and keep the previous one if the gateway refuses it. The router owns this
  action, separately from the container runtime.
- Keep the routes in `--route-state`, so that they can be given back to a gateway
  that restarted, without the server.
- Return `route.published` with the fingerprint of what the gateway was given.

That a gateway accepted a route says nothing about whether it answers. The
`route_reachable` check has the node make a request for the host through its own
gateway, the way a client would, with the certificate checked for a public name.
Any answer below 500 counts. The measurement expires like readiness does.

### `remove_route`

Required semantic fields: `id`, `kind`, `target`, `workload`, and `node`.

It is proposed when a goal no longer asks for the host, and for a node that still
serves a route which has moved to another one. The kernel refuses it for a route
the goal still asks for and for a host of another workload. Withdrawing a goal
does not remove its route, and removing one does.

### `begin_init_step` and `start_init_step`

One attempt at an [init step](#init-steps). `init` names the `step` and the `attempt`, and says
whether it may run again (`again`) and which version of the steps it is for (`steps`). The kernel
works all of that out again.

`begin_init_step` is settled by the control plane and writes the attempt down. `start_init_step`
goes to the node. Both need the copy to have everything that a start needs. The node records the
attempt before it starts the process and answers `init.started`, also when it is asked again. How
the attempt goes is asked with a readiness probe of the kind `init`.

### `restart_allocation`

Stops the process of a copy that runs and does not serve, and starts it again in the same
place, with the same network, address, volumes and secrets.

Kernel rules:

- The allocation exists, runs, belongs to a service and is what the goal asks for now.
- It has been measured not to serve for longer than its goal allows, and the last such
  measurement is less than 30 seconds old.
- Its node answers, and something else on that node serves, if there is anything else.
- It was restarted fewer than two times since it last served for ten minutes.
- No failure backoff is active, and the disruption budget has room.
- The goal is not being taken away, and the action names the copy that is there by its
  [uid](#copies).

The evidence is `allocation.restarted`. After three times that the node could not carry it out,
it is not tried any more until the copy has served again or the goal is changed, and the goal
says why. An action that never reached the node does not count. It counts as a repair and as a disruption, and takes
back what was known about the readiness of the process before. If the node stops the process and
cannot start it, its supervisor does so with the next pass.

### Copies that run and do not serve

A process that ends is started again by its node. One that hangs is not, because it runs. The
remediation agent goes through these steps, each after the one before had time to work:

1. The gateway leaves the copy out, as soon as it is measured not to serve.
2. The copy is restarted in place, two times at most.
3. A copy without data of its own is stopped and deleted, and placement starts another.
4. Nothing more is tried. The goal says what was measured, and `a4s_goal_escalated` is 1.

| `health` field | Rule |
|---|---|
| `startup` | How long a copy may take after its start. 3 minutes unless set |
| `unhealthy` | How long one that has served may go without. 1 minute unless set |
| `restart` | `never` for a workload that must not be restarted for this |

The time starts when the copy counts as not ready. With `failures` under the `ready` of a
container that is after so many probes in a row, and the wait comes on top of that. All
containers of a copy are restarted together. After a node was away it starts again, because
everything there may have been started again.

A workload with volumes or a database engine has 10 minutes for both, because one that crashed
reads its journal before it answers. An image that has never served here is restarted once.
After that its rollout has failed, which asks for a [rollback](apps.md#going-back-to-the-image-from-before)
or ends its trial.

## Current capability grants

| Agent ID | Granted actions |
|---|---|
| `placement-agent` | `pull_image`, `create_allocation`, `create_volume`, `attach_volume`, `mount_secret`, `attach_network`, `grant_tools`, `begin_init_step`, `start_init_step`, `start_allocation` |
| `network-agent` | `publish_route`, `remove_route`, `apply_policy`, `publish_zone` |
| `rollout-agent` | `stop_allocation`, `delete_allocation`, `detach_volume`, `drain_allocation` |
| `remediation-agent` | `cordon_node`, `uncordon_node`, `abandon_allocation`, `reclaim_allocation`, `restart_allocation`, `stop_allocation`, `delete_allocation` |
| `cleanup-agent` | `remove_abandoned` |
| `storage-agent` | `snapshot_volume`, `database_backup`, `backup_snapshot`, `restore_snapshot`, `quiesce_volume`, `transfer_volume`, `adopt_volume`, `prune_snapshots`, `verify_backup`, `collect_images` |

These are kernel grants. The server does not register the storage agent.
The rollout agent does not currently propose a volume detach.

An agent cannot acquire another action by returning it in its descriptor or
proposal.

The storage agent may protect and recover data but may not place or start
workloads. Backup authority and execution authority stay in separate capability
sets, so an agent that can restore data cannot also run something against it.

The rollout agent may retire an allocation but may not create one. Replacement
is placement's job, which keeps destruction and creation in separate capability
sets: an agent that can only destroy cannot quietly replace a workload with
something else.

The remediation agent may lift only a cordon the control plane placed, and only
once the node answers and holds no abandoned copies. Cordoning a node again does
not change whose cordon it is. The cleanup agent can reach
abandoned copies and nothing else, so it cannot touch a replica that counts.

## Reconciliation sequence

![In the local-model simulation the kernel approves a policy change before placement. The node starts the model with the models volume, a probe records readiness, and the service name is published. The goal is met at revision 10.](assets/reconciliation.svg)

Placement intentionally proposes no more than two missing replicas per world
revision, and no more than the eight actions a proposal may hold. That keeps each
mutation batch small and forces re-observation before the next replica. A replica
that was created and never started is finished where it is, starting from the step
it got to. That covers a node that dropped out half way and a replica that needs
more steps than one proposal holds.

A plan is authorized as a whole, and carrying it out takes time, minutes if it
pulls an image. So before each further action the same rules are applied again to
the world as it is by then. If a node was cordoned, an approval revoked, or the
goal changed or withdrawn, the rest of the plan is not carried out, and the next
plan starts from what was done. An action already sent is finished.

An update retires replicas one at a time. One that is not serving goes first and
needs no availability budget. Replicas beyond the count a goal asks for are
retired the same way.

An action that a node refuses or does not answer is held back for 15 seconds, and
for twice as long after each failure in a row, up to ten minutes. This is kept in
memory. A restart, or submitting a changed goal, tries again at once.

### Several goals at a time

Goals are driven beside each other, by two sets of workers. One takes what cannot wait: copies
that are missing, jobs that are due, and measuring what runs. The other takes changes that
somebody asked for, which may begin with an image that takes an hour to arrive. Images that hang
occupy places in the second set only.

Only one goal decides at a time. Whether there is room, and how many copies may be stopped,
depends on the other goals, so a goal holds the turn while it proposes, is authorized and
changes something. It gives the turn away while it pulls an image, starts a copy, moves data or
measures. The room for a copy whose image is still on its way is kept for it. Creating, stopping
and deleting a copy, and everything about routes, names and rules,
keep the turn, for as long as the node takes to answer. What was found in the meantime counts
afterwards: each further action is checked against the world as it is by then.

A goal may be driven for `--goal-deadline`. Then it makes room and starts over. An image pull is
given up at that point, and goes on from what is there already.

The remediation and cleanup agents do upkeep: they are asked even when the goal
is met, because draining a node or removing an abandoned copy is not something a
goal can ask for. The other agents are asked about a met goal only after upkeep
changed something in the same round.

## Evidence and projection

Evidence is the only input that advances the world. An action never mutates the
projection directly: an executor performs a host mutation and reports what it
observed, and `control.Project` independently interprets that evidence. A
faulty or adversarial executor can therefore only report evidence, never assert
world state.

Before anything is projected, the engine admits it against a default-deny
table. Executor evidence must be a kind the dispatched action produces, about
the target that action named; probe evidence must be the measurement its check
asked for, about the checked target and from the node that holds it now, so an
abandoned copy cannot vouch for its replacement. Evidence that names a copy by its uid
must name the one that was meant. `approval.*`, `diagnosis.recorded`, `goal.status`, and
`node.reachable`/`node.unreachable` appear in neither table, so they enter the
log only through the server's own verified paths. Refused evidence blocks the
goal and is recorded.

Node-reported values are bounded before use: `network.attached` must observe an
IPv4 address, stored canonically; `agent.tools_granted` counts are limited to
0 through the tool-grant maximum; `agent.spent` takes the larger reading in each
dimension independently; and dry-run `volume.snapshots_pruned` and
`images.collected` evidence changes nothing. A dry-run `policy.applied` never
counts as an enforced policy.

`Project` is pure and idempotent. It never mutates its input world, and applying
the same evidence twice yields the same result. That property is what makes
action replay safe after a node crashes between host mutation and recording the
result: the replayed action produces the same evidence, which projects to the
same state instead of double-counting capacity.

Implemented evidence kinds:

| Kind | Produced by | Effect on the world |
|---|---|---|
| `image.present` | Executor | Marks the image present on the observed node |
| `volume.created` | Volumes | Records a durable volume and its home node |
| `volume.attached` | Volumes | Assigns ownership and advances the generation |
| `volume.detached` | Volumes | Releases ownership and advances the generation |
| `volume.snapshotted` | Volumes | Records a verified snapshot id and checksum |
| `volume.backed_up` | Volumes | Records that a snapshot reached off-host storage |
| `volume.quiesced` | Volumes | Opens a handoff; the writer has stopped |
| `volume.transferred` | Volumes | The target proved it holds the snapshot |
| `volume.adopted` | Volumes | Ownership moved and the generation advanced |
| `volume.snapshots_pruned` | Volumes | Records which snapshots were removed |
| `volume.backup_verified` | Volumes | Records whether a backup was proven recoverable |
| `database.backed_up` | Databases | Records a consistent engine backup as a recovery point |
| `secret.mounted` | Secrets | Records the mounted secret version, never the material |
| `network.attached` | Network | Records the allocation's own address |
| `network.detached` | Network | Clears the address on teardown |
| `allocation.created` | Executor | Creates the allocation and charges node capacity once |
| `allocation.running` | Executor or supervisor | Moves the allocation to `running`; never sets readiness |
| `allocation.ready` | Prober | Sets readiness on an allocation already observed running |
| `allocation.stopped` | Executor | Moves to `stopped` and clears readiness |
| `allocation.failed` | Supervisor | Records exit code and restart count; clears readiness |
| `allocation.deleted` | Executor | Removes the allocation and releases its capacity once |
| `allocation.abandoned` | Control plane | Stops counting the replica and remembers the copy, which keeps its node's capacity charged |
| `allocation.reclaimed` | Control plane | Counts an abandoned copy again, not ready until measured |
| `abandoned.removed` | Executor | Forgets the abandoned copy and releases its capacity once |
| `node.cordoned` | Control plane or operator | Stops new placement; records whether the cordon was automatic |
| `node.uncordoned` | Control plane or operator | Returns the node to placement |
| `node.reachable` / `node.unreachable` | Server | Records whether the node has a session, and since when it has not. A new session also makes what the node had installed unverified, and carries as `identity` the key the node proved to hold |
| `zone.published` | Resolver | Records the fingerprint of the names a node serves, or that it serves none. An answer with another fingerprint than the one sent is refused |
| `policy.applied` | Firewall | Records the fingerprint of the policy in force, or that the node has no firewall or only rehearses it |
| `job.observed` | Prober | Records how a copy of a job ended, once it has, and counts it towards its run |
| `route.published` | Router | Records what a gateway was given for a host. Whether it answers is not known yet |
| `route.reachable` | Prober | Records whether a request through the gateway was answered, with an expiry |
| `route.removed` | Router | Removes the route from the node that served it |
| `agent.tools_granted` | Agents | Records that an envelope was installed, and its size only |
| `agent.ready` | Prober | Sets readiness from provider reachability and remaining budget |
| `agent.spent` | Node runtime | Records consumed budget; never decreases |
| `agent.draining` | Agents | The instance stopped accepting work but still holds a task |
| `allocation.drained` | Agents | The instance released its task and is safe to stop |
| `queue.observed` | Queue | Records measured depth and in-flight count with an observation time |
| `provider.reachable` | Provider monitor | Records measured egress to a model provider, with an expiry and failure detail |
| `init.intended` | Control plane | Records that an attempt at an init step is about to be made |
| `init.started` | Executor | The node has started the attempt, or had before |
| `init.observed` | Prober | Records how an attempt ended: `succeeded`, `failed`, `unknown`, or `waiting` if the node never started it |
| `allocation.superseded` | Server, from a prober's answer | Drops a copy that is gone because its node has another one in the slot; charges no disruption |
| `goal.status` | Server | Records the conditions of a goal; authorizes nothing and does not advance the revision |
| `diagnosis.recorded` | Diagnoser | Attributes an explanation to the model and template that produced it; changes no state and does not advance the revision |
| `approval.granted` | Operator | Records a signature-verified operator decision, with scope, issuer, and expiry |
| `approval.revoked` | Operator | Withdraws a grant before expiry; the record is kept so review can distinguish withdrawn from never-issued |

Readiness evidence carries `observed_at` and `expires_at`. An expired readiness
observation stops satisfying a goal, because a service that was healthy when
measured is not necessarily healthy now. State-change evidence such as
`allocation.created` does not expire.

The separation between `allocation.running` and `allocation.ready` is a
security boundary, not a naming detail. The component that started a container
is not permitted to declare that container healthy.

When a fresh positive measurement extends readiness and at most half its
TTL remains, reconciliation renews it. While a workload runs more than one
version the renewal is recorded, which keeps `ReadySince` continuous across long
canary holds and across a restart. Otherwise only the expiry in the live
projection moves, without a record or a new revision, and a restarted server
measures every goal's workloads before it acts on any. A gap through expiry
moves `ReadySince` on by its length. One of five minutes or more, or a measurement
that finds the copy down, starts it again.
Canary endpoint weights are relative integers. Both version groups scale by
the same factor when a share is smaller than its endpoint count.

Readiness is supplied by a `MeasuredProber` over a `ReadinessObserver`. On a
node that observer performs a real process, TCP, or HTTP measurement, and it
reports readiness only from a measurement that actually succeeded. A probe that
cannot complete yields no evidence rather than a false negative, because "could
not measure" and "measured as unhealthy" are different facts.

Every readiness observation carries `observed_at` and `expires_at`. Once an
observation expires the allocation stops counting as ready, so a dead workload
cannot keep satisfying a goal on the strength of an old measurement.

An image observed serving is recorded as that workload's known-good version. A
rollout that is later observed failing surfaces that digest as the rollback
target, so a rollback always names a version this cluster actually saw working.
Applying it changes what the operator asked for, so the goal blocks with the
evidence rather than an agent quietly running a different version.

Rollback grants must name both pinned images. The server checks the signed
subject against the submitted goal. The operator CLI and server record the
workload with the grant and validate the target against its known-good
image before append. Replay checks that same observation in event order.
Older approvals and scenario inputs require the target to match the current
known-good image. A grant missing either version cannot trigger a rollback.

Planning and execution use the same approved image. A goal can include
`workload.rollback_attestation` for that image. If image signatures are
required, the kernel checks this attestation before retiring any replica.
A supplied rollback attestation is verified even when signatures are optional.

## Events

Every event contains `sequence`, UTC `at`, `type`, `actor`, `goal_id`, current
`world_revision`, and `message`. Proposal, action, and evidence fields appear
when applicable.

Implemented event types:

| Event | Meaning |
|---|---|
| `goal.submitted` | A goal was accepted; carries the document, its `generation` and its source. From `updater`, with the kind `image.updated`, `image.kept` or `image.undone`, it is the server's own step for a goal with `update` |
| `goal.leaving` | A goal's file is gone from the repository, or an operator removed the goal. Its route and copies are being taken away |
| `goal.withdrawn` | An operator stopped a goal being driven. With the kind `removed`, nothing is left of one that was leaving |
| `goal.accepted` | Evaluation began for an accepted goal |
| `epoch.started` | Another controller goes on with this history. See [controller epochs](#controller-epochs) |
| `source.applied` | The commit of the repository whose goals were applied |
| `source.accepted` | An operator agreed to a commit that does not follow the last one |
| `proposal.created` | An agent produced a nonempty proposal |
| `proposal.approved` | The kernel authorized the whole proposal |
| `proposal.denied` | Agent error or deterministic authorization denial |
| `action.dispatched` | Mutation intent was durably recorded before execution |
| `action.completed` | Executor returned evidence successfully |
| `observation.recorded` | A prober produced evidence independently of the executor |
| `goal.achieved` | Current world satisfies the goal query |
| `goal.blocked` | Execution, evidence, progress, or round budget failed |

The file event store wraps each event in a record containing `previous_hash`
and `hash`. The first record has no prior hash.

## Signed node envelope

The current envelope version is integer `1` and is independent of the goal API
version.

```json
{
  "envelope": {
    "version": 1,
    "id": "envelope-123",
    "node_id": "edge-1",
    "goal_id": "web-public",
    "proposal_id": "placement-agent-r7",
    "world_revision": 7,
    "lease_id": "lease-123",
    "idempotency_key": "web-0-start-v1",
    "issued_at": "2026-07-22T12:00:00Z",
    "expires_at": "2026-07-22T12:00:30Z",
    "action": {}
  },
  "key_id": "control-1",
  "signature": "<unpadded base64>"
}
```

The signature is Ed25519 over the exact bytes of the `envelope` member as
transmitted, encoded with unpadded standard base64.

The verifier authenticates the received bytes and only then decodes them. It
never re-serializes a decoded struct to reconstruct the signed payload, because
that would authenticate the verifier's own encoding rather than the sender's:
any payload that decoded to an equivalent struct would pass, and the signature
would silently depend on encoder stability across Go versions, field additions,
and languages. Verifying the received bytes removes that dependency, so a
cross-language signer only needs to reproduce bytes, not Go's encoder.

Decoding rejects unknown fields and trailing content, so a node never executes
an envelope it did not fully understand.

Envelope validation requires:

- Version 1.
- Nonempty envelope, node, goal, proposal, lease, and idempotency identities.
- Expiry after issue time and no more than five minutes later.
- Action node either empty or equal to envelope node.
- Runtime clock no earlier than thirty seconds before issue time.
- Runtime clock strictly before expiry.
- Known local key ID and valid signature.

`lease_id` is issued by the kernel's lease manager, which claims every target a
proposal will mutate before the first mutation and releases them when the plan
finishes. Revision binding alone is not sufficient: two proposals built against
the same revision are both non-stale, and the second would still execute against
state the first has begun changing.

Leases expire, so a controller that dies mid-plan does not block its targets
permanently. Acquisition is all-or-nothing, so a proposal cannot hold part of a
plan while another holds the rest.

The node keeps a local backstop that refuses an envelope contradicting a live
lease it already accepted for the same target. That catches a controller which
lost track of its own leases; it does not replace kernel-side exclusion. One
other lease is accepted before the first expires: that of the same goal, for a
plan built on a newer world revision. Such a plan was made after the earlier one
ended. A newer `publish_zone` or `apply_policy` is accepted from any goal,
because names and rules are computed from all of them. Any other plan of another
goal, and any plan built on the same or an older revision, is refused.

## Dispatch response

The node emits exactly one response per received envelope. A rejected or failed
action does not terminate the node.

Success:

```json
{
  "envelope_id": "envelope-123",
  "result": {
    "envelope_digest": "<hex sha256 of the authorized work>",
    "evidence": {
      "kind": "allocation.running",
      "target": "web-0",
      "observed": {
        "pid": "1234",
        "already_running": "false"
      }
    }
  }
}
```

Failure:

```json
{
  "envelope_id": "envelope-123",
  "error": "action envelope expired"
}
```

`envelope_id` on a failure response is read from unauthenticated input and is
reported only to correlate the failure. It must not be treated as trustworthy.

Each direction carries one JSON value per line, up to 4 MiB excluding the
line terminator. This limit applies to a whole message across encrypted
records and to the stdin harness. Malformed, oversized or multi-value frames
end the exchange. A rejected action inside a valid frame gets an error reply.

Repeating the same idempotency key for the same work returns the stored result
without invoking the runtime. Reusing the key for different work is rejected.

The ledger compares a digest of the *authorized work* — node, goal, proposal,
idempotency key, and action — not of the whole envelope. A controller that
retries after a timeout issues a fresh envelope with new issue and expiry times
and a new envelope ID, but it is requesting the same work. Comparing whole
envelopes would reject that honest retry while providing no additional
protection, since the signature already covers the envelope.

## Versioning policy

Until a stable release:

- Additive JSON changes require explicit defaults and tests.
- Removing, renaming, or changing field meaning requires a new API or envelope
  version.
- New actions require kernel policy, simulation, real executor behavior,
  evidence semantics, capability grants, security review, and tests together.
- Unknown fields remain rejected to prevent silent policy bypass.
- Do not infer authority from a newer field when an older node cannot validate
  it.

No compatibility guarantee exists for v1alpha1 yet. Record deliberate breaking
changes in `CHANGELOG.md` and an architectural decision record when they alter
the trust model.

## Node enrollment

A node connects to the server and proves its identity before receiving any
capability:

![Node A sends its ID and a fresh ephemeral key. The server signs first. The node checks that signature and signs a proof. The server checks the proof against the enrolled key for node-a before it accepts the connection.](assets/enrollment.svg)

This is version 2. The server goes first: its signature covers the node ID, the nonce, both
ephemeral keys, the name of its key and its epoch. The node's ephemeral key is new for every
connection, so a recorded challenge proves nothing for another one. The node signs the same
and what it adds. Each signature says which side it is from.

A server also takes version 1, in which it proves nothing, so that it can be upgraded before
its nodes. A node offers version 2 only. It never falls back, because whoever sits on the path
could ask for that.

Rules:

- The server learns which node it is talking to by verification, never by
  assertion. A `hello` is a claim; only the proof establishes identity.
- The proof must name the same node ID as the hello, so a peer cannot claim one
  identity and prove another.
- A node absent from the server's enrolled key set cannot connect.
- Refusals are generic on the wire. An unenrolled prober cannot distinguish
  "unknown node" from "bad signature" and so cannot enumerate node identities.
  The server log records the specific cause.
- The node goes on only with a server that has signed this connection with a
  key the node trusts already. Individual actions carry a signature as well.
- A reconnecting node replaces its prior session, and the stale connection is
  closed rather than left able to receive capabilities.
- A session of version 2 carries several exchanges at a time, told apart by
  their envelope. The node measures and pulls images beside everything else, and
  changes copies one after another. The server sends one change at a time, and signs
  it when its turn has come. It can take an image pull back.
- To a node of version 1 the server sends one action at a time, without the fields
  that such a node does not know. What needs one of them is refused.
- A session ends if the node does not answer within the limit for that kind of
  action (30 seconds for a probe, 35 minutes for operations that move data, 2
  minutes otherwise), or if a reply arrives that nothing asked for. An image
  that does not arrive in time is given up, and the session stays. An action
  whose answer was lost is retried under the same idempotency key, which names
  the epoch, the goal, the proposal and the action.
- The node reconnects after its session ends or enrollment is refused, waiting
  up to 1 second at first and never more than 30.

Enrollment establishes who both sides are and agrees the keys for an encrypted
channel. Each side reads at most 16 KiB during the handshake.

### Controller epochs

A backup that is restored elsewhere, or a standby that is promoted, has the same
history, the same key and the same nodes as the controller it replaces. That one
may only have been cut off, and come back.

So whoever takes control over starts a new epoch, as an event in the history:
`a4s recovery restore`, `a4s restore`, `a4s takeover` and the promotion in the
server package do. An epoch is a number and 128 random bits. The server names it
in the handshake. A node keeps the latest one it has served in
`--controller-state`, before it carries out anything for it, and refuses

- every epoch with a lower number, and
- another one with the same number, which is what a second restore of the same
  backup looks like.

The node tells such a server which epoch it serves, and signs that. The server then
stops acting, on every node, and says so. **One thing remains:** a controller learns
of its successor only from a node that has met both. A node that only the old one
can reach still obeys the old one. Stop it if you can.

## Operator introspection

Three read-only capabilities fall out of recording reasoning and authorization
alongside mutation. None of them can change anything.

### Explanation

`Explain` reconstructs the causal chain for one target. Relevance is transitive:
an event matters if it names the target, or if it belongs to a proposal that
acted on the target. That second hop recovers the agent's reasoning and the
kernel's authorization, which name the proposal rather than the target.

A reconciliation loop that stores only desired and observed state cannot answer
"why does this exist" after the fact, because the decision was never durable.
Here it is.

Derived outcomes:

| State | Meaning |
|---|---|
| `serving` | Last observed ready or reachable |
| `pending` | Work dispatched with no completing evidence; the crash window |
| `failed` | Last decisive event was a failure or blockage |
| `removed` | Deliberately stopped or deleted |
| `unknown` | No decisive outcome recorded |

### Planning

`DryRun` reports what reconciliation would do without touching anything. It runs
the real agents and the real kernel against a cloned world, so a plan cannot
disagree with execution through drift between two code paths.

Simulation optimistically assumes a started allocation becomes ready, because
the kernel must be able to authorize a whole plan before its first mutation.
Anything planned after that assumption is marked contingent. Publishing a route
depends on a probe measuring the workload as ready, and a plan that promised the
route unconditionally would be lying about what it knows.

### Diagnosis

`Diagnoser` turns recorded history into an explanation of why a goal is not
converging. Findings are ordered most-specific first, and an action dispatched
without a completion is reported before anything else, because it is the only
finding implying the recorded world may disagree with the host.

A blockage often reports only that no agent could act, while the denial that
preceded it holds the specific reason. Diagnosis prefers the specific one.

The diagnoser is the one place where model-backed reasoning is unambiguously
safe. It reads events and produces text: no capability grants, no proposals, no
mutation. A wrong diagnosis misleads an operator; it cannot break anything.

## Service discovery

The directory evaluates readiness at the supplied world's timestamp. The
server supplies the present one for the live directory, plan, routes and
status, so an observation that ran out is gone from them even if nothing was
recorded since.

A directory maps each workload to the endpoints currently serving it. Three
conditions must all hold for an allocation to appear:

- Readiness was measured and has not expired.
- CNI has given it an address.
- An accepted goal declares the port it listens on.

The directory is derived, never asserted. There is no action by which an agent
can add an endpoint, and an allocation that stops being measured as ready falls
out on the next build. Routing traffic to an instance nobody has recently
observed serving is exactly how a rollout becomes an outage.

The workload port and the route port are deliberately different. The workload
port is what an endpoint is dialed on inside its namespace; the route port is
what the gateway listens on.

### Names and firewall rules of a node

A node has one set of service names and one network policy, and each is replaced
as a whole. Both are computed from every goal that shares the cluster, never from
one alone, by the agent that proposes them and again by the kernel. A goal
whose own policy cannot be compiled is blocked with the reason. It does not
block the others, and its workload is denied everything.

- A withdrawn goal still counts until another goal takes its workload over,
  because the workload was left running.
- Before names are computed, the other workloads are measured again if what is
  known about them is about to run out. A long image pull for one goal does not
  take the names of the others away.
- `apply_policy` carries permissions and no script: for each workload with a
  policy, the peers by name or range, and the port. The node makes the rules. It
  refuses a `format` it does not know, and the server refuses an answer that does
  not name the policy that was sent.
- The policy names every workload that has one, also those that run elsewhere. It
  depends on the goals alone, so placing a copy never makes it outdated.
- A copy of a workload with a policy is created and started only on a node that
  has reported the current one. The network agent sends it there first. A node
  without a firewall gets no such copy.
- A dropped policy is taken off every node that holds one, by whichever goal is
  driven next.
- What a node reported is believed for one session. Names and rules live in the
  node's processes and its kernel, so after a new session it is sent both again.
  This is also why the network agent is asked when a goal is already met.
- A node with no resolver says so and is not asked again in that session. That
  meets a goal, since serving names is optional per node.
- A node with no firewall, or with `--nft-dry-run`, says so too. That does not
  meet a goal that declares a policy. The goal is blocked and names the node. A
  copy that was running there before the policy was declared keeps running
  unfiltered, gets neither a service name nor a route, and is not stopped for an
  update while its successor could be started nowhere.

## Gateway snapshots

The server renders what a gateway is given for a route: the copies that are ready
and that node reaches, and their weights during a canary. The node checks the addresses
and passes them to Caddy, whose whole configuration is replaced each time. A copy
that is replaced has a new address, so the route is published again.

- A gateway forwards to every ready copy that its node can reach, and shares requests
  out equally. A copy on another node is reached through that node, see
  [copies on other nodes](node-runtime.md#copies-on-other-nodes). Where that is not
  possible, because a node has no `gateway_port` or no names, only the copies on the
  gateway's own node count.
- A goal can name the `node` of its route. No other node takes over from it: the name in
  DNS leads there, so a gateway elsewhere would only look as if it served the route.
  While that node is away the goal is unmet and says so, and the route is back with it.
  Copies are placed only where that gateway reaches them.
- Otherwise the route stays on the node that serves it, as long as that node is healthy
  and reaches a ready copy anywhere. A new one goes to the first node by name with a
  copy of its own, and so does one whose node is lost. It does not come back by itself.
- When a route moves, the gateway that answered until now goes on until the new one
  answers. If the goal names the new node, it goes on for ten more minutes, for visitors
  who looked the name up before it was moved. In all that time no copy it may send
  requests to is stopped, so an update waits, and says until when. If the goal has changed
  port or exposure as well, the old gateway is stopped once the new one was given the
  route, whether that one answers or not.
- A gateway is given copies on other nodes only once at least one of them can be
  reached: the copy is on the gateway's node, or its node was told of the gateway.
- Every 10 seconds the node compares what Caddy runs with what it should. After a
  restart of either, the routes are given back without the server.
- Public and tailnet routes share the listener on port 443. For a tailnet host
  only Tailscale's address ranges and the node itself get an answer. Any other
  client's connection is closed. This rests on the client address Caddy sees, so
  nothing that hides it may stand in front.
- Public hosts get a certificate over ACME. Tailnet hosts always get one of
  Caddy's own authority, since no public one would vouch for them.
- Port 80 is served without TLS, for a route that asks for that port.

## Cross-node volume handoff

Moving durable data is the most dangerous operation in the system, so it is a
sequence of evidenced steps rather than one action. Each phase is entered only
on evidence from the previous one:

![Proposed handoff for researcher-memory. The source remains the owner while a verified snapshot is transferred and checked. Only adoption moves ownership. Today, the workload stays on the node with its volume.](assets/volume-handoff.svg)

| Phase | Meaning |
|---|---|
| `quiesced` | No writer holds the volume; the data is at rest |
| `snapshotted` | A verified snapshot exists to move |
| `transferred` | The target reproduced the snapshot's checksum |
| `adopted` | Ownership moved; the generation advanced |

Rules:

- A move cannot begin while an allocation holds the volume. Snapshotting a live
  writer would capture data that is still changing.
- The target must reproduce the snapshot's checksum before ownership moves.
  Adopting earlier would point the cluster at a node that may hold nothing.
- Only the declared handoff target may adopt. A third node adopting would point
  the cluster at data nobody verified.
- The volume cannot be attached and its workload cannot be placed while a move
  is in progress, so no writer can diverge from what is being transferred.
- Adoption advances the generation, fencing any writer still holding the origin
  node's view.
- Quiesce, transfer and adoption each require a live `move-volume` approval.
  Transfer and adoption must name the exact snapshot and checksum in the
  observed handoff. A transfer and its adoption require separate proposals.

The origin stays authoritative until adoption. A transfer that fails leaves the
volume where it was, with the move's snapshot still usable as a local backup.

## Database workloads

A database is not a generic container. Its files are inconsistent when copied
while it runs, and it is ready only when it accepts connections, not when its
port binds. A workload declaring an `engine` is treated accordingly.

Constraints, enforced at validation:

- The engine must be one the agents can back up consistently (currently
  `postgres`).
- It must declare a volume for its data.
- It must have exactly one replica; two writers on one data directory is
  corruption.

### `database_backup`

A raw `snapshot_volume` of a database is refused. The kernel directs the
operator to `database_backup`, which invokes the engine's own tool
(pg_basebackup for Postgres) against the live database. Unlike a filesystem
snapshot, this runs while the database serves and requires the volume to be
attached and running, because the backup comes from the database rather than
from its files at rest.

The result is a first-class recovery point: it lands in the volume's snapshot
area and can be verified, pruned, and restored like any other snapshot.

### Database readiness

A database workload gets a `database` probe rather than a TCP one. The engine
opens a connection and runs a trivial query; a database still replaying its
write-ahead log binds the port but rejects that query, so only the connection
proves it is serving.

## Agent workloads

An agent workload is a workload kind, like a database. It is not a control
agent: it proposes nothing, holds no `ActionKind` grants, and has no seat in the
coordinator. The complete model is in [agent workloads](agent-workloads.md);
this section covers only the protocol surface.

A workload declaring a `runtime` is treated as an agent. It may not also declare
an `engine`.

Constraints, enforced at validation:

- The runtime must be one the node can bound (currently `a4s.agent/v1`).
- The model must be pinned, for the same reason the image digest is.
- Every budget ceiling must be positive. A zero is rejected rather than read as
  unlimited, so a forgotten field cannot grant infinite spend.
- Every tool must declare a scope.

### `grant_tools`

Installs an allocation's tool envelope while it is still in `created` phase. The
kernel refuses to grant tools to a running allocation, because that would widen
a blast radius it already authorized.

Each granted tool must match one the goal declared, compared exactly including
scope and the mutating flag. Any envelope containing a mutating tool requires a
granted `agent-mutating-tools` approval.

This is what lets the kernel authorize an agent workload up front despite not
knowing what the agent will decide to do: the envelope is checked before it
starts, and the agent cannot widen it at runtime.

### `drain_allocation`

Tells an instance to stop accepting work and finish what it holds. It is the
agent equivalent of quiescing a volume: the evidenced step that makes the
following stop non-destructive.

A proposal cannot drain and then stop the same instance. A drain can discover
work that was absent from the last observation. The kernel evaluates a stop
in a subsequent proposal against the new revision.

The kernel refuses `stop_allocation` on an agent holding a task unless it has
drained and been observed holding nothing. An exhausted agent is exempt, since
it cannot make progress and waiting would never end.

### Agent readiness

An agent workload gets an `agent` probe rather than a process or TCP one. An
agent whose provider is unreachable or whose budget is spent can do no work
while its container looks perfectly healthy, so only a provider-and-budget check
proves it is serving.

The `agent_ready` check additionally excludes draining and exhausted instances,
which are running but not serving.

The node enforces the ceiling locally, because the control plane is too far away
to stop a runaway loop. A runtime reports consumption and passes a tool-call
gate before each invocation; the supervisor forwards the running total as
`agent.spent` and refuses to restart an exhausted instance.

### Budget and placement

Budget is a resource dimension beside cpu and memory. Nodes carry
`budget_capacity` and `budget_used`, and placement commits budget the way it
commits memory.

Provider reachability is a node fact (`providers`) and a hard placement
constraint. An agent placed where its provider is unreachable can never become
ready, so it is refused at placement rather than discovered at probe time.

Unlike an image, egress does not stay true once observed, so each entry is a
measurement carrying an expiry rather than a flag. `Node.CanReach` treats
unmeasured, measured-unreachable, and expired identically: the scheduler needs
positive current evidence. The node measures on a timer and reports
`provider.reachable`; the projection refuses an observation older than the one
it already holds.

### Queues

A queue-backed agent workload scales on observed depth between the goal's
replica count and the queue's `max_workers`. The kernel recomputes that ceiling
itself rather than trusting the placement agent's arithmetic. Depth older than
60 seconds does not drive scaling. Demand sums waiting and in-flight tasks
from one observation. The same measurement cannot repeatedly add workers.
A goal is satisfied when matching ready workers cover current demand and
the replica floor, within the authorized ceiling. Idle workers within that
bound can remain after demand falls.
