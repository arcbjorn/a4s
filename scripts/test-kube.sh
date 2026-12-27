#!/bin/bash
# Tries the Kubernetes API in front of a4s with real containers, on a machine that can be lost:
# it installs a4s, puts the API in front, runs apps, and looks whether they answer. Afterwards it
# takes everything away again.
#
#   sudo scripts/test-kube.sh PARTS apps              apps of its own, for everything one can say
#   sudo scripts/test-kube.sh PARTS sets              a StatefulSet with three pods, and a DaemonSet
#   sudo scripts/test-kube.sh PARTS operators NAME    a chart whose program uses the Kubernetes API:
#                                                     cert-manager or cloudnative-pg
#   sudo scripts/test-kube.sh PARTS charts NAME...    charts as they are published, see below
#
# CI runs these side by side, each on a machine of its own. The parts are those of
# scripts/get-parts.sh PARTS kube.
set -uo pipefail
[ "$(id -u)" = 0 ] || { echo "run it as root" >&2; exit 1; }
cd "$(dirname "${BASH_SOURCE[0]}")/.." || exit 1
parts=${1:?name the directory with the parts} what=${2:?say apps, sets, operators or charts}
shift 2
export PATH=/opt/a4s/bin:$PATH KUBECONFIG=/etc/a4s-kube/admin.kubeconfig
bad=0 log=$(mktemp -d)
# On GitHub these lines are shown at the top of the run, where everybody can read them.
good() { echo "ok    $*"; echo "ok $*" >>"$log/results"; }
fail() { bad=1; echo "FAIL  $1"; echo "FAIL $1" >>"$log/results"; echo "::error title=$1::$(printf '%s' "${2:-}" | tail -c 3000 | sed ':a;N;$!ba;s/%/%25/g;s/\r//g;s/\n/%0A/g')"; }
check() { # what, command...
	local what=$1 out; shift
	if out=$("$@" 2>&1); then good "$what"; else fail "$what" "$out"; fi
}

grants='"root": true, "capabilities": ["CHOWN", "DAC_OVERRIDE", "FOWNER", "KILL", "NET_BIND_SERVICE", "SETGID", "SETUID"]'
export NODE_ID=one ENVIRONMENT=production CPU_MILLIS=${CPU_MILLIS:-3500} MEMORY_MB=${MEMORY_MB:-12000}
# Some machines of GitHub have a program of their own on 443, and nothing here is asked there.
[ -z "$(ss -Hltn 'sport = :443')" ] || export GATEWAY_PORTS=80
bash scripts/install.sh "$parts" || exit 1
echo "{\"grants\": [{\"goal\": \"*\", \"workload\": \"*\", $grants, \"replace_stateful\": true, \"end_stateful\": true}]}" >/etc/a4s-server/workload-policy.json
echo "{$grants}" >/etc/a4s/container-ceiling.json
bash scripts/install.sh "$parts" && bash scripts/install-kube.sh "$parts" || { journalctl -u 'a4s*' --no-pager | tail -40; exit 1; }
check "the node is ready" kubectl wait --for=condition=ready node/one --timeout=60s

kubectl create namespace shop
chart() { # name, chart, repository, more...
	local name=$1 chart=$2 repository=$3 begin=$SECONDS out; shift 3
	if out=$(helm install "$name" "$chart" --repo "$repository" -n shop --wait --timeout 5m "$@" 2>&1); then
		good "chart $chart ($((SECONDS - begin)) s)"
	else
		out="$out
$(kubectl get events -n shop --field-selector type=Warning 2>&1 | grep -- "$name" | tail -5)
$(for file in /var/log/a4s/allocations/shop-"$name"*; do echo "== $file"; tail -8 "$file"; done 2>&1)"
		fail "chart $chart" "$out"
	fi
}
declare -A published=(
	[podinfo]="podinfo https://stefanprodan.github.io/podinfo"
	[kuma]="uptime-kuma https://dirsigler.github.io/uptime-kuma-helm"
	[vault]="vaultwarden https://guerzon.github.io/vaultwarden"
	[grafana]="grafana https://grafana.github.io/helm-charts"
	[metabase]="metabase https://pmint93.github.io/helm-charts"
	[nextcloud]="nextcloud https://nextcloud.github.io/helm/"
	[blackbox]="prometheus-blackbox-exporter https://prometheus-community.github.io/helm-charts"
	[gitea]="gitea https://dl.gitea.com/charts/ --set postgresql-ha.enabled=false,valkey-cluster.enabled=false
		--set gitea.config.database.DB_TYPE=sqlite3,gitea.config.session.PROVIDER=memory,gitea.config.cache.ADAPTER=memory,gitea.config.queue.TYPE=level"
)

ask() { # name of the job, label, command
	kubectl apply -f - >/dev/null <<Y
apiVersion: batch/v1
kind: Job
metadata: {name: $1, namespace: shop}
spec:
  backoffLimit: 0
  template:
    metadata: {labels: {app: $2}}
    spec: {restartPolicy: Never, containers: [{name: a, image: "busybox:1.37", command: [sh, -c, '$3']}]}
Y
	kubectl wait --for=condition="${4:-complete}" "job/$1" -n shop --timeout=120s >/dev/null 2>&1
	local ended=$?
	cat "/var/log/a4s/allocations/shop-$1-0.a.log" 2>/dev/null
	return $ended
}

charts() {
	command -v helm >/dev/null || { fail "helm" "it is not installed"; return; }
	for name in "$@"; do
		local words; read -r -d '' -a words <<<"${published[$name]:?no such chart}"
		chart "$name" "${words[@]}" &
	done
	wait
	case " $* " in *" podinfo "*)
		check "a chart answers behind its service" ask chart asks "wget -T 5 -qO- http://podinfo:9898/healthz | grep -i ok"
		check "logs" bash -c '[ -n "$(kubectl logs deploy/podinfo -n shop --tail=5)" ]'
		;;
	esac
}

apps() {
# It is in no other object and in no command, so wherever it turns up it got out of the Secret.
phrase=$(head -c 12 /dev/urandom | base64 | tr -d '/+=')
digest=$(printf %s "$phrase" | md5sum | cut -c1-32)
kubectl apply -f - <<Y
apiVersion: v1
kind: Secret
metadata: {name: word, namespace: shop}
stringData: {PHRASE: "$phrase"}
---
apiVersion: v1
kind: ConfigMap
metadata: {name: scripts, namespace: shop}
data:
  serve.sh: |
    #!/bin/sh
    mkdir -p /www && echo "phrase=\$(printf %s "\$PHRASE" | md5sum | cut -c1-32) pod=\$POD ip=\$IP step=\$(cat /shared/step)" > /www/index.html
    date > /data/part && touch /shared/ready
    exec httpd -f -p 8080 -h /www
---
apiVersion: v1
kind: PersistentVolumeClaim
metadata: {name: disk, namespace: shop}
spec: {accessModes: [ReadWriteOnce], resources: {requests: {storage: 1Gi}}}
---
apiVersion: v1
kind: Service
metadata: {name: hand, namespace: shop}
spec: {selector: {app: hand}, ports: [{port: 80, targetPort: 8080}]}
---
apiVersion: apps/v1
kind: Deployment
metadata: {name: hand, namespace: shop}
spec:
  selector: {matchLabels: {app: hand}}
  template:
    metadata: {labels: {app: hand}}
    spec:
      terminationGracePeriodSeconds: 1 # busybox does not listen as the first process
      initContainers:
      - {name: before, image: "busybox:1.37", command: [sh, -c, "echo done > /shared/step"], volumeMounts: [{name: shared, mountPath: /shared}]}
      containers:
      - name: hand
        image: busybox:1.37
        command: [/scripts/serve.sh]
        env:
        - {name: PHRASE, valueFrom: {secretKeyRef: {name: word, key: PHRASE}}}
        - {name: POD, valueFrom: {fieldRef: {fieldPath: metadata.name}}}
        - {name: IP, valueFrom: {fieldRef: {fieldPath: status.podIP}}}
        volumeMounts:
        - {name: shared, mountPath: /shared}
        - {name: scripts, mountPath: /scripts/serve.sh, subPath: serve.sh}
        - {name: disk, mountPath: /data, subPath: deep/inside}
        - {name: together, mountPath: /together}
        # It is only ready if the command gets the variables of the container, secrets included.
        readinessProbe: {exec: {command: [sh, -c, 'test -e /shared/ready && test \${#PHRASE} = ${#phrase} && test -L /together/PHRASE && test -s /together/sub/serve']}}
      volumes:
      - {name: shared, emptyDir: {}}
      - {name: scripts, configMap: {name: scripts, defaultMode: 0755}}
      - {name: disk, persistentVolumeClaim: {claimName: disk}}
      - {name: together, projected: {sources: [{secret: {name: word}}, {configMap: {name: scripts, items: [{key: serve.sh, path: sub/serve}]}}]}}
---
apiVersion: apps/v1
kind: Deployment
metadata: {name: closed, namespace: shop}
spec:
  selector: {matchLabels: {app: closed}}
  template:
    metadata: {labels: {app: closed}}
    spec: {terminationGracePeriodSeconds: 1, containers: [{name: a, image: "busybox:1.37", command: [httpd, -f, -p, "8080", -h, /etc], ports: [{containerPort: 8080}]}]}
---
apiVersion: v1
kind: Service
metadata: {name: closed, namespace: shop}
spec: {selector: {app: closed}, ports: [{port: 8080}]}
---
apiVersion: networking.k8s.io/v1
kind: NetworkPolicy
metadata: {name: closed, namespace: shop}
spec: {podSelector: {matchLabels: {app: closed}}, policyTypes: [Ingress], ingress: [{from: [{podSelector: {matchLabels: {app: friend}}}]}]}
Y
check "an app with everything" kubectl rollout status deploy/hand -n shop --timeout=180s
check "an app with a policy" kubectl rollout status deploy/closed -n shop --timeout=120s
{
check "a service by its short name, on its own port" ask short asks "wget -T 5 -qO- http://hand | grep \"phrase=$digest pod=shop-hand-0 ip=172.30.42.* step=done\"" &
check "a service by its long name" ask long asks "wget -T 5 -qO- http://hand.shop.svc.cluster.local:80/ | grep $digest" &
check "the internet by its name" ask outside asks "wget -T 10 -qO- http://example.com | grep -i example" &
check "a policy lets a friend in" ask friend friend "wget -T 5 -qO- http://closed:8080/passwd" &
check "a policy keeps others out" ask stranger stranger "wget -T 3 -qO- http://closed:8080/passwd" failed &
wait
}
check "nobody gets a shell" bash -c '! kubectl exec deploy/hand -n shop -- id'
check "a part of a volume is on the disk of the node" test -s /var/lib/a4s/volumes/shop-disk/deep/inside/part
# Several times: what is told of an app and what is asked of it cross each other here.
for round in 1 2 3; do
	check "restart $round" bash -c 'before=$(kubectl get pod shop-hand-0 -n shop -o jsonpath="{.metadata.uid}"); kubectl rollout restart deploy/hand -n shop && sleep 1 &&
	kubectl rollout status deploy/hand -n shop --timeout=120s && [ "$(kubectl get pod shop-hand-0 -n shop -o jsonpath="{.metadata.uid}")" != "$before" ] ||
	{ kubectl get deploy hand -n shop -o jsonpath="{.metadata.generation} {.metadata.resourceVersion} {.status}"; echo; a4s status shop-hand; exit 1; }'
done
check "an image that is not there says so" bash -c 'kubectl create deployment lost --image=ghcr.io/example/not-there:1 -n shop
	for _ in $(seq 100); do kubectl describe deploy lost -n shop | grep NotAccepted && exit 0; sleep 0.3; done; exit 1'
check "secrets are encrypted in the store" bash -c "! grep -a -q $phrase /var/lib/a4s-kube/objects.db*"
check "no secret in the history of a4s" bash -c "! grep -a -q $phrase /var/lib/a4s-server/events.log*"
}

# Every pod says who it is and how often it was started, from a volume of its own.
sets() {
kubectl apply -f - <<Y
apiVersion: v1
kind: Service
metadata: {name: db-headless, namespace: shop}
spec: {clusterIP: None, selector: {app: db}, ports: [{port: 8080}]}
---
apiVersion: apps/v1
kind: StatefulSet
metadata: {name: db, namespace: shop}
spec:
  serviceName: db-headless
  replicas: ${1:-3}
  selector: {matchLabels: {app: db}}
  template:
    metadata: {labels: {app: db}}
    spec:
      terminationGracePeriodSeconds: 1
      containers:
      - name: db
        image: busybox:1.37
        env: [{name: POD, valueFrom: {fieldRef: {fieldPath: metadata.name}}}]
        command: [sh, -c, 'n=\$((\$(cat /data/starts || echo 0) + 1)); echo \$n > /data/starts; echo "\$POD start \$n" > /data/index.html; exec httpd -f -p 8080 -h /data']
        ports: [{containerPort: 8080}]
        readinessProbe: {httpGet: {path: /, port: 8080}}
        volumeMounts: [{name: data, mountPath: /data}]
  volumeClaimTemplates:
  - {metadata: {name: data}, spec: {accessModes: [ReadWriteOnce], resources: {requests: {storage: 1Gi}}}}
---
apiVersion: apps/v1
kind: DaemonSet
metadata: {name: agent, namespace: shop}
spec:
  selector: {matchLabels: {app: agent}}
  template:
    metadata: {labels: {app: agent}}
    spec: {terminationGracePeriodSeconds: 1, containers: [{name: a, image: "busybox:1.37", command: [sleep, infinity]}]}
Y
check "a StatefulSet with three pods" kubectl rollout status sts/db -n shop --timeout=180s
check "a DaemonSet" kubectl rollout status ds/agent -n shop --timeout=120s
check "which counts one node" bash -c '[ "$(kubectl get ds agent -n shop -o jsonpath="{.status.desiredNumberScheduled}/{.status.numberReady}")" = 1/1 ]'
check "each pod has a claim of its own" bash -c '[ "$(kubectl get pods -n shop -l app=db -o jsonpath="{.items[*].spec.volumes[0].persistentVolumeClaim.claimName}")" = "data-db-0 data-db-1 data-db-2" ]'
for number in 0 1 2; do
	check "pod $number by the name that charts use" ask "name-$number" asks "wget -T 5 -qO- http://db-$number.db-headless:8080/ | grep \"shop-db-$number start 1\""
done
check "a restart goes through all of them" bash -c 'kubectl rollout restart sts/db -n shop && sleep 2 && kubectl rollout status sts/db -n shop --timeout=180s'
check "and each finds its data again" ask again asks "for n in 0 1 2; do wget -T 5 -qO- http://db-\$n.db-headless:8080/ | grep \"shop-db-\$n start 2\" || exit 1; done"
}

# cert-manager as it is published: three programs that watch the API, its own kinds of objects, and a
# webhook that the API asks about each of them.
operators() {
	command -v helm >/dev/null || { fail "helm" "it is not installed"; return; }
	case ${1:-} in
	cert-manager) certificates ;;
	cloudnative-pg) databases ;;
	*) fail "operators" "say cert-manager or cloudnative-pg" ;;
	esac
}

# CloudNativePG as it is published: it creates the pods of a database itself, tells the primary one from
# the other by a label, and lets another one take over.
databases() {
	chart cnpg cloudnative-pg https://cloudnative-pg.github.io/charts
	kubectl apply -f - <<Y || fail "a Cluster" "the API did not take it"
apiVersion: postgresql.cnpg.io/v1
kind: Cluster
metadata: {name: pg, namespace: shop}
spec: {instances: 2, storage: {size: 1Gi}, resources: {requests: {memory: 256Mi, cpu: 100m}, limits: {memory: 512Mi, cpu: "1"}}}
Y
	if out=$(kubectl wait --for=condition=ready cluster/pg -n shop --timeout=300s 2>&1); then
		good "a database with two instances"
	else
		fail "a database with two instances" "$out
$(kubectl get cluster,pods,pvc -n shop -o wide 2>&1)
$(kubectl get events -n shop --field-selector type=Warning 2>&1 | tail -8)
$(for file in /var/log/a4s/allocations/shop-pg-*; do echo "== $file"; tail -4 "$file" | cut -c1-400; done 2>&1)"
		return
	fi
	sql() { # name of the job, statement
		kubectl apply -f - >/dev/null <<Y
apiVersion: batch/v1
kind: Job
metadata: {name: $1, namespace: shop}
spec:
  backoffLimit: 0
  template:
    metadata: {labels: {app: sql}}
    spec:
      restartPolicy: Never
      containers: [{name: a, image: "postgres:18-alpine", command: [sh, -c, 'for i in \$(seq 40); do psql "\$URI" -tAc "$2" && exit 0; sleep 2; done; exit 1'],
        env: [{name: URI, valueFrom: {secretKeyRef: {name: pg-app, key: uri}}}]}]
Y
		kubectl wait --for=condition=complete "job/$1" -n shop --timeout=150s >/dev/null 2>&1
		tail -3 "/var/log/a4s/allocations/shop-$1-0.a.log" 2>/dev/null
	}
	check "an app writes to it, by the Secret and the Service that it made" bash -c "$(declare -f sql); sql writes 'create table t as select generate_series(1, 1000) as n' | grep 'SELECT 1000'"
	primary=$(kubectl get cluster pg -n shop -o jsonpath='{.status.currentPrimary}')
	kubectl delete pod "$primary" -n shop --wait=false >/dev/null
	check "the other instance takes over" bash -c "for i in \$(seq 60); do now=\$(kubectl get cluster pg -n shop -o jsonpath='{.status.currentPrimary}'); [ \"\$now\" != $primary ] && [ -n \"\$now\" ] && exit 0; sleep 2; done; kubectl get pods,cluster -n shop; exit 1"
	check "with all data, under the same name" bash -c "$(declare -f sql); sql reads 'insert into t values (0) returning (select count(*) from t)' | grep 1000"
	check "and the first one comes back beside it" kubectl wait --for=condition=ready cluster/pg -n shop --timeout=240s
	kubectl delete cluster pg -n shop --wait=false >/dev/null
	check "its pods go with it" bash -c 'for i in $(seq 60); do [ -z "$(kubectl get pods -n shop -l cnpg.io/cluster=pg -o name)" ] && exit 0; sleep 1; done; kubectl get pods -n shop; exit 1'
}

certificates() {
	chart cert-manager cert-manager https://charts.jetstack.io --set crds.enabled=true
	kubectl apply -f - <<Y || fail "an Issuer and a Certificate" "the API did not take them"
apiVersion: cert-manager.io/v1
kind: Issuer
metadata: {name: own, namespace: shop}
spec: {selfSigned: {}}
---
apiVersion: cert-manager.io/v1
kind: Certificate
metadata: {name: site, namespace: shop}
spec: {secretName: site-tls, dnsNames: [site.example.com], issuerRef: {name: own}}
Y
	check "a certificate is issued" kubectl wait --for=condition=ready certificate/site -n shop --timeout=90s
	check "and is in a Secret" bash -c 'kubectl get secret site-tls -n shop -o jsonpath="{.data.tls\.crt}" | base64 -d | openssl x509 -noout -ext subjectAltName | grep site.example.com'
	check "the webhook refuses what is wrong" bash -c '! kubectl create -n shop -f - <<<"{apiVersion: cert-manager.io/v1, kind: Certificate, metadata: {name: bad}, spec: {secretName: x, issuerRef: {name: own}}}"'
	check "an app without an account gets no token" ask none none "test ! -e /var/run/secrets/kubernetes.io && test -z \"\$KUBERNETES_SERVICE_HOST\""
	check "and does not reach the API" ask far far "! nc -w 3 172.30.42.1 6443 </dev/null"
	kubectl create serviceaccount reader -n shop
	kubectl create role reader -n shop --verb=get,list --resource=pods
	kubectl create rolebinding reader -n shop --role=reader --serviceaccount=shop:reader
	kubectl apply -f - <<Y
apiVersion: batch/v1
kind: Job
metadata: {name: reads, namespace: shop}
spec:
  backoffLimit: 0
  template:
    metadata: {labels: {app: reads}}
    spec:
      serviceAccountName: reader
      restartPolicy: Never
      containers:
      - name: a
        image: curlimages/curl:8.24.0
        command: [sh, -c, 'at=/var/run/secrets/kubernetes.io/serviceaccount; ask() { curl -s -o /dev/null -w "%{http_code} " --cacert \$at/ca.crt -H "Authorization: Bearer \$(cat \$at/token)" https://\$KUBERNETES_SERVICE_HOST:\$KUBERNETES_SERVICE_PORT/api/v1/namespaces/\$(cat \$at/namespace)/\$1; }; ask pods; ask secrets']
Y
	check "an app may do with its token what its role says" bash -c 'kubectl wait --for=condition=complete job/reads -n shop --timeout=90s >/dev/null; grep "200 403" /var/log/a4s/allocations/shop-reads-0.a.log'
}

# What runs in the background can only say in this file that it has failed.
failed() { grep '^FAIL ' "$log/results" >/dev/null 2>&1; }
begin=$SECONDS
case $what in
apps) apps ;;
sets) sets ;;
operators) operators "$@" ;;
charts) charts "$@" ;;
*) fail "$what" "say apps, sets, operators or charts" ;;
esac
echo "that took $((SECONDS - begin)) s"
kubectl get deploy,sts,ds,pods -n shop
for unit in a4s-server a4s-node a4s-kine a4s-kube-apiserver a4s-kube-controller-manager a4s-kube; do
	echo "$unit $(($(systemctl show "$unit" -p MemoryCurrent --value) >> 20)) MB"
done | tee "$log/memory"
check "deleting the namespace" kubectl delete namespace shop --timeout=60s
# There are few enough for a4s to take them away at once: it stops no more than twelve in ten minutes.
check "no container is left" bash -c 'for i in $(seq 120); do [ -z "$(ctr --address /run/a4s-containerd/containerd.sock -n a4s containers ls -q)" ] && exit 0; sleep 0.5; done
	ctr --address /run/a4s-containerd/containerd.sock -n a4s containers ls; a4s status; exit 1'
check "nothing is mounted any more" bash -c '! grep -q "/run/a4s/files/.parts/" /proc/mounts'
check "taking the API away" bash scripts/remove-kube.sh --yes
check "a4s goes on without it" systemctl is-active a4s-server a4s-node
echo "::notice title=$what $*::$(sed ':a;N;$!ba;s/\n/%0A/g' "$log/results")%0A%0A$(sed ':a;N;$!ba;s/\n/%0A/g' "$log/memory")"
! failed || bad=1
if [ $bad = 1 ]; then
	echo "::error title=server::$(journalctl -u a4s-server -u a4s-node -o cat --no-pager | grep -E '"level":"(WARN|ERROR)"' | cut -c1-400 | sort | uniq -c | sort -rn | head -12 | sed ':a;N;$!ba;s/%/%25/g;s/\n/%0A/g')"
	echo "::error title=a4s-kube::$(journalctl -u a4s-kube -o cat --no-pager | grep -vE '"level":"INFO"' | cut -c1-400 | tail -12 | sed ':a;N;$!ba;s/%/%25/g;s/\n/%0A/g')"
fi
exit $bad
