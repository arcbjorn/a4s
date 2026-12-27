# Control protocol reference

This page specifies the `a4s.io/v1alpha1` protocol: the meaning of a goal, the actions that the kernel authorizes, what
a node does with them, the evidence that changes the world, and the signatures. It is for contributors and goal authors.

- The [goal reference](goal-reference.md) lists every field of a goal and is generated from the code. This page adds the
  rules that span fields, the limits and the defaults.
- [Manage workloads](apps.md) has the tasks. The types in `control/types.go` and `node/envelope.go` are normative.
- Parts marked **not enabled** exist in the libraries and their tests, but the `a4s server` and `a4s node` programs do
  not use them. They are in [Features that are not enabled](#features-that-are-not-enabled).

Planners propose plans and never execute actions. The kernel authorizes a whole plan before its first action. A node
accepts only signed, typed, short-lived actions. Repeating one has no second effect. Only evidence changes the world.

In the protocol, a replica is an `allocation` with the ID `WORKLOAD-INDEX`, for example `web-0`.

## Goals

[Examples](../examples) has complete goals. The structure is:

```json
{
  "api_version": "a4s.io/v1alpha1", "id": "web-public",
  "objective": "Keep one healthy web replica publicly reachable.",
  "workload": {
    "name": "web",
    "image": "registry.example/web@sha256:<64 lowercase hex characters>",
    "replicas": 1, "port": 8080, "resources": {"cpu_millis": 100, "memory_mb": 128}
  },
  "route": {"host": "web.example.com", "port": 443, "exposure": "public"},
  "constraints": {"allowed_nodes": ["edge-1"]}
}
```

### Admission

- Unknown fields are rejected. A goal has at most 256 KiB. Images are pinned by digest. `privileged` must be false.
  [Production](install.md#test-and-production) requires more fields.
- Goal IDs, workload and volume names have 1 to 63 lowercase letters, digits and dashes, without a dash at either end.
  Durations are strings such as `"1h30m"`, or a number of seconds.
- The server validates a goal as if every node of its inventory were in service. An unavailable node only delays a goal.
- **Ownership.** A workload name, a volume, a service name, and a route host with its `path` each belong to one goal. A
  goal that claims one of another goal is rejected. The owner keeps it until it is withdrawn or no longer names it.
- **Suspension.** On start, the server validates every recorded goal again. A goal that is no longer valid is suspended:
  it is not reconciled, its workload is left alone, and it keeps the names it owns.
- **Generation.** The server counts the versions of each goal, from 1. Any change of the document is a new generation,
  even one of `objective`, which has no other effect. Submitting the same document again is not, and neither is a step
  of an [image update](#update-fields). A goal that was withdrawn and submitted again continues the count.
- **Kubernetes.** `kubernetes` keeps the namespace and up to 64 objects (256 KiB together) that
  [`a4s convert`](kubernetes.md) read. It has no effect on plans or nodes. A Secret in it has no values.

**Scenario documents.** `a4s simulate` and `a4s plan` read `{"goal": {}, "world": {}}`. `a4s server --file` reads the
inventory and approvals from `world`. It submits `goal`, if present, on first use and when the file changes it.

### When a goal is met

A service goal is met when all of these hold:

- Enough replicas have an unexpired readiness measurement and match the workload: image, resources, port, process
  settings, secret versions, and the path of each secret and volume. No replica exists beyond the requested count.
- Every reachable node with a replica reports that it enforces the current network policy, if the goal has one.
- The route answers through its gateway, if the goal has one, and no gateway serves a route that is no longer requested.

A replica that does not match is replaced. A job goal is met while no run is due, during a run, and after a success. A
goal that is being removed is met when no node in the inventory holds a replica or route of it. The route goes first.
Nothing stops while a replica with a volume lacks its `destroy-stateful` approval. Volumes are kept.

After each run the server computes these conditions. It records them as `goal.status` when a status or reason changes,
with the `generation` they describe. They authorize nothing.

| Condition | True when | Reasons |
| --- | --- | --- |
| `accepted` | The goal is reconciled | `Driven`, `Leaving` |
| `current` | Every replica matches this version. Services only | `UpToDate`, `Updating`, `Incomplete` |
| `available` | Enough replicas are ready, of any version | `EnoughCopies`, `TooFewCopies`. For jobs `RunSucceeded`, `RunFailed` |
| `routed` | The route answers. Goals with a route only | `Answers`, `DoesNotAnswer` |
| `blocked` | The goal is not met and may need an operator | True: `RollbackNeeded`, `InitStepUnresolved`, `PolicyUnenforced`, `RunFailed`, `RepairsExhausted`, `NotMet`. False: `Met`, `Working`, `Paced`, `TookTooLong` |

### Process settings

These rules apply to `command`, `args`, `env`, `files` and `user` of a workload without `containers`:

- `command` replaces the entrypoint and drops the default arguments of the image. `args` replaces the default arguments.
  Each list has at most 128 entries, and all of them together have at most 64 KiB.
- `user` is numeric, such as `"999:999"`. A node with `--run-as` overrides it, and rejects workloads with `containers`.
- Files are mounted read-only at an absolute path. `/proc`, `/sys`, `/dev`, `/etc/hosts`, `/etc/resolv.conf` and `/.a4s`
  are reserved. Files, secrets and volumes must not share a path.
- Changing any of these settings replaces the replicas.

**Do not put a secret into a goal.** The event log keeps goals in plain text. Validation rejects names such as
`DB_PASSWORD`, URLs with a password, and private keys, but cannot detect every secret. Use [`secrets`](#secrets).

### Files beside a goal

A goal document can reference a file with `from` instead of containing its content:

```json
"configs": [{"name": "rules", "from": "alerts/rules.yaml"}],
"secrets": [{"name": "web", "from": "web.enc.yaml", "format": "map"}]
```

- In `configs` and `files`, `from` replaces `content` with the text of the file. In `secrets` and `route.login`, it
  replaces `version` with the digest of the encrypted file. It cannot be combined with the field that it replaces.
- The Git source, `a4s submit` and `a4s check` resolve the reference. The operator API rejects a goal that still has
  one. The event log holds the text and the digest, so an older goal can be submitted without its files.
- A commit that changes the file replaces the replicas. If the file cannot be read, the goal is rejected.
- The name is relative to the document and cannot leave its directory. An encrypted file has `.enc.` in its name and can
  only be referenced as a secret, other files only as text.
- The Git source reads every other `.json` file as a goal. Give config files another extension.

### Containers

A workload has one of two forms. The short form describes one container with `image`, `port` and `resources`. The long
form lists `containers`, and leaves the fields of the short form empty. A replica is one allocation in both forms: one
address, one set of volumes, one step of a rollout. See [containers.json](../examples/containers.json).

| Field of the workload | Limit | Default |
| --- | --- | --- |
| `containers`, `init` | 8 each. The first port of the first container is the service port | |
| `configs` | 128 files, 64 KiB each, 192 KiB together | |
| `scratch` | In memory: `size_mb` 1 to 1024, one container, empty on each start, counts toward its memory limit. `on_disk`: shared by all containers and steps of a replica, no size limit | |
| `services`, `dns.search` | 16 names below `cluster.local` with 32 ports each, 6 search domains | |
| `volumes[].readers`, `volumes[].owner` | 8 workloads. The owner is applied once, when the volume is created | No readers. Owned by the first container that writes to it, mode `0750` |
| `termination_seconds` | 1 to 110, for all containers together | 30 |

| Field of a container | Limit | Default |
| --- | --- | --- |
| `name` | Lowercase letters, digits and single dashes. `REPLICA.CONTAINER` has at most 76 characters | Required |
| `user` | Numeric `uid` and `gid`, and up to 16 `groups`. Uid 0 requires a [grant](#workload-grants) | Required |
| `requests`, `limits` | The node is charged `requests`. The cgroup enforces `limits` | `limits` equal `requests` |
| `command`, `args`, `env` | 64 arguments per list and 128 variables, 4 KiB each. A variable has exactly one of `value`, `secret` or `from` | From the image |
| `mounts` | 32, each with exactly one source. `files` has up to 128 entries | |
| `add_capabilities` | `CHOWN`, `DAC_OVERRIDE`, `DAC_READ_SEARCH`, `FOWNER`, `KILL`, `NET_BIND_SERVICE`, `NET_RAW`, `SETGID`, `SETUID`. Each requires a grant | None |
| `shm_mb`, `stop_signal` | 1 to 4096. `TERM`, `INT` or `QUIT` | 64, `TERM` |
| `ready.failures`, `ready.successes` | 1 to 120 and 1 to 10 probes in a row, until a ready replica is not ready, or the reverse | 3 and 1 |
| `ready.timeout_seconds`, `ready.headers` | 1 to 30 seconds, 8 headers | 3 seconds |

- Ports are TCP and unique within the workload. The root file system is read-only unless `writable_root` is set.
- An allocation is charged the larger of the sum of all containers and the largest init step.
- A volume, config, secret, scratch directory or host path that no container uses is rejected.
- `sub_path` works for volumes and scratch on disk. It is created if missing, and must not lead through a symlink.
- With `schedule`, there is exactly one container, without init steps and without `ready`.
- **Readiness.** Only the first container can have `ready`. Without it, readiness is a TCP connection to the service
  port, or a running process if there is no port, and one failed probe ends it. An ended process is never ready.
- **Probes.** `http` succeeds with a status from 200 to 399 and does not follow redirects. `exec` runs the command that
  the replica was created with, as the user and within the limits of the container, and discards its output.
- **Digest.** The containers, the secret versions and the way the volumes are mounted form the digest of the workload. A
  replica with another digest is replaced. Attestations, `readers`, `owner` and `replace` are not part of it. Change
  `revision`, a free text, to replace the replicas.
- **Not supported with `containers`:** `startup`, `live`, `pre_stop_seconds`, `ready.period_seconds`, `dns.servers`,
  `runtime`, and `per_change` steps with several replicas. The goal is rejected by the name of the field.

### Init steps

A step is a container that must exit with code 0 before the containers start. Steps run in order, with the volumes,
secrets, address and network policy of the replica. A step has no ports, no `ready` and no GPU.

| Field | Values | Default |
| --- | --- | --- |
| `run` | `per_allocation`: for every replica. `per_change`: once per version of the steps, for example a migration | `per_allocation` |
| `rerun` | `allowed`: safe to repeat. `ask`: an operator decides | `ask` |
| `max_attempts` | 1 to 10, with `rerun: "allowed"` | 1 |
| `timeout_seconds` | 1 to 86400. The node stops a step that takes longer | 600 |

The version of the steps is a digest of all steps in order, without secret versions. If one step changes, all
`per_change` steps run again. A rotated secret repeats none.

**No attempt runs twice.** The server records `init.intended` before it contacts the node, and the node records the
attempt in a journal before it creates a process. While the result of an attempt is unknown, the kernel authorizes no
other attempt for the workload, and denies stopping or deleting the replica. Only `per_allocation` steps of a workload
with several replicas do not wait for each other.

| Event | Result |
| --- | --- |
| The answer to the start was lost | The node reports the attempt as started and does not repeat it |
| The node never received the attempt | The same attempt is made |
| The step failed | The next attempt, with `allowed` and attempts left. Otherwise the goal is blocked and names the attempt |
| The host restarted during the step | The result is unknown. With `ask`, the goal is blocked |
| The node with the step is lost | A `per_change` step, or any step of a single replica, waits for an operator |
| A goal change replaced the replica | An open question about a `per_change` step remains, unless the steps changed |
| The goal returns to earlier steps | Completed `per_change` steps do not run. The last 32 versions are remembered |
| The server was restored from an older backup | The node reports the steps of a running replica as completed |

An operator decides a blocked attempt [with an approval](apps.md#recover-from-a-failed-init-step), permanently.

### Volumes

A volume is a directory on one node. It outlives the replicas that use it, and a4s never deletes it.

- A workload with volumes has exactly one replica and runs on the node that holds them. If its volumes are on two nodes,
  it cannot run. A volume is attached to one replica at a time.
- **Shared reads.** `shared` with `read_only` mounts a volume of another goal while its owner writes. It requires a
  `schedule` or `containers`. The volume must exist: it is never created for the reader.
- **Readers.** If the owner lists `readers`, only those workloads can read the volume. If it lists none, only jobs can.
- **File ownership.** In the short form, the node gives the volume and the files of its previous user to the user of the
  process. With `containers`, files keep their owners. To read a shared volume, set the same `user` as its owner.
- A read-only mount does not prevent connections to a socket in the volume.

### Secrets

Values are in files encrypted with [sops](https://getsops.io). A goal references a file by digest and selects entries:

```json
"secrets": [
  {"name": "db", "version": "sha256:<64 hex digits>", "key": "DB_PASSWORD", "mount_path": "/run/secrets/db"},
  {"name": "api", "version": "sha256:<64 hex digits>", "env": ["API_TOKEN", "SMTP_PASSWORD"]}
]
```

- `version` is the SHA-256 of the encrypted file, as `a4s secret` prints it. Server and node reject any other file.
- Entries are the top level of the file, or `stringData` of a Kubernetes Secret. Quote numbers, and encode binary data.
- The recipients of the file determine which nodes can decrypt it. On other nodes the mount fails.
- With `containers`, a secret has `name`, `version` and `format` (`map` for encrypted files). Containers select entries.
- **Prefer files.** Environment variables are set when the process starts, and are stored neither in the event log nor
  in containerd. But every process in the container can read them. A variable that `env` sets too is rejected.
- Any other `version` names a secret that `a4s seal` encrypted for one node. It takes only `name` and `mount_path`.

### Language models

`models` permits a workload with `containers` to call language models through the
[model gateway](node-runtime.md#model-gateway) of its node:

```json
"secrets": [{"name": "keys", "from": "keys.enc.yaml", "format": "map"}],
"models": {
  "providers": [
    {"name": "anthropic", "models": [{"name": "claude-opus-5-6"}], "key": {"name": "keys", "key": "ANTHROPIC_API_KEY"}},
    {"name": "local", "workload": "llama", "models": [{"name": "*"}]}
  ],
  "budget": {"tokens_per_day": 2000000}
}
```

- A provider is a [known one](agents.md#choose-a-model), an address (`base_url`), or a workload.
- The order matters: the first provider with an API format is the one that `OPENAI_BASE_URL` or `ANTHROPIC_BASE_URL`
  names in the containers. For the Anthropic format, a workload is used only if no other provider has it. A variable
  that the container sets itself has priority.
- `key` selects an entry of `secrets`. The secret is decrypted on the node, and no container receives it unless it
  mounts it.
- `cost_millis_per_day` requires a `price` for every model of the workload.
- The budget applies to all replicas of the workload on one node. Each node counts separately. Changing `models`
  replaces the replicas and keeps the usage of the day.

### Placement and health

Placement selects the matching node with the most free memory. With `route.node`, the gateway must be able to reach it.

| Field | Rule |
| --- | --- |
| `constraints` | The node must be in `allowed_nodes`, if set, and have every entry of `required_labels` |
| `placement.max_per_domain` | Maximum number of replicas in one failure domain. A node without a `domain` is its own. Not applied to a single replica that is updated beside itself |
| `gpu` | `count` is 1 to 64, all of one kind. One container can have it, and no init step. A GPU is held by one replica, or by several with `shared`, which requires `memory_mb`, as long as the sum fits. See [Share a GPU](gpus.md#share-a-gpu) |
| `node_loss` | `replace`, the default: a replica is replaced after its node was unreachable for 5 minutes. `wait`: it stays assigned to its node, and two replicas never run at once during an update. With durable data always `wait`, and `replace` is rejected |
| `replace` | `start_first`, the default: a single replica is updated beside itself. Rejected with volumes. `stop_first`: it stops first |
| `health.startup` | Maximum time from start to ready, up to 24 hours. Default 3 minutes, or 10 minutes with durable data |
| `health.unhealthy` | Maximum time not ready for a process that was ready before, up to 24 hours. Default 1 minute, or 10 minutes with durable data. It begins after `ready.failures` probes |
| `health.restart` | `never` disables the repair |

The node restarts a process that exits, at most 5 times in 10 minutes, with a delay from 5 seconds to 2 minutes. A
replica that stays not ready is repaired in steps:

1. The gateway stops sending requests to the replica.
2. The replica is restarted in place with all its containers, at most twice. If an earlier image was ready and this one
   never was, it is restarted once and then requires a [rollback](apps.md#roll-back-an-image), or fails its trial.
3. A replica without volumes is deleted, and placement creates another.
4. No further repair. The condition `blocked` has the reason `RepairsExhausted`, and `a4s_goal_escalated` is 1.

Repairs are forgotten once the replica was ready for 10 minutes without interruption. After three failed attempts by the
node to restart a replica, a4s does not try again until the replica is ready or the goal changes.

### Update fields

With `update`, the server follows the registry of `image` and sets a new digest. The kernel authorizes every step. The
phases of a trial are in [Follow an image registry](apps.md#follow-an-image-registry).

- Exactly one of `tag` and `versions` is set. `versions` follows the highest release tag such as `v1.4.2` or `1.4.2`:
  `"*"` for all, `"1"` for 1.x.y, `"1.4"` for 1.4.x. Other tags are ignored, and it never returns to a lower release.
- `trial` is `1m` to `24h`, by default `10m`. `image` stays required: it is the version to start with, and names the
  only repository that is read. The server keeps the state in `updated`, which a submitted goal cannot have.
- With `containers`, all containers and init steps must use the same image. They are updated together.
- **Durable data** requires `with_data`. The new image replaces the old one permanently, without a trial, because an
  older version may not read the changed data. Back up the data first with a `per_change` [init step](#init-steps), as
  in [postgres.json](../examples/postgres.json). Grant `replace_stateful`, or every update waits for an approval.
- `update` is rejected with a `schedule`, a `runtime`, an attestation or several images. A server that requires signed
  images, the default in production, rejects it too.

### Canary

`canary` applies when the image changes. Other changes roll out without it. It requires a route and at least 2 replicas.

- `steps` are percentages that strictly increase, and the last is 100. `hold_for` is `0s` by default.
- A step runs on its share of the replicas, rounded up. At least one replica keeps the old version until the last step.
- A step begins when its replicas are ready and the previous hold is over. The steps 10, 50 and 100 have two holds.
- A new replica that is not ready restarts the hold.
- The new version receives the percentage of the step, unless one of the versions has too few replicas for its part.
- The kernel denies stopping an old replica during a hold. Exceptions are replicas on a cordoned node, replicas beyond
  the count, and not-ready ones while the service lacks ready replicas. A rollback is not held.

### Routes

- `host`, and each of up to 16 `aliases`, belongs to one goal per `path`. `*.example.com` covers names directly below.
- Aliases share all settings. The workload sees the requested name in `Host`. Changing a route replaces no replica.
- Each name has its own certificate, so it must resolve to the node of the gateway. The goal is met when all answer.
- `max_body_kb` limits the size of a request. A larger one is answered with 413.
- Port 80 is served without TLS. It cannot have `hsts`, `login` or `certificate_days`.

**Paths.** With `path`, a goal serves part of a host and leaves the rest to other goals:

- `/reports` covers `/reports` and everything below it, but not `/reports2`. The longest matching path wins. Matching is
  case-insensitive. The workload receives the path unchanged.
- `path` has at most 128 letters, digits, slashes and `. _ ~ -`, without a trailing slash. It requires `node`.
- All goals of a host use the same `node`, `port` and `exposure`. To change one of these, withdraw the goals with a
  `path` first. Each public goal needs its own approval.
- `block`, `hsts`, `login` and `max_body_kb` apply only to their own goal. A login for the host does not protect a path
  of another goal. If no goal owns the rest of the host, it is answered with 404.

**Expected answers.** Without `expect`, a route is reachable if the workload answers anything. `expect` lists up to 8
requests that must succeed. The node sends them through its gateway to the first name of the route, with the login:

```json
"expect": [{"contains": "Welcome", "headers": {"X-Frame-Options": "DENY"}, "certificate_days": 10},
           {"path": "/api/health", "status": 200, "within_ms": 1500}]
```

| Field | Rule |
| --- | --- |
| `path` | A path of this route. Default: where the route begins |
| `status` | 200 to 599, default 200. Redirects are not followed |
| `contains` | At most 256 characters, searched in the first 256 KiB of the response |
| `headers` | At most 16, each with the exact value, or `*` for any |
| `within_ms` | At most 5000, for the complete response. Default 5000 |
| `certificate_days` | 1 to 60 days of remaining validity. Public routes only |

If one fails, the goal is not met and an image on trial is rolled back. The gateway continues to serve the route.

### HTTPS-only routes

`"hsts": {"max_age": "8760h", "include_subdomains": true}` adds `Strict-Transport-Security` to every response.

- `max_age` is `0s` to `17520h` (two years), in whole seconds.
- The header replaces the one of the workload. Responses that the gateway generates have it too, such as the 404 of a
  blocked request. The error for an unreachable replica does not.
- **Removing the field does not reset browsers.** Set `max_age` to `0s` until your visitors have returned. Start with a
  few minutes if you are not sure that everything works over HTTPS.

### Blocked requests

`block` lists requests that the gateway answers with 404 without contacting the workload:

```json
"block": [{"path": "/_next/image*"}, {"header": "X-Debug"}, {"header": "Next-Action", "unless": "[0-9a-f]{42}"}]
```

- A request is blocked if it matches every field of one rule. There are at most 32 rules of up to 256 characters.
- `path` is exact, or a prefix if it ends in `*`, and below `route.path`. Case, escapes, `//` and `..` do not matter.
- `header` matches any value of a header that is present. `unless` is a regular expression: a request whose complete
  header value matches is passed on. Repeated headers are joined to one value.
- A rule that blocks the start of the route for everyone is rejected, because a4s probes it.

### Route login

`login` requires a user and password (HTTP Basic, RFC 7617) before a request reaches the workload:

```json
"login": {"user": "admin", "secret": "grafana-login", "version": "sha256:<64 hex digits>", "key": "password"}
```

- `user` has at most 64 characters: letters, digits and `. _ @ -`. It is not secret.
- The password is stored as text, not as a hash. It has 12 to 72 printable ASCII characters. Guesses are not rate
  limited, so use a generated one. `key` names its entry in an encrypted file, and is not allowed for a sealed secret.
- The gateway checks [blocked requests](#blocked-requests) first, then the password. It removes the `Authorization`
  header, so clients cannot send their own to the workload.
- `except` lists up to 16 paths that need no password, with an optional `*` at the end. It cannot include the start of
  the route. On these paths, only the credentials of the login are removed from `Authorization`.
- Ambiguous paths always require the password: `//`, a backslash, `..`, or a second encoding.
- The route is reachable if the gateway rejects a request without the password and the workload answers one with it.
- The node needs `--gateway-upstreams`. If it cannot decrypt the password, it rejects the route, or answers with 503.

### Network policy

A workload with a `policy` can use only the listed connections, in both directions. Without one it is not filtered.

```json
"policy": {"ingress": [{"from_workload": "web"}],
           "egress": [{"to_workload": "db", "port": 5432}, {"to_cidr": "0.0.0.0/0", "port": 443}]}
```

- **Always open:** the workload to itself, its node to the workload (probes, gateway), and the resolvers of the node.
- `from_workload` and `to_workload` match all replicas of a workload, on any node. The node of the caller identifies the
  calling workload, and the node of the replica decides. See
  [services across nodes](node-runtime.md#services-across-nodes).
- `from_cidr` matches the address of the caller. For a caller on another node, it matches the address of that node.
- Rules with a port apply to TCP. An ingress rule without a port uses the port of the workload, which must have one.
- `to_cidr` requires a `port` or `any_port`, unless the range is within `10.0.0.0/8`, `172.16.0.0/12` or
  `192.168.0.0/16`. Only IPv4 ranges are supported.
- A wide `to_cidr` excludes private networks, `100.64.0.0/10` (tailnet) and `169.254.0.0/16` (cloud metadata):
  `0.0.0.0/0` means the internet. Without a `to_cidr` rule, the workload can resolve only the hosts in its `to_host`
  rules.
- With `any_port`, a range excludes the public addresses on the interfaces of the node, except TCP ports 80 and 443. To
  allow the others, name the address, as in `203.0.113.7/32`.
- `to_host` names one host, or all names below a domain with `*.example.com`, and requires a `port`. It opens the public
  addresses that the [DNS server of the node](node-runtime.md#network-policy-enforcement) returns. The node must run
  with `--dns`.
- The model gateway needs no rule. A workload with [`models`](#language-models) can reach it.
- Removing a rule also ends its connections. Denied outgoing connections fail immediately, incoming ones are dropped.

### Scheduled workloads

A workload with a `schedule` is a job. It cannot have a route, a canary, an `engine` or a `runtime`. Exit code 0 is a
success. Any other code is a failure, and so is an end that was not observed, because the host restarted or was lost.

| Field | Rule | Default |
| --- | --- | --- |
| `cron`, `after`, `once` | Exactly one | Required |
| `deadline` | Maximum duration of a run, including retries | 1 hour |
| `retries` | Number of failed replicas that one run can replace, after 15 seconds and twice as long after each failure | 0 |
| `completions` | Must equal `replicas`: each replica has to succeed once | 1 |
| `concurrency` | `forbid` skips a run that is due during another. `replace` stops the active run. `allow` is rejected | `forbid` |
| `protects` | Workloads whose data a success proves to be restorable, for [monitoring](operations.md#monitoring) and `a4s check` | |

| Topic | Behavior |
| --- | --- |
| Cron | Five fields in UTC: minute, hour, day of month, month, weekday (0 to 6, 0 is Sunday). Numbers, lists, ranges, steps and `*` are supported, names are not. If one of the day fields begins with `*`, both must match. Otherwise one match is enough: `0 0 */2 * 1` runs on Mondays with an odd day of month, and `0 0 1-31 * 1` runs daily |
| Missed runs | Made up for once, however many were missed since the schedule was accepted. Changing the goal keeps that date. Changing `cron`, or withdrawing the goal, resets it |
| `once` | Runs when the goal is accepted, and again when the workload changes. A restart of the server or a node does not repeat it |
| Terms | Deadline, retries and completions are fixed when a run starts. A retry uses the current image and settings |
| Interruption | Only the deadline and `replace` stop a running job. A changed goal or a cordon waits for it |
| Cleanup | An ended replica is deleted, without an approval if it has volumes. Its log stays on the node |

**At most one start.** The process of a replica starts at most once. A run can still repeat work, because a retry can
follow a replica that failed late or still runs on a lost node. Set `retries` to 0 for a job that must not repeat. The
kernel computes which run is due, so a planner cannot start one early or twice.

### Dependent jobs

With `after`, a job runs once for each successful run of another job, for example to copy and then test a backup.

- Every replica of a job has the environment variable `A4S_JOB_GENERATION`. All jobs of a chain have the same value: the
  scheduled time of the first, such as `20260702T000000Z`. Use it in the names of the files that you write and read.
- If a job fails, the jobs after it do not run. Runs that succeed while the next job is busy are skipped but the last.
- A job does not follow a run from before its own goal. `a4s check` reports missing jobs and cycles, which never run.

## World

The server derives the world from the inventory and the recorded evidence, and authorizes every plan against it. A node
that is only in the event log counts as cordoned and without capacity. Its replicas and volumes are kept.

| Field | Content |
| --- | --- |
| `revision` | Counter that each change increases. Every proposal is bound to one revision |
| `nodes` | Labels, capacity, use, GPUs, images, reachability, cordon |
| `allocations`, `abandoned` | Replicas in phase `created`, `running` or `stopped`, and replaced ones that a lost node may still run, by `NODE/ALLOCATION` |
| `routes`, `volumes`, `jobs` | Published routes with their gateway, volumes with node and owner, the latest run of each job |
| `approvals`, `goals` | Operator decisions, and the [conditions](#when-a-goal-is-met) of each goal |
| `known_good` | The last image of each workload that was measured ready |
| `disruptions`, `backoff`, `repairs` | Input for the [limits](#limits) of the kernel |

### Approvals

An operator signs an approval for a goal, a generation and a scope, with an issue time and an expiry. The scopes are:

| Scope | Authorizes |
| --- | --- |
| `public-route` | Publishing a public route, or opening it further. See [`publish_route`](#publish_route) |
| `destroy-stateful` | Deleting a replica that has held a volume |
| `remove-goal` | Removing a goal whose file is gone from Git, in production |
| `rollback` | Running the known-good image. Names the failed image and the target |
| `resolve-init-step` | Deciding an init step attempt, named as `UID/STEP/ATTEMPT`: `succeeded` or `retry` |
| `move-volume`, `restore-volume`, `agent-mutating-tools` | Not enabled |

- **One generation.** The goal must be submitted first. An approval for another generation is rejected, and it stops
  counting when the goal changes. An approval in the inventory file applies to all generations.
- **Lifetime.** 1 hour by default, at most 24 hours. The issue time can be at most 30 seconds ahead of the server clock.
- **Revocation** is signed like a grant. It takes effect at the server time, or at its issue time if that is later. A
  new grant under the same ID must be issued after the last grant and revocation, so a replay is rejected.
- **Rollback.** The failed image must be the one in the goal, and the target the known-good image at the time of the
  approval. The rollback applies while the approval is valid and the goal names the failed image. It requires a single
  image. `rollback_attestation`, if present or required, is verified before a replica stops.

### Workload grants

`--workload-policy` names a file on the server that grants individual workloads what is denied by default. A goal cannot
refer to it. The server checks it when a goal is submitted, and again for every replica. See
[workload-policy.json](../examples/workload-policy.json).

| Field | Grants |
| --- | --- |
| `goal`, `workload` | The workload that the grant is for. A trailing `*` matches a prefix. An exact match takes precedence |
| `root` | Uid 0. In production this includes the short form, if `user` is root or not set |
| `capabilities` | Entries of `add_capabilities` |
| `host_paths` | A `path` and everything below it, read-only unless `write` is set. Paths of the kernel, containerd and a4s cannot be granted |
| `replace_stateful`, `end_stateful` | Replacing a replica with volumes, or removing the goal, without a `destroy-stateful` approval. The volumes stay |

Each node has its own ceiling in addition, `--container-ceiling`, with `root`, `capabilities` and `host_paths`. Without
the file, the node denies all three for workloads with `containers`. It never grants a path that contains its own keys,
secrets or records, or that leads through a symbolic link. `a4s check`, `a4s plan` and `a4s simulate` accept
`--workload-policy` too, and assume no grants without it.

### Replica identity

An allocation ID names a slot and passes to the replica that replaces the previous one. Each replica also has a `uid`:
`al-` and 26 characters, derived from the epoch, the goal, the slot and the revision of the plan.

- The control plane adds the uid to every action on a replica. The node rejects an action for another uid than its own,
  and the server rejects evidence about another uid.
- Stopping, detaching or deleting a replica that has already been replaced succeeds and does not affect its successor.

**After a restore from an older backup,** the server and a node can disagree about a slot. If a node reports another
uid, the server drops its record (`allocation.superseded`) and creates the replica again:

| In the slot on the node | Result |
| --- | --- |
| A replica that matches the action | It keeps running and gets the new uid |
| Another replica | It is removed first. With volumes, the node rejects the action: submit the goal that the replica was created from |
| A replica of a job, for the same run | It is adopted with its result. Nothing runs twice |
| A replica of a job, for another run | It is replaced once it has ended |

## Proposals

A planner returns a proposal with `id`, `agent_id`, `goal_id`, `based_on_revision`, `reasoning`, `actions` and
`expected_evidence`, or nothing. `reasoning` is recorded for audit. It is neither authorization nor evidence.

The kernel simulates all actions on a copy of the world. It denies the whole proposal unless every action passes and:

- Planner and goal are the expected ones, and `based_on_revision` is the current revision of the world.
- There are 1 to 8 actions with unique IDs, and every ID in `depends_on` belongs to an earlier action.
- The planner has a [grant](#capability-grants) for each action.
- A workload, replica or volume in an action belongs to the goal. An action on an existing replica names the node that
  holds it. The target of `create_allocation` is exactly `WORKLOAD-INDEX`.
- No step of a placement is on a cordoned node.
- `expected_evidence` contains the check that the last step needs: `allocation_ready`, `job_started` or `agent_ready`
  for a start, `init_step` for an init step, `route_reachable` for a route.
- The proposal is within the disruption budget and the cluster ceilings, and outside any backoff. See [limits](#limits).
- Images have a valid attestation, if required or present. The goal meets the
  [production rules](install.md#test-and-production) and has the [workload grants](#workload-grants) that it uses.

### Capability grants

The kernel looks up grants by the ID of the planner, not in its proposal. The server runs these planners, in this order:

| Planner | Granted actions |
| --- | --- |
| `remediation-agent` | `cordon_node`, `uncordon_node`, `abandon_allocation`, `reclaim_allocation`, `restart_allocation`, `stop_allocation`, `delete_allocation` |
| `rollout-agent` | `stop_allocation`, `detach_volume`, `delete_allocation`, `drain_allocation` |
| `placement-agent` | `pull_image`, `create_allocation`, `create_volume`, `attach_volume`, `mount_secret`, `attach_network`, `grant_tools`, `begin_init_step`, `start_init_step`, `start_allocation` |
| `network-agent` | `publish_route`, `remove_route`, `apply_policy`, `publish_zone` |
| `cleanup-agent` | `remove_abandoned` |

A `storage-agent` has grants for the [storage actions](#storage-actions), but the server does not run it. No planner can
both remove and create replicas, so a faulty one cannot replace a workload with another.

## Actions

Every action has an `id`, a `kind` and a `target`. The target is the allocation ID unless stated otherwise, and an
action on an existing replica also has `workload` and `node`. **Fields** lists what else is required. The
[checks of a proposal](#proposals) apply to all actions and are not repeated.

A node carries out one change at a time, beside image pulls and measurements. "Control plane" means that no node acts.

### Prepare a replica

| Action | Fields | Kernel checks | Node behavior | Evidence |
| --- | --- | --- | --- | --- |
| `pull_image` | `node`, `image`. Target: the image | The node is reachable. The image is one of the goal | Uses a complete local image without asking the registry. Otherwise pulls and unpacks it, and compares the digest | `image.present` |
| `create_volume` | `volume`. Target: the volume | The goal declares the volume as its own. It does not exist on another node | Creates the directory for its owner. Never changes an existing one | `volume.created` |
| `attach_volume` | `volume` | The replica is `created` and on the node of the volume. No other replica owns the volume. The owner allows a `shared` reader | Records the owner durably and rejects a second writer. Mounts a shared volume read-only | `volume.attached` |
| `detach_volume` | `volume` | The replica owns the volume and does not run. The goal may no longer name the volume | Releases the volume | `volume.detached` |
| `mount_secret` | `secret`: the reference, never the value | The replica is `created`. The reference equals one in the goal | Accepts the encrypted file that comes with the action if its digest matches, and keeps it for restarts. Decrypts it without network access into a tmpfs directory that only root can enter, and mounts it read-only | `secret.mounted`, with version and location |
| `attach_network` | None | The replica is `created` | Creates a network namespace and runs the CNI plugins. Clears what an interrupted attempt left | `network.attached`, with an IPv4 address |
| `begin_init_step` | `init`: step and attempt | The replica has everything that a start needs. The attempt is the next one that is due | Control plane | `init.intended` |
| `start_init_step` | `init` | The same, and the attempt was recorded | Records the attempt in its journal, then starts the process | `init.started`. The result is `init.observed` |

Every change of owner increases the `generation` of a volume, and a replica records the generation it attached at. A
start requires them to match, so a writer that lost the volume while it was unreachable cannot resume.

### `create_allocation`

- **Fields:** `node`, `image`, `replica`, `resources` (`port`, `launch`, `group`, `digest`, `gpu`, `devices`, `job`)
- **Kernel checks:**
  - The replica does not exist, and the node holds no abandoned replica with this ID.
  - The node is reachable, satisfies the goal, has capacity, and holds all images and the current network policy.
  - Image, resources, port, process settings, containers and `gpu` equal the goal.
  - `devices` has as many GPUs as requested, of one kind, from the inventory of the node, and with free capacity.
  - The index is below the replica count, or is that of a [stand-in](#a-single-replica). For a job, a run is due or
    active and needs this index, and `job` has the terms of that run.
- **Node behavior:** Records the replica durably and starts nothing. Rejects GPUs that are not in `--gpus`, that no CDI
  file describes, or that another replica holds. Rejects containers above `--container-ceiling`.
- **Evidence:** `allocation.created`, with the uid, the port, and fingerprints of the settings, but not their content.
  The server rejects evidence with another digest, GPU list or run.

### `start_allocation`

- **Kernel checks:**
  - The replica is `created` and has an address, every volume at its current generation, and every secret.
  - All init steps are completed. The node holds the current network policy. The run of a job replica is active.
- **Node behavior:** Verifies that everything in its record is in place, installs the network policy, builds the
  container and starts it. Reuses a container with the same specification. Starts a replica of a job at most once.
- **Evidence:** `allocation.running`. This is not readiness.

The node repeats this step without the server when a process has exited, a container is missing, or the host has
restarted. The replica must get its previous address, because routes, names and rules refer to it.

### `stop_allocation`

- **Kernel checks:** The replica runs, or is `created` with an address. No init step has an unknown result. The
  [availability rules](#rollouts) allow it. The run of a job replica is over or replaced.
- **Node behavior:** Ends its supervision, sends the stop signal, and kills the process after `termination_seconds`.
- **Evidence:** `allocation.stopped`, with the exit code and whether the process was killed or already gone

### `restart_allocation`

- **Kernel checks:**
  - The replica runs, belongs to a service, matches the goal, and was not ready for longer than
    [`health`](#placement-and-health) allows. The last failed measurement is less than 30 seconds old.
  - The node is reachable, and another workload on it is ready, if there is any other.
  - It was restarted fewer than 2 times since the repairs were last forgotten.
- **Node behavior:** Stops and starts the process with the same address, volumes and secrets.
- **Evidence:** `allocation.restarted`. It resets readiness, and counts as a repair and a disruption.

### `delete_allocation`

- **Kernel checks:** The replica does not run and has released its volumes. A replica that has held a volume requires a
  `destroy-stateful` approval or a grant, unless it belongs to a job. The rollout planner proposes stop, detach and
  delete as one plan, so without the approval nothing stops.
- **Node behavior:** Deletes the container, its snapshot, files, scratch directories, secrets and network. Rejects a
  container that a4s did not create. Succeeds if nothing is left.
- **Evidence:** `allocation.deleted`

### `publish_route`

- **Fields:** `node`, `port`, `exposure`, `route`. The target is `host` and `path`.
- **Kernel checks:**
  - The route equals the goal, and no other workload serves the name.
  - `node` is `route.node`. Until that node can serve the route, the previous gateway is updated.
  - `route` lists exactly the ready replicas that the node can reach. The kernel computes the list itself. At least one
    replica is on this node, or on a node that was told to admit this gateway.
  - A route that is not served yet requires all replicas to be ready.
  - A public route requires `public-route` when it is new or moves to another node, port or exposure. The same applies
    when it gets another alias, loses its login, or changes a login with `except`.
- **Node behavior:** Rejects an address that it did not assign. Gives the gateway the complete set of routes, and keeps
  the previous set if the gateway rejects it. Stores the routes in `--route-state`.
- **Evidence:** `route.published`, with a fingerprint of the configuration. A probe reports `route.reachable`.

### `abandon_allocation`

Stops counting a replica on a lost node, so that placement can create another. Control plane.

- **Kernel checks:**
  - The node is cordoned and unreachable for at least 5 minutes. The replica has no unexpired readiness measurement.
  - The workload has no durable data and does not set `node_loss` to `wait`.
  - Some node is reachable. The unreachable ones are at most 2, or fewer than 55 percent of the inventory.
  - A replacement fits on another node now.
- **Evidence:** `allocation.abandoned`

An abandoned replica counts toward capacity, GPUs and cluster ceilings until it is removed or its node leaves the
inventory. Its replacement has the same ID and is never created on the same node.

### Other actions

| Action | Target and fields | Kernel checks | Node behavior | Evidence |
| --- | --- | --- | --- | --- |
| `reclaim_allocation` | The replica | The node is reachable and holds the abandoned replica. It was not replaced, the goal still needs it, and it is not a job | Control plane. The replica is not ready until it is measured | `allocation.reclaimed` |
| `remove_abandoned` | The replica | The node is reachable and holds the abandoned replica. The replacement is ready, or the goal no longer needs it | Stops and deletes it | `abandoned.removed` |
| `remove_route` | `host` and `path` | The node serves the route for this workload. The goal no longer asks for it, or it has moved to another gateway | Removes it from the gateway | `route.removed` |
| `apply_policy` | The node. `policy` | The policy equals the one that the kernel computes from all goals | Generates its own firewall rules. Rejects a `format` it does not know. Reports a missing firewall | `policy.applied` |
| `publish_zone` | The node. `zone` | The zone equals the one that the kernel computes from all goals | Replaces all service names. Reports a missing resolver | `zone.published` |
| `cordon_node` | The node | The node exists | Control plane | `node.cordoned` |
| `uncordon_node` | The node | The control plane set the cordon. The node is reachable and holds no abandoned replica | Control plane | `node.uncordoned` |
| `probe_readiness`, `lookup_image` | Sent by the server. No planner has a grant | None. They change nothing | Always measures again, without ledger and lease | `allocation.ready`, `job.observed`, `init.observed` or `route.reachable`, and `image.found` |

A cordoned node receives no new replicas. If an operator set the cordon with `a4s cordon`, replicas move away one at a
time, once another node has room. A job finishes first. A replica with a volume is not moved.

## Rollouts

The kernel applies these rules to every stop, whichever planner proposes it:

- At least `replicas - 1` replicas stay ready, or none for a single replica. Ready replicas of every version count.
- A single ready replica that can be [updated beside itself](#a-single-replica) stays until its successor is ready.
- While other replicas are ready, a replica stops only after every reachable gateway and resolver has a list without it.
- While the last measurement of a replica has expired, none is stopped until it has been measured again.
- Below the minimum, a not-ready replica stays while a new one starts, and for 30 seconds after its first failed probe.

Replicas are replaced one at a time: first those that do not run, then those that are not ready, then ready ones.

### A single replica

1. The new version starts as a stand-in, `NAME-1`, preferably on the same node.
2. When it is ready, routes and names lead to it. An image on trial must be ready for one minute, or half its trial.
3. `NAME-0` is stopped and created in the new version.
4. When `NAME-0` is ready, routes and names lead back to it, and the stand-in is removed. The goal is met only then.

If the new version never becomes ready, the old one continues to serve. If the goal changes again after step 2, the
stand-in serves until the newest version is ready.

The replica stops first, with an interruption, if no node or cluster ceiling allows a second one, and with durable data,
a `runtime`, `node_loss: "wait"` or `replace: "stop_first"`. If the new version would not fit, nothing stops.

### Several replicas

No additional replica is started. When enough others are ready, the next replica is removed from the route and the
names. When the gateways and resolvers have the new list, it is stopped and created in the new version.

If another replica fails in between, the first one receives requests again. A replica that must not be stopped keeps its
requests, for example because it needs an approval.

## Reconciliation

![In the local-model simulation the kernel approves a policy change before placement. The node starts the model with the models volume, a probe records readiness, and the service name is published. The goal is met at revision 10.](assets/reconciliation.svg)

A run of a goal repeats these steps, for at most 12 rounds:

1. Measure the replicas and the route again.
2. Ask each planner for a proposal. Placement first completes a replica that was created and not started. If the goal is
   met, only `remediation-agent`, `network-agent` and `cleanup-agent` are asked, for the maintenance of nodes.
3. Authorize the proposal and acquire a lease on its targets.
4. Before each action, authorize it again. If a node was cordoned, an approval revoked or the goal changed, stop there.
5. Record `action.dispatched`, send the action, validate the evidence, and project it.
6. Verify `expected_evidence`.

- **Workers.** `--repair-workers` run urgent goals: missing replicas, due jobs and measurements. `--deploy-workers` run
  changes, which can begin with a long image pull.
- **One decision at a time.** One goal plans, is authorized and changes shared state. It gives up its turn while it
  pulls an image, starts a replica, moves data or measures. The capacity for a pending replica stays reserved.
- **Deadline.** After `--goal-deadline`, a goal ends its run and queues again. An unfinished image pull resumes later.
- **Leases.** A plan leases all replicas and routes that it changes before its first action, or none. A lease lasts 5
  minutes, is renewed before each action, and is released when the plan ends.
- **Lease check of the node.** Until an accepted envelope expires, the node rejects another lease for the same target.
  It accepts the next plan of the same goal, and a policy or zone of any goal, if based on a later world revision.

### Limits

| Limit | Value |
| --- | --- |
| Actions and new replicas in a proposal | 8 and 2 |
| Interval between runs of a goal | 5 seconds, if a worker is free. A goal that was submitted, approved or removed runs at once, and again after 0.25, 0.5, 1, 2 and 4 seconds until it is met |
| Workers | 4 (`--repair-workers`), 2 (`--deploy-workers`) |
| Duration of a run | 15 minutes (`--goal-deadline`, at least 1 minute) |
| Retry of a failed action | After 15 seconds, doubled for each failure in a row, at most 10 minutes. Kept in memory: a restart of the server or a changed goal retries at once |
| Backoff of a replica | The same delays, after each repair and each failed job replica. Derived from the event log, and cleared when the replica is ready |
| Disruption budget | 12 stops, deletions, drains and restarts in 10 minutes, for the whole cluster. Deleting an ended job replica does not count |
| Failure domains | A disruption in one domain blocks disruptions in all others for 30 seconds |
| Cluster ceilings | `--cluster-cpu`, `--cluster-memory`, `--cluster-allocations`. None by default |

A goal that waits for a limit that expires by itself has the reason `Paced`.

## Evidence

Evidence is the only input that changes the world. `control.Project` interprets it. The same evidence applied twice has
the same result, so a repeated action does not count capacity twice.

- **Admission.** Evidence of an action must have a kind that this action produces, and its target. Evidence of a probe
  must be the requested measurement, from the node that holds the replica. Other evidence blocks the goal.
- **Attestation.** A node signs its evidence with its identity key. The server verifies that the signer is the node that
  the evidence names, and that it is at most 5 minutes old. With `--require-attestation`, unsigned evidence is rejected.
- **Separate sources.** `allocation.running` comes from the component that started the container and never means ready.
  Only a probe reports readiness. A probe that cannot run produces no evidence.
- `approval.*`, `diagnosis.recorded`, `goal.status`, `node.reachable` and `node.unreachable` come only from the server.

**Readiness** expires after 30 seconds. An expired measurement does not satisfy a goal, a route or a service name. It is
renewed once half of that time has passed. During a rollout every renewal is recorded. Otherwise only changes are, and a
restarted server measures every goal before it acts. A gap in the measurements does not count toward the hold of a
canary. A failed measurement, or a gap of 5 minutes, restarts the hold.

**Routes** are measured the same way. The node requests every name through its own gateway and verifies the certificate
of a public one. Any status counts as an answer except 502, 503 and 504. Then it sends the requests of `expect`.

Kinds of [features that are not enabled](#features-that-are-not-enabled) are listed with them. The others are:

| Kind | Reported by | Effect on the world |
| --- | --- | --- |
| `image.present`, `image.found` | Node | The image is on the node. `image.found` has no effect |
| `allocation.created` | Node | Adds the replica and charges the capacity of the node |
| `allocation.running` | Node | Phase `running`, not readiness |
| `allocation.ready` | Probe | Readiness, true or false. If true, records the image as known good and clears the backoff |
| `allocation.restarted` | Node | Resets readiness and counts a repair and a disruption |
| `allocation.stopped`, `allocation.deleted` | Node | Phase `stopped`. Deletion removes the replica and releases its capacity |
| `allocation.abandoned`, `allocation.reclaimed` | Control plane | Moves the replica to `abandoned` with its capacity charged, or back |
| `abandoned.removed` | Node | Removes the replica and releases its capacity |
| `allocation.superseded` | Control plane | Drops a replica that the node has replaced. Not a disruption |
| `volume.created`, `volume.attached`, `volume.detached` | Node | Node, owner and generation of the volume |
| `secret.mounted`, `network.attached` | Node | Version and location of a secret, address of the replica |
| `init.intended`, `init.started` | Control plane, node | An attempt is about to be made, or has started |
| `init.observed` | Probe | Result of the attempt: `succeeded`, `failed`, `unknown`, or `waiting` if it never started |
| `job.observed` | Probe | Result of a job replica, counted toward its run |
| `route.published`, `route.removed` | Node | Configuration that a gateway has. Not whether it answers |
| `route.reachable` | Probe | Whether the route answers, with an expiry |
| `policy.applied`, `zone.published` | Node | Fingerprint of the installed policy or names, or that the node has no firewall or resolver. Another fingerprint than the one sent is rejected |
| `node.reachable`, `node.unreachable` | Server | Whether the node has a session, and since when it has not. A new session marks policy and names as unverified, and records the public key of the node |
| `node.cordoned`, `node.uncordoned` | Control plane or operator | Cordon, and who set it |
| `approval.granted`, `approval.revoked` | Operator | Approval. A revoked one stays in the record |
| `goal.status`, `diagnosis.recorded` | Server, diagnoser | Conditions of a goal. Neither increases the revision |

**Local supervision.** When a node restarts a process or gives up on it, `a4s node` writes `allocation.running` or
`allocation.failed` to its log. It does not send them. The server learns of a crash from the next probe.

## Events

Every event has `sequence`, `at` (UTC), `type`, `actor`, `goal_id`, `world_revision` and `message`, and proposal, action
and evidence fields where they apply. A run that repeats the previous one without any effect is not recorded.

| Type | Meaning |
| --- | --- |
| `goal.submitted` | A goal was accepted. Has the document, its generation and its source. From `updater`, the kind is `image.updated`, `image.kept` or `image.undone` |
| `goal.leaving` | A goal is being removed: its file is gone from Git, or an operator removed it |
| `goal.withdrawn` | A goal is no longer reconciled. Its replicas and route stay. With the kind `removed`, nothing of it is left |
| `goal.accepted`, `goal.achieved`, `goal.blocked` | A run began, met the goal, or ended without meeting it |
| `goal.compensating` | An approved rollback determines the image |
| `proposal.created`, `proposal.approved`, `proposal.denied` | A plan and the decision of the kernel. `denied` also records why a planner made none |
| `action.dispatched`, `action.completed` | Recorded before an action is sent, and after its evidence was accepted |
| `observation.recorded` | Evidence of a probe, an operator or the server |
| `source.applied`, `source.accepted` | A Git commit was applied, or an operator accepted one that does not follow the last |
| `epoch.started` | Another controller continues this event log. See [controller epochs](#controller-epochs) |

**Storage.** The event log is a SQLite database with one writer. Each record has a `hash`: the SHA-256 of
`previous_hash`, a zero byte, and the JSON of the event. The server verifies the chain on every start and rebuilds the
world from it. `--anchor` records the latest hash in a separate file, which detects a truncated or replaced log.

## Node protocol

### Signed action envelope

```json
{
  "envelope": {
    "version": 1, "id": "placement-agent-r7-42", "node_id": "edge-1",
    "goal_id": "web-public", "proposal_id": "placement-agent-r7", "world_revision": 7, "lease_id": "lease-123",
    "idempotency_key": "web-public/placement-agent-r7/start-web-0",
    "issued_at": "2026-07-22T12:00:00Z", "expires_at": "2026-07-22T12:01:00Z",
    "action": {}
  },
  "key_id": "control-1",
  "signature": "<unpadded base64>"
}
```

The signature is Ed25519 over the exact bytes of `envelope`. The node verifies it before it decodes them, so signers do
not have to reproduce the JSON encoder of Go. The version of the envelope is independent of the goal API.

A node accepts an envelope if all of these hold:

- The key ID is trusted locally and the signature is valid. There are no unknown fields and no trailing content.
- The version is 1, and all identity fields are set. `node_id` is this node, and so is the node in the action, if set.
- It expires after it was issued, at most 5 minutes later. The server issues envelopes for 60 seconds.
- The clock of the node is at most 30 seconds before `issued_at`, and before `expires_at`.

An encrypted secret file travels in `file`, unsigned. The node accepts it only with the digest that the action names.

### Response and idempotency

A node returns exactly one response for each envelope. A failed action does not end the session.

```json
{
  "envelope_id": "placement-agent-r7-42",
  "result": {
    "envelope_digest": "<hex SHA-256 of the authorized work>",
    "evidence": {"kind": "allocation.running", "target": "web-0", "observed": {"pid": "1234"}},
    "attested": {"evidence_bytes": "<base64>", "node_id": "edge-1", "signature": "<base64>"}
  }
}
```

A failure has `error` in place of `result`. Its `envelope_id` is not authenticated. Use it only for correlation.

The node keeps a durable ledger of results. The same key with the same work returns the stored result without executing
it, and with other work is rejected. The key consists of epoch, goal, proposal and action. The digest covers node, goal,
proposal, key and action, but not the envelope ID and times, so a retry in a new envelope is recognized.

### Sessions

- Each direction carries one JSON value per line, at most 4 MiB. A malformed or larger message ends the session.
- The server sends a node one change at a time, and signs it on sending. A node processes at most 32 requests at once.
- **Answer times.** A probe or image lookup has 30 seconds and a restart 4 minutes. An image pull, snapshot, backup or
  volume transfer has 35 minutes. Everything else has 2 minutes.
- An image pull or lookup that takes too long is withdrawn, and the session continues. Any other missing answer ends the
  session, and so does an unrequested one. The action is retried with the same idempotency key.
- A reconnecting node replaces its previous session. It waits up to 1 second at first, and at most 30 seconds.

### Node enrollment

A node and the server authenticate each other before any action is sent:

![Node A sends its ID and a fresh ephemeral key. The server signs first. The node checks that signature and signs a proof. The server checks the proof against the enrolled key for node-a before it accepts the connection.](assets/enrollment.svg)

- **Server first.** Its signature covers the node ID, a 32-byte nonce, both ephemeral keys, its key ID and its epoch.
  The node continues only if it already trusts the key.
- **Node second.** It signs the same values and its build version. The proof must name the node ID of the `hello`, and
  the key must be enrolled. Each signature states its purpose, so it cannot be used as the other one.
- **Encryption.** Both sides derive one ChaCha20-Poly1305 key per direction from an X25519 exchange with ephemeral keys.
- **Limits.** 10 seconds for the handshake, and 16 KiB in each direction. Rejections are generic: see the server log.
- **Versions.** This is handshake version 2, and a node offers no other. A server also accepts version 1, in which it
  does not authenticate itself, so that it can be upgraded first. It sends such a node no action with newer fields.

### Controller epochs

A restored backup or a promoted standby has the same event log, key and nodes as the controller it replaces. An epoch
tells them apart: a number and 128 random bits, recorded as `epoch.started`. `a4s recovery restore`, `a4s restore`,
`a4s takeover`, and the promotion in the server package start a new one.

The server names its epoch in the handshake. The node stores the latest one in `--controller-state` before it executes
anything for it. It rejects every epoch with a lower number, and another one with the same number, as after a second
restore of the same backup. It reports its epoch, signed, and the rejected controller stops acting on all nodes.

**A replaced controller continues to control nodes that only it can reach,** because it learns of its successor only
from a node that has met both. Stop it before you promote another one.

### Replication

A [standby](operations.md#run-a-standby) requests records from the operator API, at most 500 in one batch. The server
signs the last hash of each batch with the nonce of the request, in the header `X-A4s-Head`. The standby computes every
hash itself and stores a batch only if the result matches. A different history is a permanent error. Promotion requires
a valid chain that is not behind the head in the shared anchor.

### Signatures

All signatures are Ed25519. Except in the handshake, they cover the transmitted bytes and are verified before decoding.

- **Operator API requests** carry a signature in the header `A4s-Signature`. It covers method, path, body digest and
  nonce, is valid for at most 5 minutes, and can be used once.
- **Image attestations** are signed by a build signer key and cover digest, builder, build time, and an optional expiry.
- **Controller keys.** A node trusts the `active` and `accepted` keys of its keyset, not the `retired` ones.

## Service discovery and gateways

A replica is an endpoint of its service if it has an unexpired readiness measurement and an address, and its goal
declares a port. Endpoints are computed from the world and cannot be proposed. The port of the workload is the one that
is dialed. The port of the route is the one that the gateway listens on.

### Names and policies on a node

A node has one set of service names and one network policy. Both are computed from all goals and replaced as a whole.

| Case | Behavior |
| --- | --- |
| Withdrawn goal | Counts until another goal takes over the workload, because it still runs |
| Invalid policy | Blocks its own goal, and the workload is denied everything. Other goals are not affected |
| Replica with a policy | Created and started only on a node that reports the current policy. The network planner sends it there first. The policy contains every workload that has one, so placing a replica does not change it |
| New session | Names and rules are sent again, because they may be lost |
| Node without a resolver | Reports it and is not asked again in this session. The goal can still be met |
| Node without a firewall, or with `--nft-dry-run` | A goal with a policy is not met and names the node. A replica that already runs there continues unfiltered, without a service name or route. It is not stopped if its successor could not start anywhere |

### Gateway routing

A gateway sends requests to every ready replica that its node can reach, in equal shares, or in those of a
[canary](#canary). It reaches replicas on another node if that node has `address` and `gateway_port` in the inventory
and both nodes serve names. See [services across nodes](node-runtime.md#services-across-nodes).

| Case | Behavior |
| --- | --- |
| `route.node` is set | Only that node serves the route. While it is down, the goal is not met |
| `route.node` is not set | The route stays on its node while that node is reachable and reaches a ready replica. A new route goes to the first node by name that has a replica. So does the route of a lost node, and it does not return by itself. A public route needs a valid `public-route` approval to move |
| The route moves | The old gateway serves until the new one answers, and 10 minutes longer if the goal names the new node. No replica that it uses is stopped in that time, so updates wait. If `port`, `exposure`, `block`, `login` or `aliases` changed too, the old gateway stops as soon as the new one has the route |
| Caddy or the node restarts | Every 10 seconds the node compares the configuration of Caddy with the published routes and restores it, also without the server |
| `exposure` is `public` | Certificates from an ACME authority |
| `exposure` is `tailnet` | Certificates from the internal authority of Caddy. Only `100.64.0.0/10`, `fd7a:115c:a1e0::/48` and the node itself get an answer. Other connections are closed. Do not put anything that hides the client address in front of the gateway |

## Introspection

These functions read the event log and the world, and change nothing:

- **`Explain`** (`a4s explain`) returns every event that led to the state of a target, including proposals and
  decisions. The state is `serving`, `pending` (dispatched without a result), `failed`, `removed` or `unknown`.
- **`DryRun`** (`a4s plan`) runs the real planners and kernel. Steps that depend on a measurement are marked `assumed`.
- **`Diagnoser`** (`a4s diagnose`) returns why a goal is not met, most specific cause first. It can use a model, which
  has no grants and cannot create a proposal. See [model-assisted diagnosis](security.md#model-assisted-diagnosis).

## Features that are not enabled

The kernel validates these goals and actions, and tests cover them. In the shipped programs, the server runs no planner
that proposes storage actions, and `a4s node` starts without the database and agent capabilities.

### Storage actions

Use a [backup job](apps.md#back-up-data) instead. The target is the volume, or the node for `collect_images`.

| Action | Kernel checks | Node behavior | Evidence |
| --- | --- | --- | --- |
| `snapshot_volume` | The volume is detached. Not for a volume of an `engine` | Copies the volume and computes a checksum. Snapshots are immutable | `volume.snapshotted` |
| `backup_snapshot` | The snapshot is recorded | Verifies the checksum and copies the snapshot to `--backup-root`, which must be outside the volume root | `volume.backed_up` |
| `verify_backup` | The snapshot is recorded | Restores into scratch space and compares the checksum, without touching the volume. Uses the backup if there is no local snapshot | `volume.backup_verified` |
| `restore_snapshot` | The snapshot is recorded, the volume is detached, `restore-volume` is approved | Verifies the checksum, restores beside the volume, verifies again, and swaps | `volume.restored` |
| `prune_snapshots` | `retain` is at least 1. No handoff is in progress | Keeps the newest `retain` snapshots, at least one. Removes older ones even if they were backed up. `dry_run` only lists | `volume.snapshots_pruned` |
| `database_backup` | The workload has an `engine`. The volume is attached | Runs `pg_basebackup` against the live database. The result is a snapshot | `database.backed_up` |
| `collect_images` | `protected` contains every image that a replica or job uses | Removes all other images. `dry_run` only lists | `images.collected` |

An action names the recorded checksum of its snapshot, and the evidence repeats it. The snapshot must exist beforehand.

### Volume handoff

The design moves a volume to another node in four phases, each entered on evidence: `volume.quiesced`,
`volume.snapshotted`, `volume.transferred` and `volume.adopted`.

![Proposed handoff for researcher-memory. The source remains the owner while a verified snapshot is transferred and checked. Only adoption moves ownership. Today, the workload stays on the node with its volume.](assets/volume-handoff.svg)

- `quiesce_volume` requires a detached volume, and a target node that is reachable and not cordoned.
- `transfer_volume` and `adopt_volume` name the declared target, and the snapshot and checksum of the handoff. They need
  separate proposals. The target proves the transfer by reproducing the checksum.
- All three require a valid `move-volume` approval, and both nodes the same `--backup-root`.
- The source owns the volume until adoption, which increases the generation. Until then, the workload cannot run.
- **Gap:** the server sends `quiesce_volume` to the target node, which rejects it because it does not have the volume. A
  handoff therefore cannot complete between two nodes yet.

### Database engines

`engine` supports `postgres`. It requires a volume and one replica, and excludes `runtime` and `schedule`. Readiness is
a `database` probe that runs a query. `a4s node` cannot answer that probe, so a goal with `engine` does not become
ready. Run a database without `engine`, as in [postgres.json](../examples/postgres.json).

### Agent workloads

`runtime` declares a workload with budgets, tool grants and queues. The design is in
[Agent budgets](agent-workloads.md). Today, [run agents as ordinary workloads](agents.md). Validation enforces:

- `name` is `a4s.agent/v1`. `provider` and `model` are set. `engine`, `schedule`, `update`, `containers` are rejected.
- All four budget ceilings are positive. Zero does not mean unlimited.
- At most 32 tools, each with a unique name and a `scope`. `queue` names a queue of this workload in the inventory.

It adds two actions, and the evidence kinds `agent.ready`, `agent.spent`, `queue.observed` and `provider.reachable`:

- `grant_tools` (`agent.tools_granted`): The replica is `created`. Each tool equals one of the goal, including scope and
  `mutating`. Mutating tools require an `agent-mutating-tools` approval.
- `drain_allocation` (`agent.draining`, `allocation.drained`): The replica runs. An agent with a task stops only after a
  drain, in a later proposal, unless its budget is exhausted.

## Versioning

`v1alpha1` has no compatibility guarantee. [Version compatibility](upgrading.md#version-compatibility) lists which
versions of server and node work together. For changes to the protocol:

- An additive JSON change has an explicit default and tests. Removing, renaming or redefining a field requires a new API
  or envelope version, and an entry in the [changelog](../CHANGELOG.md). Unknown fields stay rejected.
- A new action requires kernel policy, simulation, node behavior, evidence, grants, tests and a security review.
