# Goal reference

All fields of a goal, API `a4s.io/v1alpha1`. The [control protocol](control-protocol.md) describes how the fields work
together. The [examples](../examples) contain complete goals.

a4s rejects a goal with an unknown field. To complete and check goals in an editor, refer to the
[JSON Schema](goal.schema.json):

```json
{"$schema": "https://raw.githubusercontent.com/arcbjorn/a4s/master/docs/goal.schema.json"}
```

A field is optional unless its description says that it is required. A duration is a string such as `90s`, `15m` or `36h`.

This page is generated from the Go types in `control/`. To change it, edit their comments and run
`go run ./scripts/schema`.

## Goal

Goal declares one workload and, optionally, the route that publishes it.

| Field | Type | Description |
| --- | --- | --- |
| `api_version` | string | **Required.** Version of the goal format. One of `a4s.io/v1alpha1`. |
| `id` | string | **Required.** Unique identifier of the goal. Lowercase letters, digits and dashes, at most 63 characters. Submitting a goal with an existing `id` replaces that goal. |
| `objective` | string | **Required.** Purpose of the workload, in plain language. Recorded in the event log and not used for authorization. Must not be empty. |
| `workload` | [WorkloadSpec](#workloadspec) | **Required.** The service, job or agent to run. |
| `route` | [RouteSpec](#routespec) | Publishes the workload through a gateway. Default: the workload is reachable only from other workloads and from its node. Rejected for a job. |
| `constraints` | [Constraints](#constraints) | Nodes that may run the workload. |
| `canary` | [Canary](#canary) | Shifts traffic to a new image in steps. Default: each new replica receives an equal share of traffic as soon as it is ready. Requires a route and at least two replicas. |
| `update` | [ImageUpdate](#imageupdate) | Deploys new images from the registry automatically. Default: the goal runs the image that it names. Rejected for jobs, agents, workloads with several images, attested images, and on a server with `--require-signed-images`. |
| `updated` | [UpdateState](#updatestate) | Result of following the registry. Written by the server and rejected in a submitted goal. |
| `kubernetes` | [KubernetesForm](#kubernetesform) | Kubernetes objects that the goal was converted from. Does not affect any decision. |

## WorkloadSpec

WorkloadSpec describes what to run, in one of two forms. The short form is a single container, declared with `image`, `port`, `resources`, `gpu`, `command`, `args`, `env`, `files` and `user`. The long form declares each container in `containers`, and rejects those fields.

| Field | Type | Description |
| --- | --- | --- |
| `name` | string | **Required.** Unique name of the workload. Other workloads reach it as `NAME.a4s.internal`. Lowercase letters, digits and dashes, at most 63 characters. |
| `image` | string | Container image pinned by digest, as in `registry.example/app:1.4@sha256:DIGEST`. The tag is informational. Required unless `containers` is set. |
| `replicas` | integer | Required. Number of replicas, at least 1. A workload with volumes has exactly 1. |
| `port` | integer | TCP port that the process listens on, 1 to 65535. Required for a service in the short form, optional for jobs and agents. With `containers`, set `ports` on each container instead. |
| `resources` | [Resources](#resources) | CPU and memory of each replica. a4s reserves them on the node and enforces them as limits. Required unless `containers` is set. |
| `gpu` | [GPURequest](#gpurequest) | GPUs of each replica. With `containers`, set it on the container that uses them. |
| `privileged` | bool | Must be `false`. a4s does not run privileged containers. |
| `stateful` | bool | Marks a workload that keeps data. Requires `volumes` and exactly one replica. A workload with volumes is treated as stateful even if this is `false`. |
| `command` | list of string | Replaces the entrypoint of the image and drops its default arguments. At most 128 entries. `command`, `args`, `env` and `files` are limited to 64 KiB together. |
| `args` | list of string | Replaces the default arguments of the image. At most 128 entries. |
| `env` | list of [EnvVar](#envvar) | Environment variables, at most 128. They extend and override those of the image. |
| `files` | list of [ConfigFile](#configfile) | Text files to mount read-only in the container, at most 128. |
| `user` | string | Numeric user ID that the process runs as, optionally with a group ID, as in `1000:1000`. Default: the user of the image. Required in production, where root needs a grant. A node that runs with `--run-as` overrides it. |
| `secrets` | list of [SecretRef](#secretref) | Encrypted secrets that the workload uses. A goal contains references and never values. |
| `volumes` | list of [VolumeRef](#volumeref) | Persistent directories on the node. Require exactly one replica, which runs on the node that holds the data. Replacing the replica of a service needs the `destroy-stateful` approval or a grant. |
| `engine` | string | Database engine that the workload runs. Only `postgres` is accepted. Not enabled in `a4s node`: a goal that sets it never becomes ready. Omit it to run a database as a service. |
| `runtime` | [AgentRuntime](#agentruntime) | Budget and tools of an AI agent. Not enabled in `a4s server` and `a4s node`: a goal that sets it can be simulated but not run. Omit it to run an agent as a service or a job. |
| `policy` | [NetworkPolicy](#networkpolicy) | Connections that the workload accepts and opens. An empty policy denies all of them, except those that a4s requires. Default: traffic is not filtered. Required in production. |
| `schedule` | [Schedule](#schedule) | Runs the workload as a job instead of a service. A run succeeds when its container exits with code 0. |
| `node_loss` | string | Action when the node of a replica is unreachable for 5 minutes: `replace` starts a replacement on another node, `wait` keeps the replica assigned to its node. Default: `replace`, or `wait` for a workload with volumes, which rejects `replace`. `wait` also prevents two versions from running at once during an update. One of `replace`, `wait`. |
| `placement` | [Placement](#placement) | Distribution of the replicas across failure domains. Default: no restriction. |
| `attestation` | [SignedAttestation](#signedattestation) | Signed statement of the builder that it produced the image, verified before the image is pulled. Required on a server with `--require-signed-images`, the default in production. |
| `rollback_attestation` | [SignedAttestation](#signedattestation) | Signed statement for the image that an approved rollback returns to. |
| `containers` | list of [WorkloadContainer](#workloadcontainer) | Selects the long form: the 1 to 8 containers that run side by side in each replica. They share one address. The first port of the first container is the port of the workload. |
| `init` | list of [InitStep](#initstep) | Steps that run in order before the containers start, at most 8. Each must exit with code 0. Requires `containers`, and is rejected for a job. |
| `configs` | list of [Config](#config) | Text files that containers can mount, at most 128, with at most 64 KiB each and 192 KiB together. Requires `containers`. |
| `scratch` | list of [ScratchVolume](#scratchvolume) | Temporary directories that start empty: in memory for one container, or on disk for the whole replica. Requires `containers`. |
| `host_paths` | list of [HostPath](#hostpath) | Directories and files of the node that containers can mount. Each needs a grant in the workload policy of the server and in the container ceiling of the node. Requires `containers`. |
| `dns` | [DNSConfig](#dnsconfig) | Additional settings for name resolution. Requires `containers`. |
| `services` | list of [ServiceAlias](#servicealias) | Additional names of the workload below `cluster.local`, at most 16, for applications that were written for Kubernetes. Requires `containers`. |
| `models` | [ModelAccess](#modelaccess) | Language models that the containers can call through the model gateway of the node, which holds the API keys and enforces a budget. Requires `containers`. |
| `revision` | string | Arbitrary text of at most 256 bytes. Changing it replaces the replicas even if nothing else has changed. Requires `containers`. |
| `termination_seconds` | integer | Time that the containers have to exit after the stop signal, in seconds, 1 to 110. Default: 30. Requires `containers`. |
| `replace` | string | Update order for a workload with one replica. `start_first` (default) starts the new version before it stops the old one, if a node has room. `stop_first` never runs both at once. Workloads with volumes always stop first and reject `start_first`. |
| `start_order` | string | Order in which replicas start for the first time. `by_replica` starts a replica when all replicas with a lower number are ready, as some databases need it to form a cluster. A replica that already has a volume does not wait. Requires volumes with `each`. Default: no order. |
| `names` | list of string | Additional names below `cluster.local` that other workloads can have too, at most 16. A name leads to all ready replicas of these workloads on the node. Changing the names does not restart the workload. Used by the Kubernetes add-on for Services that select pods. |
| `health` | [Health](#health) | Time limits after which a4s repairs a replica that runs but does not serve. Default: 3 minutes after a start and 1 minute later on, or 10 minutes for both with volumes. |

## Resources

Resources is an amount of CPU and memory.

| Field | Type | Description |
| --- | --- | --- |
| `cpu_millis` | integer | **Required.** CPU in thousandths of a core. 1000 is one core. At least 1. |
| `memory_mb` | integer | **Required.** Memory in MiB. At least 1. |

## GPURequest

GPURequest selects the GPUs of a replica. All of them are of one kind and on one node.

| Field | Type | Description |
| --- | --- | --- |
| `count` | integer | Required. Number of GPUs, 1 to 64. |
| `kind` | string | Vendor and class, such as `nvidia.com/gpu` or `amd.com/gpu`. Default: any. |
| `memory_mb` | integer | Minimum memory of each GPU, in MiB. With `shared`, the amount that the replica uses on each GPU. Default: 0, no minimum. Required with `shared`. |
| `shared` | bool | Allows other shared workloads on the same GPUs as long as the sum of their `memory_mb` fits. The sum is accounted and not enforced: a process can use more. Default: `false`, exclusive use. |

## EnvVar

EnvVar is an environment variable with a value that is not secret.

| Field | Type | Description |
| --- | --- | --- |
| `name` | string | Required. Letters, digits and underscores, not starting with a digit, at most 128 characters. A name that indicates a credential, such as `DB_PASSWORD`, is rejected: use `secrets`. |
| `value` | string | Literal value. Stored in plain text in the goal and the event log. |

## ConfigFile

ConfigFile is a text file in the container with content that is not secret.

| Field | Type | Description |
| --- | --- | --- |
| `path` | string | Required. Absolute path in the container. Rejected: `/`, `/etc/hosts`, `/etc/resolv.conf`, and paths in `/proc`, `/sys`, `/dev` and `/.a4s`. |
| `content` | string | Text of the file. Stored in plain text in the goal and the event log. |
| `from` | string | File beside the goal document that holds the text, as a path relative to the document. Replaces `content`. |

## SecretRef

SecretRef refers to a secret. It never contains the value.

| Field | Type | Description |
| --- | --- | --- |
| `name` | string | Required. Identifier of the secret, unique within the workload. For a secret from `a4s seal`, the name that it was sealed under. Lowercase letters, digits, dots, dashes and underscores, at most 63 characters. |
| `version` | string | Pinned version: `sha256:` and the digest of the encrypted file, or the version given to `a4s seal`, at most 64 characters. Changing it replaces the replicas. Required unless `from` is set. |
| `from` | string | Encrypted file beside the goal document, as a path relative to the document. Replaces `version`. The file name must contain `.enc.`, as in `web.enc.yaml`. |
| `mount_path` | string | Absolute path of the file in the container. Required in the short form unless `env` is set. With `containers`, set the path in `mounts` instead. |
| `key` | string | Entry of the encrypted file to mount at `mount_path`. Required for an encrypted file unless `env` is set. With `containers`, set it in `mounts` or `env` instead. |
| `env` | list of string | Entries of the encrypted file that become environment variables of the same name, at most 128. Cannot be combined with `key` and `mount_path`. With `containers`, use `env` of the container instead. |
| `format` | string | Structure of the secret: `raw` is one value, `map` is a JSON object of values. Default: `raw`. Encrypted files require `map`. Requires `containers`. |

## VolumeRef

VolumeRef declares a volume of the workload: a directory on one node that outlives the replicas. a4s never deletes a volume.

| Field | Type | Description |
| --- | --- | --- |
| `name` | string | Required. Unique name of the volume. It belongs to one goal. Lowercase letters, digits and dashes, at most 63 characters. |
| `mount_path` | string | Absolute path in the container. Required in the short form. With `containers`, set the path in `mounts` instead. |
| `read_only` | bool | Mounts the volume without write access. Default: `false`. |
| `shared` | bool | Mounts a volume of another goal, which can keep writing to it. Requires `read_only`, and a workload with `schedule` or `containers`. The volume must exist. |
| `each` | bool | Gives each replica a volume of its own. Replica 0 has the volume `NAME`, replica 1 the volume `NAME-1`, and so on. Required for every volume of a workload with several replicas or with `every_node`. `each` replica can then be reached by its own name, such as `db-1.db.a4s.internal`. Default: `false`. |
| `as` | string | Set by the control plane for a volume that `each` made: the name in the goal. Rejected in a submitted goal. |
| `checksum` | string | Set by the control plane when it restores a snapshot. Has no effect in a goal. |
| `owner` | [VolumeOwner](#volumeowner) | User and group that own the volume. Applied only when the volume is created. Default: the user of the first container that writes to it. Requires `containers`. |
| `readers` | list of string | Other workloads that may mount this volume with `shared`, at most 8. Default: any job, and no service. |

## VolumeOwner

VolumeOwner is the owner of a volume at its creation. It does not change an existing volume.

| Field | Type | Description |
| --- | --- | --- |
| `uid` | integer | User ID, 0 to 2147483646. |
| `gid` | integer | Group ID, 0 to 2147483646. |
| `mode` | string | Permissions in octal. Default: `0750`. |

## AgentRuntime

AgentRuntime declares the budget and the tools of an AI agent. It is not enabled in `a4s server` and `a4s node`: a goal that uses it can be simulated but not run.

| Field | Type | Description |
| --- | --- | --- |
| `name` | string | Required. Runtime contract that the image implements. Only `a4s.agent/v1` is accepted. |
| `provider` | string | Required. Identifier of the model provider. The agent runs only on a node that can reach it. |
| `model` | string | Required. Identifier of the model. Use an exact version: a4s cannot detect that a provider has changed what an alias refers to. |
| `budget` | [Budget](#budget) | Required. Maximum consumption of one replica. The agent is stopped when it reaches any of the limits. |
| `tools` | list of [ToolGrant](#toolgrant) | List of the tools that the agent may call, at most 32. All other calls are denied. |
| `queue` | string | Work queue that the agent takes tasks from. Default: none, and each replica runs a single task. |

## Budget

Budget limits what one replica of an agent may consume. All fields are required and must be at least 1.

| Field | Type | Description |
| --- | --- | --- |
| `tokens` | integer | Maximum number of model tokens. |
| `cost_millis` | integer | Maximum cost, in thousandths of a currency unit. |
| `wall_seconds` | integer | Maximum elapsed time, in seconds. |
| `tool_calls` | integer | Maximum number of tool calls. |

## ToolGrant

ToolGrant allows an agent to call one tool.

| Field | Type | Description |
| --- | --- | --- |
| `name` | string | Required. Tool name, unique within the agent. |
| `scope` | string | Required. What the tool may access, such as a repository or a bucket prefix. |
| `mutating` | bool | Marks a tool that changes state outside a4s. Granting it requires the `agent-mutating-tools` approval. Default: `false`. |

## NetworkPolicy

NetworkPolicy lists the connections of a workload. All others are denied, except connections of the workload to itself, from its node, and to the name server of the node.

| Field | Type | Description |
| --- | --- | --- |
| `workload` | string | Name of the workload that the policy applies to. Default, and only accepted value: the workload of the goal. |
| `ingress` | list of [IngressRule](#ingressrule) | Sources that may connect to the workload. Default: none. |
| `egress` | list of [EgressRule](#egressrule) | Destinations that the workload may connect to. Default: none. |

## IngressRule

IngressRule allows connections from one source. Exactly one of `from_workload` and `from_cidr` is required.

| Field | Type | Description |
| --- | --- | --- |
| `from_workload` | string | Workload whose replicas may connect, on any node. |
| `from_cidr` | string | IPv4 range that may connect, such as `192.0.2.0/24`. For a workload on another node, the address of that node counts. |
| `port` | integer | TCP port to open. Default: the port of the workload. |

## EgressRule

EgressRule allows connections to one destination. Exactly one of `to_workload`, `to_host` and `to_cidr` is required.

| Field | Type | Description |
| --- | --- | --- |
| `to_workload` | string | Workload to connect to. If it has a network policy, its `ingress` must allow the connection too. |
| `to_host` | string | Host name on the internet to connect to, such as `api.github.com`, or `*.example.com` for all names below a domain. Requires `port`. The node opens the addresses that its DNS server returns for the name. Other names on the same address, as on a CDN, are then reachable too. |
| `to_cidr` | string | IPv4 range to connect to. `0.0.0.0/0` is the internet: a wide range excludes the private, tailnet (`100.64.0.0/10`) and link-local addresses in it. Allow those with a range of their own. |
| `port` | integer | TCP port to connect to. Default: any port. A host name requires `port`. A range outside `10.0.0.0/8`, `172.16.0.0/12` and `192.168.0.0/16` requires `port` or `any_port`. |
| `any_port` | bool | Allows all ports and protocols of `to_cidr`. A range then excludes the public addresses on the interfaces of the node, except their TCP ports 80 and 443. Cannot be combined with `port`. Default: `false`. |

## Schedule

Schedule turns a workload into a job. Exactly one of `cron`, `after` and `once` is required. A job cannot have a route, an `engine` or a `runtime`.

| Field | Type | Description |
| --- | --- | --- |
| `cron` | string | Times at which the job runs, in UTC, as `minute hour day-of-month month day-of-week`. Supports numbers, `*`, lists, ranges and steps, but not names of months and days. The day of the week is 0 (Sunday) to 6. |
| `after` | string | Workload of another job. This job runs once after each successful run of that one. |
| `once` | bool | Runs the job one time, when the goal is accepted, and again when the workload changes. A restart of the server or of a node does not repeat it. |
| `protects` | list of string | Workloads whose backup is proven by a success of this job. Set it on the job that restores and verifies the backup. `a4s check` and the backup metrics use it. |
| `deadline` | duration | Time limit of one run, including retries. Default: `1h`. |
| `concurrency` | string | Action when a run is due while another one is active: `forbid` (default) skips it, `replace` stops the active run. One of `forbid`, `replace`. |
| `completions` | integer | Number of replicas that must succeed in each run. Must equal `replicas` of the workload. Default: 1. |
| `retries` | integer | Number of failed replicas that one run may replace. Default: 0, and the first failure ends the run. |

## Placement

Placement spreads the replicas of a workload across failure domains. A node without a declared domain is a domain of its own.

| Field | Type | Description |
| --- | --- | --- |
| `max_per_domain` | integer | Maximum number of replicas in one failure domain. Default: 0, no limit. |
| `every_node` | bool | Runs one replica on each node that `constraints` allows, also on nodes that are added later. Requires `replicas` to be 1. A replica stays with its node: it is not replaced elsewhere, and a cordon does not stop it. The goal is met when all nodes that answer run it. Default: `false`. |

## SignedAttestation

SignedAttestation is a statement of a builder about an image, with its signature.

| Field | Type | Description |
| --- | --- | --- |
| `statement` | any | Required. The statement, exactly as it was signed. |
| `key_id` | string | Required. Identifier of the signing key, which must be among the image signers of the server. |
| `signature` | string | Required. Ed25519 signature of the statement, in base64. |

## WorkloadContainer

WorkloadContainer is one container of the long form.

| Field | Type | Description |
| --- | --- | --- |
| `name` | string | Required. Unique among the containers and init steps, and used in logs and metrics. Lowercase letters, digits and single dashes. |
| `image` | string | Required. Container image pinned by digest, as in `registry.example/app:1.4@sha256:DIGEST`. The tag is informational. |
| `attestation` | [SignedAttestation](#signedattestation) | Signed statement of the builder that it produced the image, verified before the image is pulled. Required on a server with `--require-signed-images`, the default in production. |
| `rollback_attestation` | [SignedAttestation](#signedattestation) | Signed statement for the image that an approved rollback returns to. |
| `command` | list of string | Replaces the entrypoint of the image and drops its default arguments. At most 64 entries of 4 KiB each. |
| `args` | list of string | Replaces the default arguments of the image. At most 64 entries of 4 KiB each. |
| `workdir` | string | Working directory, as an absolute path. Default: that of the image. |
| `env` | list of [ContainerEnv](#containerenv) | Environment variables, at most 128. They extend and override those of the image. |
| `ports` | list of [ContainerPort](#containerport) | TCP ports that the container listens on, each unique within the workload. |
| `user` | [ContainerUser](#containeruser) | Required. Numeric user and group that the process runs as. |
| `mounts` | list of [ContainerMount](#containermount) | Volumes, configs, secrets, scratch directories and host paths to mount, at most 32. |
| `requests` | [Resources](#resources) | Required. CPU and memory that a4s reserves on the node. |
| `limits` | [Resources](#resources) | Maximum CPU and memory that the container can use. Both values must be at least those of `requests`. Default: the same as `requests`. |
| `gpu` | [GPURequest](#gpurequest) | GPUs that the container uses. Allowed on one container of a workload, and on no init step. |
| `writable_root` | bool | Allows writes to the file system of the image. They are lost with the container. Default: `false`, read-only. |
| `add_capabilities` | list of string | Linux capabilities to add. Each needs a grant. Allowed: `CHOWN`, `DAC_OVERRIDE`, `DAC_READ_SEARCH`, `FOWNER`, `KILL`, `NET_BIND_SERVICE`, `NET_RAW`, `SETGID` and `SETUID`. |
| `shm_mb` | integer | Size of `/dev/shm` in MiB, 1 to 4096. It counts toward the memory limit. Default: 64. |
| `stop_signal` | string | Signal that asks the process to exit: `TERM`, `INT` or `QUIT`. Default: `TERM`. |
| `pre_stop_seconds` | integer | Not supported yet. A goal that sets it is rejected. |
| `ready` | [ProbeSpec](#probespec) | Readiness probe. Allowed on the first container only, and not for a job. Default: a TCP connection to the first port, or a running process if there is no port. |
| `startup` | [ProbeSpec](#probespec) | Not supported yet. A goal that sets it is rejected. |
| `live` | [ProbeSpec](#probespec) | Not supported yet. A goal that sets it is rejected. |

## ContainerEnv

ContainerEnv is an environment variable. Exactly one of `value`, `secret` and `from` is required.

| Field | Type | Description |
| --- | --- | --- |
| `name` | string | Required. Letters, digits and underscores, not starting with a digit, at most 128 characters. |
| `value` | string | Literal value, at most 4 KiB. Stored in plain text in the goal and the event log. Rejected for a name that indicates a credential, such as `DB_PASSWORD`: use `secret`. |
| `secret` | [SecretKey](#secretkey) | Reads the value from a secret. |
| `from` | string | Reads the value from the replica: `copy` is its name, `address` its IP address, `node` the identifier of its node, `nothing` an empty string. |
| `live` | bool | A change of `value` does not replace replicas that run. New replicas get the new value. Such a value is public, whatever the variable is called. Default: `false`. |

## SecretKey

SecretKey selects a value from one of the `secrets` of the workload.

| Field | Type | Description |
| --- | --- | --- |
| `name` | string | Required. The `name` of an entry in `secrets` of the workload. |
| `key` | string | Entry of the secret. Required if its `format` is `map`, rejected if it is `raw`. |

## ContainerPort

ContainerPort is a TCP port that a container listens on.

| Field | Type | Description |
| --- | --- | --- |
| `name` | string | Identifier for use in a probe, unique within the container. Lowercase letters, digits and dashes, at most 63 characters. |
| `port` | integer | Required. TCP port, 1 to 65535. |

## ContainerUser

ContainerUser is the numeric identity of a process. It is required because an image can run as root by default.

| Field | Type | Description |
| --- | --- | --- |
| `uid` | integer | Required. User ID, 0 to 2147483646. 0 is root and needs a grant. |
| `gid` | integer | Required. Primary group ID, 0 to 2147483646. |
| `groups` | list of integer | Supplementary group IDs, at most 16. |

## ContainerMount

ContainerMount mounts one source at a path. Exactly one of `volume`, `config`, `secret`, `scratch`, `host_path` and `files` is required.

| Field | Type | Description |
| --- | --- | --- |
| `volume` | string | The `name` of an entry in `volumes` of the workload. |
| `config` | string | The `name` of an entry in `configs` of the workload. Mounted read-only. |
| `secret` | string | The `name` of an entry in `secrets` of the workload. Mounted read-only. |
| `scratch` | string | The `name` of an entry in `scratch` of the workload. |
| `host_path` | string | The `name` of an entry in `host_paths` of the workload. |
| `key` | string | Entry of the secret. Required if its `format` is `map`, rejected if it is `raw`. |
| `path` | string | Required. Absolute path in the container. Rejected: `/`, `/etc/hosts`, `/etc/resolv.conf`, and paths in `/proc`, `/sys`, `/dev` and `/.a4s`. |
| `sub_path` | string | Relative path of a directory or file inside a volume or an on-disk scratch directory, mounted instead of the whole. Created as a directory if it does not exist. |
| `executable` | bool | Makes a file from a secret executable. Rejected for other sources: a config has its own `executable`. |
| `read_only` | bool | Mounts a volume or a host path without write access. Required if the source is read-only. Default: `false`. |
| `files` | list of [MountedFile](#mountedfile) | Builds a directory from configs and secrets, at most 128 files. It hides what the image has at this path. |

## MountedFile

MountedFile is one file of a directory that is built from configs and secrets. Exactly one of `config` and `secret` is required.

| Field | Type | Description |
| --- | --- | --- |
| `name` | string | Required. File path relative to the path of the mount. |
| `config` | string | The `name` of an entry in `configs` of the workload. |
| `secret` | string | The `name` of an entry in `secrets` of the workload. |
| `key` | string | Entry of the secret. Required if its `format` is `map`, rejected if it is `raw`. |
| `executable` | bool | Makes a file from a secret executable. Rejected for a config, which has its own `executable`. |

## ProbeSpec

ProbeSpec describes how a4s determines whether a container serves.

| Field | Type | Description |
| --- | --- | --- |
| `kind` | string | Required. Condition for success. `http`: a GET request returns status 200 to 399. `https`: the same over TLS, with any certificate. `tcp`: a connection opens. `exec`: a command exits with code 0. `process`: the process runs. One of `tcp`, `http`, `exec`, `process`. |
| `port` | string | The `name` of the container port, for `http`, `https` and `tcp`. Default: the first port. |
| `path` | string | Absolute path of the request, for `http` and `https`. Default: `/`. |
| `headers` | list of [ProbeHeader](#probeheader) | Request headers, for `http` and `https`, at most 8. |
| `command` | list of string | Program and arguments, for `exec`, at most 64 entries. It runs in the container, as its user and within its limits. |
| `period_seconds` | integer | Not supported yet. A goal that sets it is rejected: the server decides how often it probes. |
| `timeout_seconds` | integer | Time limit of one probe, in seconds, 1 to 30. Default: 3. |
| `failures` | integer | Consecutive failures until a ready replica counts as not ready, 1 to 120. Default: 3. A process that has ended counts at once. |
| `successes` | integer | Consecutive successes until a replica counts as ready, 1 to 10. Default: 1. |

## ProbeHeader

ProbeHeader is a request header of an HTTP probe.

| Field | Type | Description |
| --- | --- | --- |
| `name` | string | Required. Header name. One that indicates a credential is rejected. |
| `value` | string | Header value, at most 1024 bytes. Stored in plain text in the goal and the event log. |

## InitStep

InitStep is a container that must exit with code 0 before the containers of the workload start. It has the fields of a container, except that `ports`, `ready` and `gpu` are rejected.

| Field | Type | Description |
| --- | --- | --- |
| `name` | string | Required. Unique among the containers and init steps, and used in logs and metrics. Lowercase letters, digits and single dashes. |
| `image` | string | Required. Container image pinned by digest, as in `registry.example/app:1.4@sha256:DIGEST`. The tag is informational. |
| `attestation` | [SignedAttestation](#signedattestation) | Signed statement of the builder that it produced the image, verified before the image is pulled. Required on a server with `--require-signed-images`, the default in production. |
| `rollback_attestation` | [SignedAttestation](#signedattestation) | Signed statement for the image that an approved rollback returns to. |
| `command` | list of string | Replaces the entrypoint of the image and drops its default arguments. At most 64 entries of 4 KiB each. |
| `args` | list of string | Replaces the default arguments of the image. At most 64 entries of 4 KiB each. |
| `workdir` | string | Working directory, as an absolute path. Default: that of the image. |
| `env` | list of [ContainerEnv](#containerenv) | Environment variables, at most 128. They extend and override those of the image. |
| `ports` | list of [ContainerPort](#containerport) | TCP ports that the container listens on, each unique within the workload. |
| `user` | [ContainerUser](#containeruser) | Required. Numeric user and group that the process runs as. |
| `mounts` | list of [ContainerMount](#containermount) | Volumes, configs, secrets, scratch directories and host paths to mount, at most 32. |
| `requests` | [Resources](#resources) | Required. CPU and memory that a4s reserves on the node. |
| `limits` | [Resources](#resources) | Maximum CPU and memory that the container can use. Both values must be at least those of `requests`. Default: the same as `requests`. |
| `gpu` | [GPURequest](#gpurequest) | GPUs that the container uses. Allowed on one container of a workload, and on no init step. |
| `writable_root` | bool | Allows writes to the file system of the image. They are lost with the container. Default: `false`, read-only. |
| `add_capabilities` | list of string | Linux capabilities to add. Each needs a grant. Allowed: `CHOWN`, `DAC_OVERRIDE`, `DAC_READ_SEARCH`, `FOWNER`, `KILL`, `NET_BIND_SERVICE`, `NET_RAW`, `SETGID` and `SETUID`. |
| `shm_mb` | integer | Size of `/dev/shm` in MiB, 1 to 4096. It counts toward the memory limit. Default: 64. |
| `stop_signal` | string | Signal that asks the process to exit: `TERM`, `INT` or `QUIT`. Default: `TERM`. |
| `pre_stop_seconds` | integer | Not supported yet. A goal that sets it is rejected. |
| `ready` | [ProbeSpec](#probespec) | Readiness probe. Allowed on the first container only, and not for a job. Default: a TCP connection to the first port, or a running process if there is no port. |
| `startup` | [ProbeSpec](#probespec) | Not supported yet. A goal that sets it is rejected. |
| `live` | [ProbeSpec](#probespec) | Not supported yet. A goal that sets it is rejected. |
| `run` | string | When the step runs. `per_allocation` (default): once for each replica. `per_change`: once for each version of the init steps, such as a migration. `per_change` requires a workload with one replica. |
| `rerun` | string | Action when an attempt fails or its result is unknown. `ask` (default): the goal is blocked until an operator decides. `allowed`: the step can run again without a decision. |
| `max_attempts` | integer | Maximum number of attempts, 1 to 10. More than 1 requires `rerun` to be `allowed`. Default: 1. |
| `timeout_seconds` | integer | Time limit of one attempt, in seconds, 1 to 86400. Default: 600. |

## Config

Config is a text file that containers can mount.

| Field | Type | Description |
| --- | --- | --- |
| `name` | string | Required. Identifier that mounts refer to. Lowercase letters, digits and dashes, at most 63 characters. |
| `content` | string | Text of the file, at most 64 KiB. Stored in plain text in the goal and the event log. |
| `from` | string | File beside the goal document that holds the text, as a path relative to the document. Replaces `content`. |
| `executable` | bool | Makes the file executable. Default: `false`. |

## ScratchVolume

ScratchVolume is a temporary directory that starts empty.

| Field | Type | Description |
| --- | --- | --- |
| `name` | string | Required. Identifier that mounts refer to. Lowercase letters, digits and dashes, at most 63 characters. |
| `size_mb` | integer | Size limit of a directory in memory, in MiB, 1 to 1024. It counts toward the memory limit of the container. Required unless `on_disk` is set, which has no size limit and rejects it. |
| `on_disk` | bool | Stores the directory on the disk of the node. All containers and init steps of a replica can mount it, and it is kept until the replica is replaced. Default: `false`: in memory, for one container, and empty at each start of it. |

## HostPath

HostPath is a directory or file of the node that containers can mount.

| Field | Type | Description |
| --- | --- | --- |
| `name` | string | Required. Identifier that mounts refer to. Lowercase letters, digits and dashes, at most 63 characters. |
| `path` | string | Required. Absolute path on the node. The root directory and the directories of the kernel, of containerd and of a4s are rejected. |
| `write` | bool | Allows containers to write. Default: `false`, read-only. |

## DNSConfig

DNSConfig changes how containers resolve names.

| Field | Type | Description |
| --- | --- | --- |
| `servers` | list of string | Not supported yet. A goal that sets it is rejected: containers use the name server of the node. |
| `search` | list of string | Domains to append to a name with fewer than five dots, before the name itself is tried. At most 6. |

## ServiceAlias

ServiceAlias is an additional DNS name of a workload.

| Field | Type | Description |
| --- | --- | --- |
| `name` | string | Required. Full name below `cluster.local`, such as `store.shop.svc.cluster.local`. It can belong to only one goal. |
| `ports` | list of [ServicePort](#serviceport) | Port mappings, at most 32. |
| `replicas` | string | Also gives each replica a name below this one: with `db`, replica 1 is `db-1.NAME`. The same works with the name of the workload. Requires volumes with `each`. |

## ServicePort

ServicePort maps a port that clients use to a port that a container listens on. All names of a workload share one address, so a port can lead to only one container port.

| Field | Type | Description |
| --- | --- | --- |
| `port` | integer | Required. TCP port that clients connect to, 1 to 65535. |
| `to` | integer | Required. TCP port that a container listens on, 1 to 65535. |

## ModelAccess

ModelAccess gives a workload access to language models through the model gateway of its node. The containers get no key and need no internet access.

| Field | Type | Description |
| --- | --- | --- |
| `providers` | list of [ModelProvider](#modelprovider) | Required. `providers` that the workload can use, 1 to 16. |
| `budget` | [ModelBudget](#modelbudget) | Daily limits. Default: none. Usage is measured either way. |

## ModelProvider

ModelProvider is a service that runs language models: a known one, any other one with an OpenAI- or Anthropic-compatible API, or a workload.

| Field | Type | Description |
| --- | --- | --- |
| `name` | string | Required. A known provider: `anthropic`, `deepseek`, `gemini`, `groq`, `minimax`, `mistral`, `moonshot`, `openai`, `openrouter`, `qwen`, `xai` or `zai`. For any other name, set `base_url` or `workload`. The name is the first part of the path at the gateway. |
| `models` | list of [ModelGrant](#modelgrant) | Required. `models` that the workload can call, 1 to 64. All others are rejected. |
| `key` | [SecretKey](#secretkey) | API key, as an entry in `secrets` of the workload. The node adds it to each request. Required for a known provider. |
| `base_url` | string | Address of the API. For a known provider, scheme and host of another region, as in `https://api.moonshot.cn`. Otherwise the base URL in the documentation of the provider, as in `https://llm.example.com/v1`. Requires HTTPS, except for a private IPv4 address. |
| `format` | string | API format at `base_url`: `openai` (default) or `anthropic`. Rejected for a known provider. |
| `workload` | string | `workload` that serves the models, instead of `base_url`. If it has a network policy, its `ingress` must allow the connection. |

## ModelGrant

ModelGrant is a model that a workload can call.

| Field | Type | Description |
| --- | --- | --- |
| `name` | string | Required. Identifier of the model at the provider, or `*` for all models. |
| `price` | [ModelPrice](#modelprice) | `price` of the model. Required for a budget with `cost_millis_per_day`. |

## ModelPrice

ModelPrice is what a million tokens cost, in thousandths of a currency unit: 4000 is 4.00. a4s has no price list, because prices change.

| Field | Type | Description |
| --- | --- | --- |
| `input` | integer | `input` tokens. |
| `cached_input` | integer | `input` tokens that the provider read from its cache. Default: the price of `input`. |
| `cache_write` | integer | `input` tokens that the provider wrote to its cache. Default: the price of `input`. |
| `output` | integer | `output` tokens, including reasoning. |

## ModelBudget

ModelBudget limits what a workload uses per day, in UTC. The gateway rejects requests with status 429 once a limit is reached. Each node counts for the replicas that it runs.

| Field | Type | Description |
| --- | --- | --- |
| `tokens_per_day` | integer | Maximum number of tokens per day: input, cached input and output. |
| `cost_millis_per_day` | integer | Maximum cost per day, in thousandths of a currency unit. Requires a `price` for each model. |

## Health

Health sets when a4s repairs a replica that runs but does not serve. It restarts the replica up to twice, and then replaces one without volumes.

| Field | Type | Description |
| --- | --- | --- |
| `startup` | duration | Time that a replica has to become ready after its start, at most `24h`. Default: `3m`, or `10m` for a workload with volumes. |
| `unhealthy` | duration | Time that a replica may be not ready after it has served, at most `24h`. Default: `1m`, or `10m` for a workload with volumes. |
| `restart` | string | Set to `never` to turn off the repair, for example for a workload that takes hours to load its data. Default: replicas are repaired. |

## RouteSpec

RouteSpec publishes a workload under a host name.

| Field | Type | Description |
| --- | --- | --- |
| `host` | string | **Required.** DNS name that clients request, such as `app.example.com`. |
| `aliases` | list of string | Additional DNS names for the same route, at most 16, in lowercase. Each has its own certificate. `*.example.com` matches the names directly below `example.com`. |
| `port` | integer | **Required.** TCP port that the gateway listens on, usually 443. On 80 it serves plain HTTP without a certificate. |
| `exposure` | string | **Required.** Clients that may connect. `public`: any client, with a certificate from a public authority. Requires the `public-route` approval. `tailnet`: only clients in the tailnet, with a certificate that the gateway issues. One of `tailnet`, `public`. |
| `node` | string | Identifier of the node whose gateway serves the route, which must be the one that DNS points to. No other node takes over. Default: a4s chooses. Required with `path` and in production. |
| `block` | list of [RouteRule](#routerule) | Requests that the gateway answers with status 404 instead of forwarding them, at most 32 rules. |
| `hsts` | [HSTS](#hsts) | Adds a `Strict-Transport-Security` header to every response and replaces that of the workload. Rejected on port 80. |
| `login` | [RouteLogin](#routelogin) | Requires a user name and a password before a request reaches the workload. Rejected on port 80. |
| `path` | string | Limits the route to this path and everything below it, such as `/reports`. The workload receives the full path. Goals with different paths can share a host if `node`, `port` and `exposure` are the same. At most 128 characters, without a slash at the end. |
| `max_body_kb` | integer | Maximum size of a request body, in KiB. Default: 0, no limit. |
| `expect` | list of [RouteCheck](#routecheck) | Checks that the route must pass to count as reachable, at most 8. Default: any response except status 502, 503 and 504. |

## RouteRule

RouteRule selects requests that the gateway answers with status 404 and does not forward. A request is blocked if it matches everything that the rule sets. `path` or `header` is required.

| Field | Type | Description |
| --- | --- | --- |
| `path` | string | Exact path, or a prefix if it ends in `*`. Matching ignores case. |
| `header` | string | Request header that must be present, with any value. |
| `unless` | string | Regular expression for the value of `header`. A request is forwarded if the whole value matches. |

## HSTS

HSTS tells browsers to use only HTTPS for a host (RFC 6797). Browsers keep the rule after the field is removed. To revoke it, set `max_age` to `0s`.

| Field | Type | Description |
| --- | --- | --- |
| `max_age` | duration | Required. Time that browsers keep the rule after each response, from `0s`, which revokes it, to `17520h` (two years). |
| `include_subdomains` | bool | Extends the rule to all names below the host, including those that a4s does not serve. Default: `false`. |

## RouteLogin

RouteLogin protects a route with a user name and a password (HTTP Basic, RFC 7617). The password must have 12 to 72 characters.

| Field | Type | Description |
| --- | --- | --- |
| `user` | string | Required. Name that clients log in with: letters, digits and any of `. _ @ -`, at most 64 characters. |
| `secret` | string | Required. Identifier of the secret that holds the password. For a secret from `a4s seal`, the name that it was sealed under. |
| `version` | string | Pinned version: `sha256:` and the digest of the encrypted file, or the version given to `a4s seal`. The node that serves the route must be able to decrypt it. Required unless `from` is set. |
| `from` | string | Encrypted file beside the goal document, as a path relative to the document. Replaces `version`. The file name must contain `.enc.`, as in `web.enc.yaml`. |
| `key` | string | Entry of the encrypted file that holds the password. Required for an encrypted file, rejected for a secret from `a4s seal`. |
| `except` | list of string | Paths that need no login, at most 16. A `*` at the end matches everything that starts with the path. The start of the route always needs it. |

## RouteCheck

RouteCheck is a GET request to the route and the response that it must return.

| Field | Type | Description |
| --- | --- | --- |
| `path` | string | Absolute path to request. Default: the start of the route. |
| `status` | integer | Expected status code, 200 to 599. Redirects are not followed. Default: 200. |
| `contains` | string | Text that must appear in the first 256 KiB of the body. At most 256 bytes. |
| `headers` | map to string | Response headers that must be present, at most 16, each with its exact value or `*` for any value. |
| `within_ms` | integer | Time limit for the complete response, in milliseconds, 1 to 5000. Default: 5000. |
| `certificate_days` | integer | Minimum remaining validity of the certificate, in days, 1 to 60. Allowed only for a public route on a port other than 80. Default: not checked. |

## Constraints

Constraints restrict the nodes that may run a workload. A node must satisfy all of them.

| Field | Type | Description |
| --- | --- | --- |
| `required_labels` | map to string | Labels that the node must have in the inventory of the server, with exactly these values. |
| `allowed_nodes` | list of string | Identifiers of the nodes that may run the workload. Default: any node. Required in production. |

## Canary

Canary shifts traffic to a new version in steps.

| Field | Type | Description |
| --- | --- | --- |
| `steps` | list of integer | Required. Percentages of traffic for the new version, from 1 to 100 and strictly increasing. The last one must be 100. |
| `hold_for` | duration | Time that a step must stay healthy before the next one starts. No other replica is replaced until then. Default: 0, and the next step starts as soon as the replicas are ready. |

## ImageUpdate

ImageUpdate selects the image to follow in the repository of the goal's image. Exactly one of `tag` and `versions` is required.

| Field | Type | Description |
| --- | --- | --- |
| `tag` | string | Follows this tag to whatever image it refers to, such as `latest`. |
| `versions` | string | Follows the highest release: `*` for all, `1` for 1.x.y, `1.4` for 1.4.x. Only tags of the form `1.4.2` and `v1.4.2` count. a4s never moves to a lower release. |
| `trial` | duration | Time that a new image has to make progress, and that it must then serve before a4s accepts it. If it fails, the previous image is restored. From `1m` to `24h`. Default: `10m`. |
| `with_data` | bool | Allows updates of a workload with volumes, and is required for one. There is no trial and no automatic rollback, because an older version may not read data that a newer one has changed. |

## UpdateState

UpdateState records the result of following a registry. The server writes it. A submitted goal that contains it is rejected.

| Field | Type | Description |
| --- | --- | --- |
| `pinned` | string | Reference of the image that the submitted goal names. |
| `version` | string | Tag of the current image. Empty if it is the pinned one. |
| `before` | [ImageVersion](#imageversion) | Previous image, while the current one is on trial. |
| `undone` | bool | Whether the last update failed and the previous image was restored. |
| `refused` | list of [RefusedImage](#refusedimage) | Images that failed their trial, at most the last 5. |

## ImageVersion

ImageVersion is an image and the tag that it was found under.

| Field | Type | Description |
| --- | --- | --- |
| `image` | string | Reference with the digest. |
| `version` | string | Tag that the image was found under, if any. |

## RefusedImage

RefusedImage is an image that failed its trial. a4s tries it once more after 24 hours.

| Field | Type | Description |
| --- | --- | --- |
| `image` | string | Reference with the digest. |
| `version` | string | Tag that the image was found under, if any. |
| `at` | time | Time of the last failure. |
| `times` | integer | Number of failures. |

## KubernetesForm

KubernetesForm holds the Kubernetes objects that a goal was converted from. It does not affect any decision.

| Field | Type | Description |
| --- | --- | --- |
| `namespace` | string | Kubernetes namespace of the objects. a4s has no namespaces. |
| `object` | string | Set by the Kubernetes API add-on: the object that the goal follows, such as `Deployment/web`. `objects` of other names or namespaces cannot take over the goal. |
| `objects` | list of any | Original objects, without the fields that a cluster adds. At most 64, with 256 KiB together. A Secret must not contain values. |
| `live` | bool | Set by the Kubernetes API add-on for a goal that follows an object in that API. The add-on changes and removes only such goals. |
