# Convert Kubernetes manifests

`a4s convert` converts Kubernetes objects to goals, and goals to Kubernetes objects. It works on files only: it contacts
no server, needs no key and changes nothing that runs.

The command needs `a4s-convert`, a separate program in every release, beside `a4s` or in `PATH`. Nodes do not need it.
To use `kubectl` and Helm with a4s, see the [Kubernetes API add-on](kubernetes-api.md). For the design, see
[ADR 0007](decisions/0007-convert-goals-and-kubernetes-objects.md).

## Convert manifests to goals

```bash
kubectl get deploy,sts,cronjob,svc,ingress,netpol,cm,pvc,pods -n shop -o yaml > shop.yaml
a4s convert --to goals --file shop.yaml --out goals/ --secret shop-login=sha256:DIGEST
a4s check --goals goals/ --inventory inventory.json
```

The output of `helm template` and `kustomize build` works too. A complete example is
[shop.yaml](../examples/kubernetes/shop.yaml) with [its goals](../examples/kubernetes/goals).

- **Convert related objects together.** Network policies, Services and claims can refer to several workloads.
- **Include the running pods.** A goal requires the digest of each image and a numeric user and group. Manifests often
  omit them, and the converter reads them from the pods. Pods themselves are not converted.
- **Set resources.** Each container needs CPU and memory requests and a memory limit. Without a CPU limit, it is 1000
  millicores, or the request if that is higher.
- **Encrypt secrets separately.** The converter discards the values of a Secret when it reads it. Encrypt them with
  [`a4s secret` or `a4s seal`](apps.md#use-secrets) and pass the version with `--secret`. You can also provide a Secret
  without data that lists its entries in the annotation `a4s.io/secret-keys`, separated by commas.
- **Copy data separately.** Volumes start empty.

## Convert goals to manifests

```bash
a4s convert --to kubernetes --file goals/ --namespace shop \
  --ingress-class nginx --ingress-namespace ingress-nginx --storage 10Gi > shop.yaml
kubectl diff -f shop.yaml
```

A service becomes a Deployment, or a StatefulSet if it has volumes. A job becomes a CronJob, or a Job with `once`. The
pods satisfy the Pod Security Standard `restricted`, unless the goal uses root, added capabilities or host paths. Create
the namespace and the Secrets yourself. A warning lists each Secret with its entries.

## Options

`--to` and `--file` are required. `--file`, `--onto`, `--secret` and `--id` can be repeated. A path is a file, a
directory, or `-` for stdin.

| Option | Description |
| --- | --- |
| `--out DIR`, `--replace` | Output directory, and permission to overwrite files in it. Default: stdout, for one goal only |
| `--onto PATH` | Current files of the target side, to [merge](#synchronize-both-sides) into |
| `--plain` | Does not embed the original in the result, and ignores an embedded one |
| `--strict` | Treats warnings as errors |
| `--json` | Writes the findings to stderr as JSON |
| `--namespace NAME` | Namespace for objects and goals that name none |
| `--secret [NAMESPACE/]NAME=VERSION` | To goals: version of a Secret |
| `--id NAMESPACE/NAME=ID` | To goals: goal ID for a workload |
| `--skip KIND,KIND` | To goals: kinds to ignore, such as `ResourceQuota,LimitRange` |
| `--scratch-size SIZE` | To goals: size of each `emptyDir` in memory that has no `sizeLimit` |
| `--route-node NODE_ID` | To goals: node that serves the routes |
| `--ingress-class NAME`, `--ingress-namespace NAME` | To Kubernetes: Ingress class, and the namespace of the ingress controller, which the network policies then allow |
| `--without-route` | To Kubernetes: omits the Ingress |
| `--storage SIZE` | To Kubernetes: size of each claim. Default: `1Gi` |

## Synchronize both sides

Maintain each workload on one side and generate the other. The generated side embeds the original: a goal in its field
`kubernetes`, an object in its annotation `a4s.io/goal`. A change on the generated side can therefore be converted back,
and the rest of the original stays as it was. YAML comments are lost.

```bash
# The memory limit was raised in Kubernetes. Update the goals.
a4s convert --to goals --file shop.yaml --onto goals/ --out goals/ --replace

# The image was changed in a goal that was made from manifests. Update the manifests.
a4s convert --to kubernetes --file goals/ --onto shop.yaml > new.yaml
```

With `--onto`, changes made on the target side since the last conversion are kept, and a field that was changed on both
sides is rejected. `--onto` also reuses earlier decisions: goal IDs, secret versions, scratch sizes and route nodes.

- The result is converted back and compared before it is written. If a change does not fit into the original, the
  command fails without output.
- For a goal made from manifests, change network policies and Ingresses in Kubernetes. Several workloads can share them.
- A [file beside the goal](control-protocol.md#files-beside-a-goal) stays referenced while its content is the same. If
  it was changed in Kubernetes, the goal contains the new text and a warning names the file.
- Review goals from objects that you did not write: the annotation can contain any goal. Grants, approvals and the
  container ceiling of the node apply as usual.

## Mapping

| Kubernetes | a4s |
| --- | --- |
| Deployment, StatefulSet, DaemonSet, CronJob, Job | One goal each, with the ID `NAMESPACE-NAME`, or `NAME` in `default` or if it already starts with the namespace |
| Container, init container | `containers`, `init` with `run: per_allocation` and up to 10 attempts |
| `env`, `envFrom`, `$(VAR)`, `fieldRef` | `env`, resolved as by the kubelet |
| `requests`, `limits` | The same. Memory is rounded up to MiB |
| `nvidia.com/gpu`, `amd.com/gpu` | [`gpu`](gpus.md) with that `kind`. A shared GPU becomes an exclusive one in Kubernetes |
| `readinessProbe` | `ready` of the first container. `scheme: HTTPS` becomes `kind: https` |
| `startupProbe`, `livenessProbe` | Time limits in `health`. Without a `livenessProbe`, `restart` is `never` |
| ConfigMap, Secret | `configs` with one entry for each file, `secrets` by name and entry |
| PersistentVolumeClaim | Volume of the goal that writes to it. Others mount it with `shared`. Size and storage class are ignored |
| StatefulSet with `volumeClaimTemplates` and several replicas | `replicas`, and `each` for the volumes. `podManagementPolicy: OrderedReady` becomes `start_order` |
| DaemonSet | `placement` with `every_node` |
| `emptyDir` | `scratch` with `on_disk`. With `medium: Memory`, `scratch` in memory for one container. At `/dev/shm`, `shm_mb` |
| `subPath`, `projected` volume | `sub_path`, a mount with `files` |
| `hostPath`, added capabilities, user 0 | The same. Each needs a [grant](control-protocol.md#workload-grants) |
| Job, CronJob | `schedule` with `once`, or with `cron` in UTC. Default deadline: 24 hours |
| Service | The first port of the first container, under the name `NAMESPACE-NAME.a4s.internal` |
| NetworkPolicy | `policy`, the sum of all policies that select the workload |
| Ingress | `route`. Additional hosts become `aliases` |
| `nodeSelector`, required node affinity | `constraints` |
| Required anti-affinity to itself by host name | `placement` with `max_per_domain: 1` |
| Annotation `kubernetes.io/description` | `objective` |
| No equivalent | `models`, and `to_host` rules in `policy`. They are left out with a warning, and the workload then needs its own API keys and network rules |

**Service names are translated** in variables, arguments and configs, in both directions: `store:5432` becomes
`shop-store.a4s.internal:5432`. A name is translated only after `//` or `@`, with a port of the Service, or with its
namespace, and each place is reported. Secrets are not translated: update connection strings in them yourself.

## Behavior differences

These apply to every converted workload and are not reported individually:

- Only the image digest counts, not the tag or the pull policy. Registry credentials belong to the node.
- Containers have no service account token, no Service variables, no default capabilities and no `setuid`.
- Replicas are updated one at a time, regardless of `maxSurge` and `maxUnavailable`.
- The server sets the probe interval and starts to probe immediately.
- There are no default DNS search domains, so workloads must use full names.
- A new secret version in a goal does not change the Secret in Kubernetes.

## Rejected fields

A field without an equivalent is an error with its path, such as `spec.template.spec.hostNetwork`. Any other kind is an
error unless `--skip` lists it. After an error, nothing is written. A difference in behavior is a warning.

| Rejected from Kubernetes | Alternative |
| --- | --- |
| `grpc` probe | `httpGet`, `tcpSocket` or `exec` |
| Two workloads that write to one claim | `readOnly: true` for the one that only reads |
| `updateStrategy: OnDelete` | None. a4s updates a replica when its goal changes |
| `emptyDir` in memory that containers share | Remove `medium: Memory` |
| Only ingress network policies for a workload | Add an egress policy. An a4s policy restricts both directions |
| `preStop`, `postStart` | The stop signal, an init container. A `sleep` in `preStop` is dropped with a warning |
| Service of type `LoadBalancer`, `NodePort` or `ExternalName` | Ingress, or a DNS record |
| Several paths of one host for one workload | One goal for each path |
| `replicas: 0`, `suspend`, `paused` | Omit the workload until it runs |

| Rejected from a4s | Reason |
| --- | --- |
| `schedule.after`, `runtime` | Kubernetes has no dependent jobs and enforces no agent budgets |
| `gpu` without `kind` | Kubernetes requires the vendor |
| `route.login`, `route.block` | An Ingress has neither, so protected paths would be open. Use `--without-route` |

A route with the exposure `tailnet` is omitted with a warning, because an Ingress could make it public.
