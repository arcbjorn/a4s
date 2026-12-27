# Kubernetes API add-on

This optional add-on lets `kubectl`, Helm and other Kubernetes clients manage workloads on a4s. An unmodified
`kube-apiserver` stores the objects. The adapter `a4s-kube` submits a [goal](control-protocol.md#goals) for each
workload and writes the result back. No scheduler, kubelet or workload controller of Kubernetes runs.

![Kubernetes stores the web Deployment in namespace shop. The adapter submits shop-web. The a4s kernel refuses to run the container as root without a grant. The Deployment stays at 0/1 and kubectl describe shows NotAccepted.](assets/kubernetes-api.svg)

**This is not a certified Kubernetes distribution.** See [unsupported features](#unsupported-features). After code
changes, CI installs published charts with real containers: Gitea, Grafana, Nextcloud, podinfo, Uptime Kuma,
Vaultwarden, the blackbox exporter, the [operators](#use-operators) cert-manager and CloudNativePG, and once a week
Metabase. To convert manifests once, use [`a4s convert`](kubernetes.md).

## Install

You need a host from the [installer](install.md) and about 200 MB of memory, or 350 MB with operators.

```bash
a4s update fetch --add-on kube --into kube-parts      # downloads and verifies the programs
curl -fsSLO https://github.com/arcbjorn/a4s/releases/latest/download/install-kube.sh
sudo bash install-kube.sh kube-parts
sudo KUBECONFIG=/etc/a4s-kube/admin.kubeconfig /opt/a4s/bin/kubectl get nodes
```

| Variable | Description | Default |
| --- | --- | --- |
| `ADDRESS`, `PORT` | Address and port of the API | `127.0.0.1`, `6443` |
| `MORE_NAMES` | Additional certificate names, such as `DNS:kube.example.com` | None |
| `SERVICE_RANGE` | Range for the cluster IPs of Services, which do not respond | `10.250.0.0/16` |
| `MEMORY_MAX` | Memory limit of all four services together | `1G` |

Set them for the script, as in `sudo ADDRESS=192.0.2.10 bash install-kube.sh kube-parts`. Repeat them when you run it
again, which keeps the keys and objects. **Expose the API only on a private network:** every client with write access
can start workloads.

`a4s update` updates the add-on together with a4s. To remove it, download `remove-kube.sh` from the same release and run
it with `sudo bash remove-kube.sh --yes`. It deletes the API with its objects and ends all workloads that came from it.
Their volumes remain.

## Use kubectl and Helm

```bash
sudo -i
export PATH=$PATH:/opt/a4s/bin KUBECONFIG=/etc/a4s-kube/admin.kubeconfig
helm install podinfo podinfo --repo https://stefanprodan.github.io/podinfo -n shop --create-namespace --wait
kubectl logs deploy/podinfo -n shop
```

Helm is not included. RBAC works as in Kubernetes and controls who can write an object. The a4s kernel decides whether
the workload runs, with the same rules as for a goal from Git. If it rejects the workload, `kubectl describe` shows the
reason, and `kubectl rollout status` and `helm install --wait` fail:

```text
Warning  NotAccepted  container "web" runs as root, which workload "shop-web" of goal "shop-web" is not granted
```

| Workload | Requirement |
| --- | --- |
| Runs as root, as many images do, or adds capabilities | A [grant](control-protocol.md#workload-grants), and the container ceiling of the node |
| Has an Ingress | The approval `public-route` |
| Has volumes | For each update and for removal, the approval `destroy-stateful`, or the grants `replace_stateful` and `end_stateful` |

A deleted workload with volumes runs until its removal is approved. Goal and workload names start with the namespace,
except in `default`, so one grant can cover a namespace. These are the capabilities of root in a Kubernetes container
that a4s supports:

```json
{"grants": [{"goal": "shop-*", "workload": "shop-*", "root": true,
  "capabilities": ["CHOWN", "DAC_OVERRIDE", "FOWNER", "KILL", "NET_BIND_SERVICE", "SETGID", "SETUID"],
  "replace_stateful": true, "end_stateful": true}]}
```

## Use operators

An operator is a program that watches its own kinds of objects and creates workloads for them. Install its chart as
usual:

```bash
helm install cert-manager cert-manager --repo https://charts.jetstack.io -n cert-manager --create-namespace \
  --set crds.enabled=true --wait
```

- **Access to the API.** A pod that names a service account of its own gets a token and can connect to the API. Its
  permissions are the roles that the chart creates (RBAC). Pods with the `default` account get neither.
- **What an operator creates becomes a goal.** The a4s kernel applies the same grants and approvals. An operator that
  replaces pods with volumes, as databases do, needs the grants `replace_stateful` and `end_stateful`. Without them the
  pod stays in the state `Terminating` until you approve its end.
- **Tokens** are valid for one year. `a4s-kube` replaces them 60 days before they expire, which restarts the pods. A
  running Job keeps its token.

| Tested in CI | Verified |
| --- | --- |
| cert-manager | Issues a certificate, and its webhook rejects an invalid object |
| CloudNativePG | A PostgreSQL cluster with two instances, a write through the Service of the primary, and a failover |

Other operators can fail. Common reasons are `exec`, a privileged container, or a kind from the list of
[unsupported features](#unsupported-features). The events of the pod name the reason.

## Supported features

The [mapping](kubernetes.md#mapping) of `a4s convert` applies, with these differences:

| Feature | Behavior |
| --- | --- |
| Service | `store`, `store.shop` and `store.shop.svc.cluster.local` resolve to the workload, with the ports of the Service |
| Image tag | Resolved to a digest once, and again only when the manifest names another tag |
| No `runAsUser` | The user of the image |
| No requests or limits | 50 millicores and 128 MiB. Memory limit: 512 MiB, or twice the request if that is more |
| No NetworkPolicy, or for one direction only | The rest is open: other workloads and the internet, but no other private addresses, and of the node itself only ports 80 and 443 on its public addresses |
| `grpc` probe | A TCP connection to the port |
| Secret | Encrypted in the store of the API and for the node, in memory on the node. Values must be text |
| Credential as a literal in `env` | Moved to a secret, because goals are stored in plain text |
| `kubectl rollout restart`, changed template annotation | Replaces the replicas |
| `replicas: 0` | Removes the goal |
| StatefulSet | Replicas have the names `db-1.db-headless` and `db-1.db-headless.shop.svc.cluster.local`, and a volume each |
| DaemonSet | One replica on the node of the add-on |
| Pod of a workload | Read-only view with logs. To restart a workload, use `kubectl rollout restart` |
| Pod created directly | One goal with one replica. Changed labels apply to Services without a restart. A deleted pod disappears after its container has stopped |
| Two objects with the same goal name, such as `x-db` in namespace `shop` and `db` in `shop-x` | The first one keeps the name, and the other one is rejected. The name is free when the first namespace is deleted. A volume stays with its namespace for as long as it exists |
| Volume of a removed goal from Git | Belongs to the first claim that results in its name. This is how data moves from a goal to the add-on |
| Webhook, aggregated API | Called at the address of a ready pod. EndpointSlices are maintained |
| `httpGet` probe with `https` | The certificate is not verified, as in Kubernetes |
| Deleted PersistentVolumeClaim | The volume remains on the node, as after every removal |

## Unsupported features

Unsupported kinds are stored without effect. A workload that uses an unsupported field reports it in its events.

| Feature | Alternative or reason |
| --- | --- |
| `kubectl exec`, `attach`, `port-forward`, `cp`, `logs --previous` | a4s gives no access to running containers and keeps one log for each |
| ReplicaSet | Use a Deployment |
| Service of type `LoadBalancer` or `NodePort` | Reachable only inside. Use an Ingress |
| UDP ports | Only TCP is supported |
| Privileged containers, host network, host processes | Use added capabilities and `hostPath`, with a grant |
| Autoscaling, quotas, priorities | Set `replicas` |
| Several nodes | All workloads run on the node of this host |

## Back up and restore

The objects are in the SQLite file `/var/lib/a4s-kube/objects.db`, the keys in `/etc/a4s-kube`. Copy the file with
`sqlite3 objects.db ".backup copy.db"` and add both to the [recovery archive](recovery.md), or keep the manifests in
Git. Without `encryption.yaml`, the Secrets in a copy cannot be read. Also keep `/var/lib/a4s-kube/names.json`, which
records the namespace of each goal and volume. Without it, a volume that no workload uses belongs to the oldest claim
that results in its name.

If the store is lost or replaced, `a4s-kube` detects it and removes no goals. It adopts workloads that you apply again
without a restart. When all objects are back, start `a4s-kube` once with the additional option `--new-store` to remove
the goals that no longer have an object.

## Security

- All four services run as the user `a4s-kube`, without capabilities, and can write only to `/var/lib/a4s-kube`.
- `a4s-kube` changes only the goals that it created (`kubernetes.live`). Goals from Git can run on the same host.
- `a4s-kube` signs no approvals, but the server accepts them from its operator key, `/etc/a4s-kube/operator`. Protect
  this file. [Security](security.md#kubernetes-add-on) describes how to revoke it and what a grant for `*` means.
- `kube-controller-manager` runs only for namespaces, garbage collection, service accounts, finished Jobs,
  EndpointSlices and the certificate authority of the API.
- Port 6443 of the container bridge leads to the API, for pods with a service account. The file `/etc/a4s/host-ports`
  opens it in the host firewall.
