# Goal reference

Every field of a goal, API `a4s.io/v1alpha1`. This page is generated from the code by `go run ./scripts/schema`: do not
edit it. How the fields work together is in the [control protocol](control-protocol.md), and
[examples](../examples) has whole goals.

Editors complete and check a goal that says where its [schema](goal.schema.json) is:

```json
{"$schema": "https://raw.githubusercontent.com/arcbjorn/a4s/master/docs/goal.schema.json"}
```

A field that is not listed here is refused.

## Goal

| Field | Type | |
| --- | --- | --- |
| `api_version` | string | **Required.** `api_version` is the version of this format. One of `a4s.io/v1alpha1`. |
| `id` | string | **Required.** `id` is the name of the goal: small letters, digits and dashes, at most 63. Submitting another goal with the same name replaces it. |
| `objective` | string | **Required.** `objective` says in words what this is for. It goes into the event log and decides nothing. |
| `workload` | [WorkloadSpec](#workloadspec) | **Required.** `workload` is what runs. |
| `route` | [RouteSpec](#routespec) | `route` is where it is served over HTTPS. Without one it can only be reached by other workloads and by its node. |
| `constraints` | [Constraints](#constraints) | `constraints` limits where it may run. |
| `canary` | [Canary](#canary) | `canary` declares gradual traffic shifting when this goal's image changes. Absent means a new replica takes an equal share as soon as it is ready, which is the existing behaviour. |
| `update` | [ImageUpdate](#imageupdate) | `update` has the goal follow its image's registry. Absent means it runs the image it names until somebody names another one. |
| `updated` | [UpdateState](#updatestate) | `updated` is what that has led to. The server keeps it. |
| `kubernetes` | [KubernetesForm](#kubernetesform) | Kubernetes is where this goal stands in Kubernetes, if it does, and what was said there that it cannot say itself. Nothing is decided by it. |

## WorkloadSpec

| Field | Type | |
| --- | --- | --- |
| `name` | string | **Required.** `name` is under which name others find it, as name.a4s.internal. It is that of the goal in most cases. |
| `image` | string | `image` is what runs, by its digest: a tag in front of that is for people and for updates. |
| `replicas` | integer | `replicas` is how many copies there are, 1 at least. |
| `port` | integer | `port` is the TCP port the process listens on. A job needs none. |
| `resources` | [Resources](#resources) | `resources` are what one copy gets. The memory is a limit, the processor a share. |
| `gpu` | [GPURequest](#gpurequest) | `gpu` asks for graphics processors. With containers it belongs in the one that uses them. |
| `privileged` | bool | `privileged` has to be false. Nothing in a4s runs a container with the rights of its host. |
| `stateful` | bool | `stateful` says that the workload keeps data. It has a volume then, and exactly one copy. |
| `command` | list of string | `command` replaces the image's entrypoint. Naming one also drops the image's default arguments, which were written for the entrypoint it replaces. |
| `args` | list of string | `args` replaces the image's default arguments. |
| `env` | list of [EnvVar](#envvar) | `env` adds to the image's environment, or overrides a variable it sets. |
| `files` | list of [ConfigFile](#configfile) | `files` are configuration files bound read-only into the container. |
| `user` | string | `user` is who the process runs as, in place of the image's own: a user id, and a group id after a colon. A node that sets one for everything has the last word. |
| `secrets` | list of [SecretRef](#secretref) | `secrets` names material this workload needs. Only references appear here. |
| `volumes` | list of [VolumeRef](#volumeref) | `volumes` names durable storage this workload needs. A workload declaring volumes is stateful, which changes what the kernel will authorize. |
| `engine` | string | `engine` names a database engine when this workload is one. A database is not a generic container: its files are inconsistent when copied while it runs, and it is ready only when it accepts connections. Declaring the engine is what lets the kernel and agents treat it correctly. |
| `runtime` | [AgentRuntime](#agentruntime) | `runtime` describes an agent workload when this workload is one. An agent is not a generic container: its cost is tokens rather than cpu-seconds, it is ready only when it can reach a model provider with budget remaining, and it acts on the world through granted tools rather than through its network. Declaring the runtime is what lets the kernel and agents treat it correctly. |
| `policy` | [NetworkPolicy](#networkpolicy) | `policy` declares who may reach this workload and where it may connect. |
| `schedule` | [Schedule](#schedule) | `schedule` declares this workload as scheduled or batch work rather than a service. A scheduled workload runs when due and completes when its container exits successfully, so an exit is a success rather than the failure it would be for a service. |
| `node_loss` | string | `node_loss` decides what happens to a replica whose node stops answering for longer than NodeFailureGrace. Empty means "replace" for a workload without durable data. One with durable data always waits for its node. One of `replace`, `wait`. |
| `placement` | [Placement](#placement) | `placement` declares how replicas must spread across failure domains. Absent means unconstrained, which is what every goal written before this existed asked for. |
| `attestation` | [SignedAttestation](#signedattestation) | `attestation` is a build signer's signed statement that this image is one they produced. It travels with the goal rather than being fetched, because a control plane that resolved provenance over the network would have made image trust depend on a service being reachable. |
| `rollback_attestation` | [SignedAttestation](#signedattestation) | `rollback_attestation` covers the approved recovery image independently. |
| `containers` | list of [WorkloadContainer](#workloadcontainer) | `containers` run side by side for as long as the allocation does. The first port of the first one is the port of the service. |
| `init` | list of [InitStep](#initstep) | `init` are steps that run one after the other before the containers start. |
| `configs` | list of [Config](#config) | `configs` are text files that containers can mount. |
| `scratch` | list of [ScratchVolume](#scratchvolume) | `scratch` are directories for what nobody misses later: in memory for one container, or on the disk for all containers of a copy. |
| `host_paths` | list of [HostPath](#hostpath) | `host_paths` are directories of the node. Each needs a grant. |
| `dns` | [DNSConfig](#dnsconfig) | `dns` adds to how names are looked up. The name server is always that of the node. |
| `services` | list of [ServiceAlias](#servicealias) | `services` are further names of the workload, and ports that lead to one of its own. |
| `revision` | string | `revision` is any text. Another one replaces the copies, even if nothing else changed. |
| `termination_seconds` | integer | `termination_seconds` is how long the containers may take to end once they were asked. |
| `replace` | string | `replace` is "stop_first" for a workload that must never run twice at once, not even for an update. Otherwise the new version starts beside the old one where it can. |
| `health` | [Health](#health) | `health` says when a copy that runs and does not serve is repaired. Absent means the defaults. |

## Resources

| Field | Type | |
| --- | --- | --- |
| `cpu_millis` | integer | **Required.** `cpu_millis` are thousandths of a processor. |
| `memory_mb` | integer | **Required.** `memory_mb` is memory in megabytes. |

## GPURequest

GPURequest says which graphics processors one copy gets.

| Field | Type | |
| --- | --- | --- |
| `count` | integer | `count` is how many. |
| `kind` | string | `kind` is whose they are, such as "nvidia.com/gpu" or "amd.com/gpu". An image is made for one of them as a rule. Without it any will do, and all of them are of the same kind. |
| `memory_mb` | integer | `memory_mb` is how much memory each of them has to have, in megabytes. With `shared` it is how much the copy takes of each. |
| `shared` | bool | `shared` lets other copies that say so too use the same ones at the same time, as long as what they all take fits. That is counted and not enforced: a GPU does not keep a program from using more. Without it the copy has them alone. |

## EnvVar

EnvVar is one non-secret environment variable.

| Field | Type | |
| --- | --- | --- |
| `name` | string | `name` is that of the variable. |
| `value` | string | `value` is its value. It is readable for everybody who can read the goal: secrets go elsewhere. |

## ConfigFile

ConfigFile is one non-secret text file the workload reads.

| Field | Type | |
| --- | --- | --- |
| `path` | string | `path` is where the file is in the container. |
| `content` | string | `content` is what is in it. |
| `from` | string | `from` names a file beside the goal instead. |

## SecretRef

SecretRef names secret material without carrying it.

| Field | Type | |
| --- | --- | --- |
| `name` | string | `name` identifies the secret to the broker. It is an opaque handle, not a path and not a value. |
| `version` | string | `version` pins which revision to mount. Rotating a secret means changing this, so a rollout is an ordinary goal change with an audit trail. |
| `from` | string | `from` names an encrypted file beside the goal instead of its version. |
| `mount_path` | string | `mount_path` is where the node places the decrypted material inside the container's filesystem. |
| `key` | string | `key` is the entry of an encrypted file whose value is mounted. |
| `env` | list of string | `env` names entries of an encrypted file that the process gets as environment variables, instead of a file at `mount_path`. |
| `format` | string | `format` says what is in the secret, for a workload with containers. Those pick what they need from it, so such a reference has no path, key, or variables itself. |

## VolumeRef

VolumeRef names durable storage a workload requires.

| Field | Type | |
| --- | --- | --- |
| `name` | string | `name` identifies the volume within the cluster. |
| `mount_path` | string | `mount_path` is where the workload expects to find it. |
| `read_only` | bool | `read_only` mounts without write access, which is safe to share. |
| `shared` | bool | `shared` names a volume of another goal, which a job reads while its owner goes on writing. It is never created, held or written through this reference. |
| `checksum` | string | `checksum` is the recorded checksum a restore must verify against. The controller supplies it from the world; the node refuses a mismatch rather than writing unverified content over live data. |
| `owner` | [VolumeOwner](#volumeowner) | `owner` is who the volume belongs to when it is made. It changes nothing about one that is there already. |
| `readers` | list of string | `readers` are the workloads that may read this volume while this one holds it. |

## VolumeOwner

VolumeOwner is who the directory of a volume belongs to when it is made.

| Field | Type | |
| --- | --- | --- |
| `uid` | integer | `uid` is the number of the user. |
| `gid` | integer | `gid` is the number of the group. |
| `mode` | string | `mode` is in octal, like "0750". |

## AgentRuntime

AgentRuntime declares how an agent workload runs and what it may spend.

| Field | Type | |
| --- | --- | --- |
| `name` | string | `name` identifies the agent runtime image contract the workload implements. The runtime is responsible for the model loop; a4s is responsible for bounding it. |
| `provider` | string | `provider` names the model provider this agent needs to reach. It is a scheduling input: a node without egress to this provider cannot run this workload, the same way a node without a pinned image cannot. |
| `model` | string | `model` pins the model this agent runs. Like an image digest, an unpinned model means the workload silently changes behavior when a provider moves its alias, so it is required rather than defaulted. |
| `budget` | [Budget](#budget) | `budget` bounds what one agent instance may consume before it is stopped. This is the agent equivalent of a resource limit: without it, a looping agent's cost is unbounded in a way a cpu limit does not constrain. |
| `tools` | list of [ToolGrant](#toolgrant) | `tools` lists the capabilities this agent may invoke. This is the agent's blast radius and the reason the kernel can authorize an agent workload up front despite not knowing what it will decide to do: the grant envelope is checked before the agent starts, and the agent cannot widen it at runtime. |
| `queue` | string | `queue` names the work queue this agent pulls tasks from. Empty means the agent runs a single task per allocation rather than serving a queue. |

## Budget

Budget bounds an agent workload's consumption.

| Field | Type | |
| --- | --- | --- |
| `tokens` | integer | `tokens` is the ceiling on total tokens one instance may consume. |
| `cost_millis` | integer | `cost_millis` is the ceiling in thousandths of a currency unit. `tokens` alone do not bound cost when models differ in price by an order of magnitude. |
| `wall_seconds` | integer | `wall_seconds` bounds how long one task may run. An agent blocked on a slow tool consumes neither tokens nor cost while still holding its allocation. |
| `tool_calls` | integer | `tool_calls` bounds how many tool invocations one task may make. This is the loop breaker: an agent thrashing between two tools can stay under every other ceiling indefinitely. |

## ToolGrant

ToolGrant is one capability an agent workload may invoke.

| Field | Type | |
| --- | --- | --- |
| `name` | string | `name` identifies the tool to the runtime. |
| `scope` | string | `scope` narrows what the tool may touch, such as a repository, a bucket prefix, or a read-only qualifier. A tool without a scope is granted whatever the runtime's credential allows, so the kernel requires one. |
| `mutating` | bool | `mutating` marks a tool that changes state outside a4s. `mutating` grants are what make an agent's blast radius real, so they are approved separately from read-only ones. |

## NetworkPolicy

NetworkPolicy is the typed network intent for one workload.

| Field | Type | |
| --- | --- | --- |
| `workload` | string | `workload` names what this policy applies to. |
| `ingress` | list of [IngressRule](#ingressrule) | `ingress` lists who may connect to this workload. An empty list denies all inbound traffic, which is the correct default: a workload nobody declared a caller for should not be reachable. |
| `egress` | list of [EgressRule](#egressrule) | `egress` lists where this workload may connect. An empty list denies all outbound traffic except what a4s itself requires. |

## IngressRule

IngressRule permits inbound traffic from one source.

| Field | Type | |
| --- | --- | --- |
| `from_workload` | string | `from_workload` permits the copies of a named a4s workload that run on the same node. This is the common case, and it is expressed by name rather than by address so the rule survives replacement and rescheduling. A copy on another node arrives through the gateway. |
| `from_cidr` | string | `from_cidr` permits a literal network range, for traffic that does not originate from an a4s workload. |
| `port` | integer | `port` is the destination port being opened. Zero means every port the workload declares, which is narrower than it sounds: a workload declares exactly one. |

## EgressRule

EgressRule permits outbound traffic to one destination.

| Field | Type | |
| --- | --- | --- |
| `to_workload` | string | `to_workload` permits connecting to the copies of a named a4s workload that run on the same node. |
| `to_cidr` | string | `to_cidr` permits a literal destination range. A range wider than a private one does not include it: "anywhere" means the internet, and an address inside the machine room has to be named. |
| `port` | integer | `port` is the destination port. Zero means any port, which is why a rule naming a CIDR without a port is refused for anything but a private range. |
| `any_port` | bool | `any_port` says that no port was left out by mistake, and opens every one of a range outside of private networks, for every protocol. |

## Schedule

Schedule declares when a workload should run and how a run completes.

| Field | Type | |
| --- | --- | --- |
| `cron` | string | `cron` is a five-field expression: minute hour day-of-month month day-of-week. Only the subset a deployment actually needs is supported: numbers, commas, ranges, steps, and a wildcard. Named months and weekdays are deliberately absent, because "JAN" and "1" meaning the same thing is a second parser for no additional expressiveness. |
| `after` | string | `after` names the workload of another job, in place of `cron`. This one then runs once for every run of that one that succeeded, as soon as it has. |
| `once` | bool | `once` has the job run one time, as soon as the goal is there, in place of `cron`. It runs again when the workload changes, and not because the server or a node was restarted. |
| `protects` | list of string | `protects` lists the workloads whose data a success of this job proves to be restorable. It belongs on the job that has restored a copy and looked at it, not on the one that has written it. |
| `deadline` | duration | `deadline` bounds how long one run may take before it is considered failed. Zero means DefaultRunDeadline. A batch job with no deadline can wedge a schedule forever by never finishing. |
| `concurrency` | string | `concurrency` decides what happens when a run is due while one is active. One of `forbid`, `replace`. |
| `completions` | integer | `completions` is how many copies have to succeed to make one run complete. Zero means one. A parallel batch job declares more, and as many replicas: every copy has its own share and has to finish it. |
| `retries` | integer | `retries` is how many failed copies one run may replace before it has failed. Zero means the first failure ends it, which is the safe default: a job that failed for a real reason should not be repeated silently. |

## Placement

Placement declares how a workload's replicas must be distributed across failure domains.

| Field | Type | |
| --- | --- | --- |
| `max_per_domain` | integer | `max_per_domain` bounds how many live replicas may run in one failure domain. Zero means unconstrained, which is the behaviour of every goal written before this existed. |

## SignedAttestation

SignedAttestation carries the exact signed bytes alongside the signature.

| Field | Type | |
| --- | --- | --- |
| `statement` | any | `statement` is what the builder says about the image, as it was signed. |
| `key_id` | string | `key_id` names the key of the builder. |
| `signature` | string | `signature` is that of the statement, in base64. |

## WorkloadContainer

WorkloadContainer is one container.

| Field | Type | |
| --- | --- | --- |
| `name` | string | `name` is that of the container, in its logs and measurements. |
| `image` | string | `image` is what runs, by its digest. |
| `attestation` | [SignedAttestation](#signedattestation) | `attestation` and `rollback_attestation` are as on a workload in the short form. |
| `rollback_attestation` | [SignedAttestation](#signedattestation) | `rollback_attestation` is that of the image an approved rollback goes to. |
| `command` | list of string | `command` replaces the entrypoint of the image and `args` its default arguments. |
| `args` | list of string | `args` replace the default arguments of the image. |
| `workdir` | string | `workdir` is the directory it starts in, instead of that of the image. |
| `env` | list of [ContainerEnv](#containerenv) | `env` are variables it starts with. |
| `ports` | list of [ContainerPort](#containerport) | `ports` are the TCP ports it listens on. |
| `user` | [ContainerUser](#containeruser) | `user` is who it runs as, instead of whom the image names. |
| `mounts` | list of [ContainerMount](#containermount) | `mounts` put volumes, configs, secrets and scratch at a path. |
| `requests` | [Resources](#resources) | `requests` is what a node has to have left for the container, and `limits` is what it can use at most. Without limits it can use what it requests. |
| `limits` | [Resources](#resources) | `limits` are what it can use at most. |
| `gpu` | [GPURequest](#gpurequest) | `gpu` asks for graphics processors. One container of a copy can have some. |
| `writable_root` | bool | `writable_root` lets the container write to the files of its image. What it writes is gone with the container. |
| `add_capabilities` | list of string | `add_capabilities` are the ones the process gets. Each needs a grant. |
| `shm_mb` | integer | `shm_mb` is the size of /dev/shm. It counts toward the memory limit. |
| `stop_signal` | string | `stop_signal` asks the process to end: TERM, INT, or QUIT. |
| `pre_stop_seconds` | integer | `pre_stop_seconds` is how long to wait before the process is asked to end, so that nobody is sent there any more. |
| `ready` | [ProbeSpec](#probespec) | `ready` says how it is found out that the container serves. Without it that is a connection to the port of the service, or a process that runs. |
| `startup` | [ProbeSpec](#probespec) | `startup` and `live` are not supported yet. |
| `live` | [ProbeSpec](#probespec) | `live` is not supported yet. |

## ContainerEnv

ContainerEnv is a variable with a value, with one from a secret, or with something that is only known once the copy exists.

| Field | Type | |
| --- | --- | --- |
| `name` | string | `name` is that of the variable. |
| `value` | string | `value` is its value, readable for everybody who can read the goal. |
| `secret` | [SecretKey](#secretkey) | `secret` has the value come from a secret. |
| `from` | string | `from` is "copy" for the name of the copy, "address" for its address, or "node" for the node it is on. "nothing" sets the variable to an empty text, which some programs tell from one that is not set. |

## SecretKey

SecretKey is one entry of a secret that the workload names under secrets.

| Field | Type | |
| --- | --- | --- |
| `name` | string | `name` is one of those under secrets of the workload. |
| `key` | string | `key` is the entry of a secret in the format "map". One in the format "raw" has none. |

## ContainerPort

ContainerPort is a TCP port that a container listens on.

| Field | Type | |
| --- | --- | --- |
| `name` | string | `name` lets a probe refer to the port. |
| `port` | integer | `port` is its number. |

## ContainerUser

ContainerUser is who the process runs as, in numbers. The image can name somebody else, and nobody would know before it runs.

| Field | Type | |
| --- | --- | --- |
| `uid` | integer | `uid` is the number of the user. |
| `gid` | integer | `gid` is the number of its group. |
| `groups` | list of integer | `groups` are further groups. |

## ContainerMount

ContainerMount puts one thing the workload has at a path. Exactly one source is named.

| Field | Type | |
| --- | --- | --- |
| `volume` | string | `volume` names a volume of the workload. |
| `config` | string | `config` names one of the configs. |
| `secret` | string | `secret` names one of the secrets. |
| `scratch` | string | `scratch` names one of the scratch directories. |
| `host_path` | string | `host_path` names one of the host paths. |
| `key` | string | `key` is the entry of a secret in the format "map". |
| `path` | string | `path` is where it is in the container. |
| `sub_path` | string | `sub_path` is a directory or file inside of a volume, or of scratch on the disk, that is mounted in place of all of it. One that is not there is made as a directory. |
| `executable` | bool | `executable` is for a script that comes from a secret, because there is one in it. A config says that for itself. |
| `read_only` | bool | `read_only` is for a volume or a host path. A config or a secret is never writable. |
| `files` | list of [MountedFile](#mountedfile) | `files` makes the mount a directory with exactly these files, which hides what the image has there. It is laid out like a volume of Kubernetes: each file is a link. |

## MountedFile

MountedFile is one file of a directory that is put together from configs and secrets.

| Field | Type | |
| --- | --- | --- |
| `name` | string | `name` is where it is, below the path of the mount. |
| `config` | string | `config` or `secret` says what is in it, and `key` which entry of a secret. |
| `secret` | string | `secret` names the secret that the file is made of. |
| `key` | string | `key` is the entry of that secret. |
| `executable` | bool | `executable` is for a script that comes from a secret. |

## ProbeSpec

ProbeSpec says how to find out how a container is.

| Field | Type | |
| --- | --- | --- |
| `kind` | string | `kind` is "http", "tcp", "process", or "exec". One of `tcp`, `http`, `exec`. |
| `port` | string | `port` is the name of one of the container's ports, or empty for its first. |
| `path` | string | `path` is what an http probe asks for. |
| `headers` | list of [ProbeHeader](#probeheader) | `headers` go along with an http probe. |
| `command` | list of string | `command` is what an exec probe runs in the container, as its user and with its limits. The copy is ready while it ends with 0. It belongs to what a copy is made of: the node takes it from there, and nobody can send it another one. |
| `period_seconds` | integer | `period_seconds` is not supported yet: how often is up to the server. |
| `timeout_seconds` | integer | `timeout_seconds` is how long one probe may take. |
| `failures` | integer | `failures` is how many probes in a row have to fail before a copy that was ready is not any more, and `successes` how many have to succeed before one is. |
| `successes` | integer | `successes` is how many in a row have to succeed before a copy is ready. |

## ProbeHeader

ProbeHeader is one header of an http probe.

| Field | Type | |
| --- | --- | --- |
| `name` | string | `name` is that of the header. |
| `value` | string | `value` is what it says. |

## InitStep

InitStep is a container that has to end well before the workload starts.

| Field | Type | |
| --- | --- | --- |
| `name` | string | `name` is that of the container, in its logs and measurements. |
| `image` | string | `image` is what runs, by its digest. |
| `attestation` | [SignedAttestation](#signedattestation) | `attestation` and `rollback_attestation` are as on a workload in the short form. |
| `rollback_attestation` | [SignedAttestation](#signedattestation) | `rollback_attestation` is that of the image an approved rollback goes to. |
| `command` | list of string | `command` replaces the entrypoint of the image and `args` its default arguments. |
| `args` | list of string | `args` replace the default arguments of the image. |
| `workdir` | string | `workdir` is the directory it starts in, instead of that of the image. |
| `env` | list of [ContainerEnv](#containerenv) | `env` are variables it starts with. |
| `ports` | list of [ContainerPort](#containerport) | `ports` are the TCP ports it listens on. |
| `user` | [ContainerUser](#containeruser) | `user` is who it runs as, instead of whom the image names. |
| `mounts` | list of [ContainerMount](#containermount) | `mounts` put volumes, configs, secrets and scratch at a path. |
| `requests` | [Resources](#resources) | `requests` is what a node has to have left for the container, and `limits` is what it can use at most. Without limits it can use what it requests. |
| `limits` | [Resources](#resources) | `limits` are what it can use at most. |
| `gpu` | [GPURequest](#gpurequest) | `gpu` asks for graphics processors. One container of a copy can have some. |
| `writable_root` | bool | `writable_root` lets the container write to the files of its image. What it writes is gone with the container. |
| `add_capabilities` | list of string | `add_capabilities` are the ones the process gets. Each needs a grant. |
| `shm_mb` | integer | `shm_mb` is the size of /dev/shm. It counts toward the memory limit. |
| `stop_signal` | string | `stop_signal` asks the process to end: TERM, INT, or QUIT. |
| `pre_stop_seconds` | integer | `pre_stop_seconds` is how long to wait before the process is asked to end, so that nobody is sent there any more. |
| `ready` | [ProbeSpec](#probespec) | `ready` says how it is found out that the container serves. Without it that is a connection to the port of the service, or a process that runs. |
| `startup` | [ProbeSpec](#probespec) | `startup` and `live` are not supported yet. |
| `live` | [ProbeSpec](#probespec) | `live` is not supported yet. |
| `run` | string | `run` is "per_allocation" for a step that prepares each copy, or "per_change" for one that has to be done once for a version of the steps, like a migration. |
| `rerun` | string | `rerun` is "allowed" for a step that does no harm when it runs again, or "ask" for one that a person has to look at first if it did not end well. |
| `max_attempts` | integer | `max_attempts` is how often a step is tried that may run again. |
| `timeout_seconds` | integer | `timeout_seconds` is how long one attempt may take. |

## Config

Config is a text file, by the name that mounts use for it.

| Field | Type | |
| --- | --- | --- |
| `name` | string | `name` is what mounts call it. |
| `content` | string | `content` is what is in it. |
| `from` | string | `from` names a file beside the goal instead. |
| `executable` | bool | `executable` is for a script that is started by its name. |

## ScratchVolume

ScratchVolume is a directory that a copy begins with empty.

| Field | Type | |
| --- | --- | --- |
| `name` | string | `name` is what mounts call it. |
| `size_mb` | integer | `size_mb` is how much it may hold in memory. |
| `on_disk` | bool | `on_disk` puts it on the disk of the node, for all containers of a copy. |

## HostPath

HostPath is a directory or file of the node.

| Field | Type | |
| --- | --- | --- |
| `name` | string | `name` is what mounts call it. |
| `path` | string | `path` is where it is on the node. |
| `write` | bool | `write` lets containers change it. Without that they can only read. |

## DNSConfig

DNSConfig is how a container looks up names. Search is tried behind a name with few dots in it. Servers is not supported.

| Field | Type | |
| --- | --- | --- |
| `servers` | list of string | `servers` is not supported: the name server is that of the node. |
| `search` | list of string | `search` are endings that are tried behind a short name. |

## ServiceAlias

ServiceAlias is another name under which the copies of a workload are found, next to the one that every workload has. Only names below ClusterDomain can be given, so that no goal can take a name that somebody else has in the world.

| Field | Type | |
| --- | --- | --- |
| `name` | string | `name` is the further name, below cluster.local. |
| `ports` | list of [ServicePort](#serviceport) | `ports` lead to a port that a container listens on. |

## ServicePort

ServicePort is a port that a copy answers on although no container listens there. The connection goes to the one it names.

| Field | Type | |
| --- | --- | --- |
| `port` | integer | `port` is the one that others ask for. |
| `to` | integer | `to` is the one that a container listens on. |

## Health

Health says when a copy that runs counts as failed. The zero value means the defaults.

| Field | Type | |
| --- | --- | --- |
| `startup` | duration | `startup` is how long a copy may take after it was started until it serves. |
| `unhealthy` | duration | `unhealthy` is how long one that has served may go without. |
| `restart` | string | `restart` is "never" for a workload that must not be restarted because a measurement fails, such as one that takes hours to load its data. Empty means that it may be. |

## RouteSpec

| Field | Type | |
| --- | --- | --- |
| `host` | string | **Required.** `host` is the name visitors ask for. |
| `aliases` | list of string | `aliases` are more names for the same route, each with its own certificate. |
| `port` | integer | **Required.** `port` is the one the gateway listens on, 443 as a rule. |
| `exposure` | string | **Required.** `exposure` is "public" for everybody, with a certificate from a public authority and an approval by an operator, or "tailnet" for a private network, with a certificate that the gateway issues itself. One of `tailnet`, `public`. |
| `node` | string | `node` is the one whose gateway serves the route, for a name in public DNS that leads there. No other takes over from it. Empty leaves the choice to a4s. |
| `block` | list of [RouteRule](#routerule) | `block` lists requests that never reach the workload. |
| `hsts` | [HSTS](#hsts) | `hsts` is sent with every answer, in place of what the workload says about it. |
| `login` | [RouteLogin](#routelogin) | `login` is asked for before a request reaches the workload. |
| `path` | string | `path` leaves the rest of the host to other goals. The workload gets it as a part of every request. |
| `max_body_kb` | integer | `max_body_kb` is the most a request may send, in KiB. Zero is no limit. |
| `expect` | list of [RouteCheck](#routecheck) | `expect` is what the route has to answer to count as one that does. |

## RouteRule

RouteRule describes requests that a gateway answers with 404 and does not pass on: those that have everything the rule names.

| Field | Type | |
| --- | --- | --- |
| `path` | string | `path` is an exact path, or everything that begins like it if it ends in "*". |
| `header` | string | `header` is one that the request has. |
| `unless` | string | `unless` is a regular expression. A request whose header matches it as a whole is passed on. |

## HSTS

HSTS tells browsers to use a host over HTTPS only, for as long as MaxAge after each answer (RFC 6797). A browser that was told so cannot be told otherwise by leaving the field out: that takes an answer with a MaxAge of zero.

| Field | Type | |
| --- | --- | --- |
| `max_age` | duration | `max_age` is for how long a browser asks for this host over HTTPS only. Zero takes back what was said before. |
| `include_subdomains` | bool | `include_subdomains` extends it to every name below the host, whoever serves it. |

## RouteLogin

RouteLogin is what a gateway asks for before it passes anything on, by HTTP Basic (RFC 7617). It says where the password is and never what it is.

| Field | Type | |
| --- | --- | --- |
| `user` | string | `user` is the name that a visitor has to give. |
| `secret` | string | `secret`, `version` and `key` name the password like a SecretRef does: an entry of an encrypted file, or a secret that was sealed for the node with the gateway. |
| `version` | string | `version` is the version of the secret with the password. |
| `from` | string | `from` names an encrypted file beside the goal instead of the version. |
| `key` | string | `key` is the entry of the secret, if it has several. |
| `except` | list of string | `except` lists paths that everybody may ask for, such as one that a program calls with a token of its own. A * at the end stands for whatever follows. |

## RouteCheck

RouteCheck is one request and what has to come back.

| Field | Type | |
| --- | --- | --- |
| `path` | string | `path` is what is asked for. Empty is where the route begins. One that the login leaves open is asked for without the password. |
| `status` | integer | `status` is what the answer has to have. Zero is 200. |
| `contains` | string | `contains` has to be in the beginning of the answer, as it is written. |
| `headers` | map to string | `headers` have to be there with exactly this value, or with any if that is "*". |
| `within_ms` | integer | `within_ms` is how long the answer may take until all of it is there. |
| `certificate_days` | integer | `certificate_days` is for how long the certificate has to be good yet. |

## Constraints

| Field | Type | |
| --- | --- | --- |
| `required_labels` | map to string | `required_labels` are what a node has to have, by the inventory of the server. |
| `allowed_nodes` | list of string | `allowed_nodes` are the only nodes that may run it. |

## Canary

Canary declares gradual traffic shifting for a rollout.

| Field | Type | |
| --- | --- | --- |
| `steps` | list of integer | `steps` are the percentages of traffic the new version takes, in order. The last step must be 100, because a rollout that never reaches full traffic never finishes. |
| `hold_for` | duration | `hold_for` is how long a step must be observed healthy before the next one. Until then the rollout replaces no further copy either. Zero means advance as soon as the step's replicas are ready, which is appropriate only when readiness is a strong signal on its own. |

## ImageUpdate

ImageUpdate says which image of its repository a goal wants. It names one of the two.

| Field | Type | |
| --- | --- | --- |
| `tag` | string | `tag` is followed to wherever it points, such as "latest". |
| `versions` | string | `versions` takes the highest release among the tags like v1.4.2 or 1.4.2: of all for "*", of 1.x.y for "1", of 1.4.x for "1.4". It never goes back to a lower one. |
| `trial` | duration | `trial` is how long a new image has to get any further, and then how long it has to serve without interruption, before the one it replaces is given up. |
| `with_data` | bool | `with_data` allows it for a workload that keeps data. The new image may change that data, and then an older one cannot read it any more. So there is no trial and no way back: the image stays, and a goal that is not met with it waits for a newer one or for a person. |

## UpdateState

UpdateState is what has become of a goal that follows a registry. The server keeps it with the goal it drives, and a document that is submitted cannot carry one.

| Field | Type | |
| --- | --- | --- |
| `pinned` | string | `pinned` is the image the document names. |
| `version` | string | `version` is the tag the goal's image was found under. Empty for the pinned one. |
| `before` | [ImageVersion](#imageversion) | `before` is what the goal's image has replaced, for as long as it is on trial. |
| `undone` | bool | `undone` says that the last update was, and that this is the image from before it. |
| `refused` | list of [RefusedImage](#refusedimage) | `refused` lists the images that failed. |

## ImageVersion

| Field | Type | |
| --- | --- | --- |
| `image` | string | `image` is the image with its digest. |
| `version` | string | `version` is the tag it had, if there was one. |

## RefusedImage

| Field | Type | |
| --- | --- | --- |
| `image` | string | `image` is the image with its digest. |
| `version` | string | `version` is the tag it had, if there was one. |
| `at` | time | `at` is when it was undone the last time. |
| `times` | integer | `times` is how often that happened. |

## KubernetesForm

KubernetesForm is what a goal keeps of the Kubernetes objects it stands for.

| Field | Type | |
| --- | --- | --- |
| `namespace` | string | `namespace` is the one that its objects are in, or go to. a4s has no namespaces: the names of its workloads and volumes are one list, and this keeps the two apart that only differ in it. |
| `objects` | list of any | `objects` are the ones the goal was made from, without what a server adds to them. A goal that was written by hand has none. |
| `live` | bool | `live` says that the goal follows an object in a Kubernetes API in front of a4s, and is submitted and taken away with it. Whoever keeps the two together touches no other goal. |
