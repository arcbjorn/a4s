# Goals and Kubernetes objects

`a4s convert` makes goals from Kubernetes objects and Kubernetes objects from goals. It works
with files: it asks no server, needs no key and changes nothing that runs. What comes out is
read by a person and submitted like any other goal, or applied like any other manifest.

It converts a fixed set of kinds. To use `kubectl` and Helm with a4s, there is a
[Kubernetes API](kubernetes-api.md) that can be put in front. See
[ADR 0007](decisions/0007-convert-goals-and-kubernetes-objects.md).

## From Kubernetes

```bash
kubectl get deploy,sts,cronjob,svc,ingress,netpol,cm,pvc,pods -n shop -o yaml > shop.yaml
a4s convert --to goals --file shop.yaml --out goals/ \
  --secret shop-login=sha256:<version>
a4s check --goals goals/ --inventory inventory.json
```

`--file` takes files, directories and `-`, more than once. Output of `kustomize build` and `helm template`
works the same way. Give everything that belongs together at once: a NetworkPolicy
or a claim says something about several apps.

**Give the running pods as well.** A manifest often leaves open which image a tag stands for and
who the process runs as. A goal has to name both, and Kubernetes reports both for a running
pod. The pods are only asked for that and are not converted.

**Secrets keep their values.** `a4s convert` reads the names of the entries of a Secret and throws the
values away before it does anything else. A goal names the version of a secret, so seal it with
`a4s secret` or `a4s seal` and pass what that prints as `--secret`. If the Secret should not be read at
all, give one without data that names its entries:

```yaml
apiVersion: v1
kind: Secret
metadata:
  name: shop-login
  annotations:
    a4s.io/secret-keys: SESSION_KEY,STORE_PASSWORD
```

[shop.yaml](../examples/kubernetes/shop.yaml) is a complete example, with
[the goals](../examples/kubernetes/goals) that are made from it.

## To Kubernetes

```bash
a4s convert --to kubernetes --file goals/ --namespace shop \
  --ingress-class nginx --ingress-namespace ingress-nginx --storage 10Gi > shop.yaml
kubectl diff -f shop.yaml
```

The pods meet the pod security level `restricted`, unless the goal asks for root, for more
capabilities or for a directory of the node. The labels are the
[recommended ones](https://kubernetes.io/docs/concepts/overview/working-with-objects/common-labels/).
Secrets have to be made there; a warning names each with its entries. The namespace is not created.

`--without-route` leaves out the Ingress, for a cluster whose edge is configured in another way.

## Both ways

Each app has one owner, and that is the side it was written on.

| Owner | The other side | Keeps |
|---|---|---|
| Kubernetes | Goals made with `--to goals` | The objects, in the field `kubernetes` of the goal |
| a4s | Objects made with `--to kubernetes` | The goal, in the annotation `a4s.io/goal` |

A change on the side that was generated can be brought back. Convert it into the other
direction: the original comes out with that change in it and everything else as it was.
Labels, annotations and settings that a4s has no place for stay in the objects, and approvals,
canaries, image trials and routes stay in the goal. Comments in YAML files are lost.

```bash
# Somebody has raised the memory limit in Kubernetes. The goals get it as well.
a4s convert --to goals --file shop.yaml --onto goals/ --out goals/ --replace

# Somebody has changed the image in a goal, and Kubernetes has the original.
a4s convert --to kubernetes --file goals/ --onto shop.yaml > new.yaml
```

`--onto` names the side that is about to be written, as it is now. Changes that were made there in the
meantime stay, and what both sides have changed is refused. It also remembers what was decided with an
option once: the id, the version of a secret, the size of an `emptyDir` and the node of a route.
Without it, `--replace` writes what comes out over what is there.

A config or a secret that a goal takes [from a file beside it](control-protocol.md#files-beside-a-goal)
stays there, as long as it is the same. If it was changed in Kubernetes, the new text is in the goal, and a
warning names the file.

The result is converted once more before it is written, and has to say what it was meant to.
If a change does not fit into the original, there is an error and no output. Changes of a
NetworkPolicy or an Ingress that are kept with a goal have to be made in Kubernetes,
because other apps can depend on the same object.

`--plain` does without all this: the result does not keep its original, and one that is kept is ignored.

**Look at a goal that comes out of somebody else's objects.** The annotation can hold anything a goal can. It
is still only a goal: grants, approvals and the ceiling of the node count as always.

## What becomes what

| Kubernetes | a4s |
|---|---|
| Deployment, StatefulSet, CronJob, Job | A goal. Its id is the namespace and the name, `shop-web`, without repeating itself. `--id shop/web=NAME` gives another one |
| StatefulSet | What a goal with volumes becomes: never two copies, and it waits for its node |
| `containers`, `initContainers` | `containers`, `init` with `per_allocation` |
| `env`, `envFrom`, `$(VAR)` | `env`, put together the way kubelet does it |
| `requests`, `limits` | The same, memory rounded up to whole MiB. Without a CPU limit it is 1000 millicores |
| `nvidia.com/gpu`, `amd.com/gpu` in `limits` | [`gpu`](gpus.md) with that `kind`. On the way back a share of a card becomes a whole one, with a warning |
| `readinessProbe` | `ready`, for the first container, with its headers or its command |
| `startupProbe`, `livenessProbe` | `health`: how long a copy may take to start, and go without an answer. Without a liveness probe Kubernetes never restarts a container that runs, so `restart` is `never` |
| ConfigMap, mounted | `configs`, one for each file |
| Secret | `secrets`, by name and entry |
| PersistentVolumeClaim | A volume of the goal that writes to it. Others read it with `shared` |
| `emptyDir` | `scratch` with `on_disk`. With `medium: Memory` it is in memory, belongs to one container and needs a size: `--scratch-size 64Mi` for all that name none. At `/dev/shm` it is `shm_mb` |
| `subPath` | `sub_path` |
| A `projected` volume | A mount with `files` |
| `fieldRef` | `from`, or the value where it is known |
| Job | A `schedule` with `once` |
| `hostPath`, `capabilities.add`, user 0 | The same, and each needs a [grant](control-protocol.md#grants-for-single-workloads) |
| Service | The first port of the first container, and the name `shop-web.a4s.internal` |
| NetworkPolicy | `policy`: what all of them together allow for the app |
| Ingress | `route`, with its other hosts as `aliases` |
| `nodeSelector`, node affinity | `constraints` |
| Required anti-affinity to itself by host name | `placement.max_per_domain: 1` |
| Annotation `kubernetes.io/description` | `objective` |

**Names of services are translated** in variables, arguments and configs, with their port: `store:5432`
becomes `shop-store.a4s.internal:5432`, and the other way round. That is only done where a host stands
for sure: after `//` or `@`, with a port that the Service has, or with its namespace and `svc`. A
warning names each place. The value of a secret cannot be looked into, so change a connection string
there by hand.

## What is different, for every app

These hold for every app and are not reported each time:

- A tag, an image pull policy and a pull secret do not matter. The image is the one with the digest, and
  the login for a registry belongs to the node.
- Containers are started without a token, without variables for services, without the default
  capabilities, and without a way to gain rights (`setuid`).
- a4s decides how often it asks a copy whether it serves, and begins at once.
- Search domains do not exist. A name is looked up as it is.
- Several copies are updated one after the other, whatever `maxSurge` and `maxUnavailable` say.
- How much storage a claim asks for, and of which class, is not looked at.
- The version of a secret is only in the goal. A Secret has to be renewed in Kubernetes by itself.
- The history of rollouts and jobs is in the event log, not in a number of old objects.
- Data does not move. A volume begins empty.

## What is refused

Everything else that an object says is an error with the path of the field, such as
`spec.template.spec.hostNetwork`. Nothing is written then. Kinds that are not converted are
errors too, until they are left out on purpose with `--skip ResourceQuota,LimitRange`.

A difference in behavior is a warning. `--strict` makes errors of them, and `--json` prints
the findings for a program.

Common ones on the way to a4s:

| Refused | Instead |
|---|---|
| A probe with `grpc` or `https` | `httpGet`, `tcpSocket` or `exec` |
| Two apps, or an app and its backup job, that write to one claim | `readOnly: true` for the one that only reads |
| An `emptyDir` in memory that two containers share | Without `medium: Memory` |
| A NetworkPolicy for incoming connections alone | One for outgoing connections as well: a policy of a4s closes both |
| `preStop` with a command | The stop signal. A `sleep` is not needed and is left out with a warning |
| Service of type `LoadBalancer` or `NodePort` | An Ingress |
| Two paths of one host for the same app | A goal for each |

And on the way to Kubernetes:

| Refused | Why |
|---|---|
| `schedule.after` | Kubernetes has no job that follows another one |
| `workload.runtime` | Nobody there counts what an agent spends |
| `route.login`, `route.block` | An Ingress does neither, so what is closed would be open. `--without-route` leaves the route out |

A route for the tailnet is left out with a warning. An Ingress could make it public.

## Installing it

`a4s convert` starts `a4s-convert`, which is a program of its own and part of every release. Put it next to
`a4s` where you work, or anywhere in `PATH`. It has no place on a node.
