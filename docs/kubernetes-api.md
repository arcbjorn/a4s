# A Kubernetes API in front of a4s

With this add-on, `kubectl`, Helm and other tools that talk to Kubernetes work with a4s. The API is
the original one: an unmodified `kube-apiserver` keeps the objects and answers. Behind it there is
no scheduler, no kubelet and no controller for workloads. `a4s-kube` takes their place: it
makes a [goal](control-protocol.md) from each workload, and writes back what became of it.

![Kubernetes stores the web Deployment in namespace shop. The adapter submits shop-web. The a4s kernel refuses to run the container as root without a grant. The Deployment stays at 0/1 and kubectl describe shows NotAccepted.](assets/kubernetes-api.svg)

It is for a host from the [installer](install.md), takes about 200 MB of memory with a handful of apps, and is not
installed unless you ask for it. To move manifests over once, [`a4s convert`](kubernetes.md) is enough and needs none
of this.

**This is not a Kubernetes distribution, and it is not certified as one.** Tools for Kubernetes work, and
so do most apps that do not talk to Kubernetes themselves. [What does not work](#what-does-not-work) is
listed. On every change, CI [installs charts as they are published](../.github/workflows/kubernetes.yml), with real
containers: Gitea, Grafana, Nextcloud, podinfo, Uptime Kuma, Vaultwarden and the blackbox exporter, and once a week
Metabase.

## Installing it

```bash
a4s update fetch --add-on kube --into kube-parts      # gets the parts of the release, checked
curl -fsSLO https://github.com/arcbjorn/a4s/releases/latest/download/install-kube.sh
sudo bash install-kube.sh kube-parts
sudo KUBECONFIG=/etc/a4s-kube/admin.kubeconfig kubectl get nodes
```

`a4s update` keeps it up to date with everything else. `remove-kube.sh --yes`, from the same place, takes it away again, with
the apps that came from it. Their volumes stay.

The API listens on `127.0.0.1:6443`. `ADDRESS=100.64.0.7 ./install-kube.sh kube-parts` makes it another address of
the host. Whoever has a certificate for it can start apps, so that belongs on a private network. RBAC works
as in Kubernetes, for other users than the admin.

## What a cluster admin may do, and a4s decides

The API decides who may write an object. Whether that runs is for the kernel of a4s to decide, exactly
as for a goal from git. What it refuses is written to the object:

```console
$ kubectl get deploy web
NAME   READY   UP-TO-DATE   AVAILABLE
web    0/1     0            0
$ kubectl describe deploy web
...
  Warning  NotAccepted  container "web" runs as root, which workload "shop-web" of goal "shop-web" is not granted
```

`kubectl rollout status` and `helm install --wait` fail in that case and do not wait for nothing.

- **Root and capabilities** need a [grant](control-protocol.md#grants-for-single-workloads), and many
  images start as root. A name in the workload policy can end in `*`, so one entry can be for a namespace:

  ```json
  {"grants": [{"goal": "shop-*", "workload": "shop-*", "root": true,
    "capabilities": ["CHOWN", "DAC_OVERRIDE", "FOWNER", "KILL", "NET_BIND_SERVICE", "SETGID", "SETUID"],
    "replace_stateful": true, "end_stateful": true}]}
  ```

  These are what root has in a container of Kubernetes, as far as a4s has them. The
  `--container-ceiling` of the node has to allow them too.
- **An Ingress** is a public route, and waits for `a4s approve --scope public-route`.
- **An app with volumes** is only replaced or ended with an approval each time. With `replace_stateful` an update
  needs none, and with `end_stateful` neither does deleting it. Without the second one, an app that was deleted here
  goes on running until somebody approves its end with `--scope destroy-stateful`. Its volumes stay in any case.

Goals that came from here have `"live": true` under `kubernetes`. `a4s-kube` touches no others, so goals from git
and apps from Kubernetes go side by side.

## What becomes of a manifest

The table in [goals and Kubernetes objects](kubernetes.md#what-becomes-what) counts here too. These things are
different, because nobody reads what comes out:

| In Kubernetes | Here |
|---|---|
| Names of Services | They stay: `store`, `store.shop` and `store.shop.svc.cluster.local` lead to the app, and so does the port of the Service. They have no address of their own |
| A tag | What it stood for when it was first seen. It means another image once the manifest names another tag |
| No user | Who the image says |
| A volume from a ConfigMap, a Secret, or `projected` | The same directory, links included |
| No requests or limits | 50 millicores and 128 MiB; at most 512 MiB, or twice what is requested. `--default-*` of `a4s-kube` changes that |
| No NetworkPolicy | The other apps and the internet can be reached, but nothing else of the host or its networks |
| Secrets | Encrypted for the node, in memory there. In the store of the API they are encrypted as well |
| A password written into `env` | It is put into a secret, because goals are kept in history |
| `kubectl rollout restart`, a changed annotation of the template | New copies |
| `replicas: 0` | The goal is taken away, and comes back later. Volumes stay |
| Pods | They are shown, with their logs. Changing or deleting one does nothing; use `rollout restart` |
| A PersistentVolumeClaim that is deleted | The volume stays on the node |

## What does not work

| Kubernetes | Why, or what instead |
|---|---|
| `kubectl exec`, `attach`, `port-forward`, `cp` | a4s lets nobody into a running container |
| Operators, custom resources with a controller | They are stored, and most need rights or pods that a4s does not give |
| An app that asks the Kubernetes API | No container gets a token |
| DaemonSet, bare pods, ReplicaSet | A Deployment |
| A StatefulSet with claims and several replicas | One app for each |
| LoadBalancer, NodePort | An Ingress |
| UDP | a4s leads TCP |
| Privileged containers, the network or processes of the host | `add_capabilities` and `host_paths`, with a grant |
| Autoscaling, quotas, priorities | The number of copies in the manifest |
| More than one node | Everything runs on the node of this host |
| Aggregated APIs, admission webhooks in the cluster | |

An object of a kind that is not carried out is kept and does nothing. A workload that asks for something from
this list says so in its events.

## If its store is lost

The objects are in `/var/lib/a4s-kube/objects.db`, a SQLite file. `sqlite3 objects.db ".backup copy.db"` copies it while it is
used. Its keys are in `/etc/a4s-kube`; without `encryption.yaml` the Secrets in a copy cannot be read. Put both into
the archive of [`a4s recovery`](recovery.md), or keep the manifests in git, where they belong anyway.

An empty store does not end the apps. `a4s-kube` knows its store again, and with another one it takes no goal
away: it says so in its log, and apps that are applied again are taken over as they run. When everything is back,
start it once with `--new-store`, and it ends what is not there any more.

## How it is confined

- All four programs run as the user `a4s-kube`, without capabilities, and cannot write outside of
  `/var/lib/a4s-kube`. The store listens on a socket that only this user can open.
- `a4s-kube` has an operator key of its own, `kube`. It can submit and remove goals, like any operator. It cannot sign
  approvals: they need the key of a person. Remove `/etc/a4s-server/operators/kube.pub` and restart
  the server to end its access at once.
- `kube-controller-manager` runs with four controllers that clean up: namespaces, dependents of
  deleted objects, service accounts, and finished jobs. None of them makes pods.
- No container gets a token for the API.

**Whoever controls this API can start anything that the workload policy lets through.** Grants for `*` hand
that decision to the API. On a host with other apps, give them to single namespaces.
