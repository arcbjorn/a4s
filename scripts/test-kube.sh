#!/bin/bash
# Tries the Kubernetes API in front of a4s with real containers, on a machine that can be lost:
# it installs a4s, puts the API in front, installs charts as they are published, and looks
# whether the apps answer. Afterwards it takes everything away again.
#
#   sudo scripts/test-kube.sh <directory for the parts>
#
# CI runs it on a machine of its own. The parts are those of release/parts.json.
set -uo pipefail
[ "$(id -u)" = 0 ] || { echo "run it as root" >&2; exit 1; }
cd "$(dirname "${BASH_SOURCE[0]}")/.." || exit 1
parts=${1:?name the directory with the parts}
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
if command -v helm >/dev/null; then
	chart podinfo podinfo https://stefanprodan.github.io/podinfo &
	chart kuma uptime-kuma https://dirsigler.github.io/uptime-kuma-helm &
	chart vault vaultwarden https://guerzon.github.io/vaultwarden &
	chart grafana grafana https://grafana.github.io/helm-charts &
	chart metabase metabase https://pmint93.github.io/helm-charts &
	chart nextcloud nextcloud https://nextcloud.github.io/helm/ &
	chart blackbox prometheus-blackbox-exporter https://prometheus-community.github.io/helm-charts &
	chart gitea gitea https://dl.gitea.com/charts/ --set postgresql-ha.enabled=false,valkey-cluster.enabled=false \
		--set gitea.config.database.DB_TYPE=sqlite3,gitea.config.session.PROVIDER=memory,gitea.config.cache.ADAPTER=memory,gitea.config.queue.TYPE=level &
fi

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
    spec: {containers: [{name: a, image: "busybox:1.37", command: [httpd, -f, -p, "8080", -h, /etc], ports: [{containerPort: 8080}]}]}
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
check "a service by its short name, on its own port" ask short asks "wget -T 5 -qO- http://hand | grep \"phrase=$digest pod=shop-hand-0 ip=172.30.42.* step=done\""
check "a service by its long name" ask long asks "wget -T 5 -qO- http://hand.shop.svc.cluster.local:80/ | grep $digest"
check "the internet by its name" ask outside asks "wget -T 10 -qO- http://example.com | grep -i example"
check "a policy lets a friend in" ask friend friend "wget -T 5 -qO- http://closed:8080/passwd"
check "a policy keeps others out" ask stranger stranger "wget -T 5 -qO- http://closed:8080/passwd" failed
wait
check "a chart answers behind its service" ask chart asks "wget -T 5 -qO- http://podinfo:9898/healthz | grep -i ok"
check "logs" bash -c 'kubectl logs deploy/podinfo -n shop --tail=5 | grep -q .'
check "nobody gets a shell" bash -c '! kubectl exec deploy/hand -n shop -- id'
check "a part of a volume is on the disk of the node" test -s /var/lib/a4s/volumes/shop-disk/deep/inside/part
# Several times: what is told of an app and what is asked of it cross each other here.
for round in 1 2 3; do
	check "restart $round" bash -c 'before=$(kubectl get pod shop-hand-0 -n shop -o jsonpath="{.metadata.uid}"); kubectl rollout restart deploy/hand -n shop && sleep 2 &&
	kubectl rollout status deploy/hand -n shop --timeout=120s && [ "$(kubectl get pod shop-hand-0 -n shop -o jsonpath="{.metadata.uid}")" != "$before" ] ||
	{ kubectl get deploy hand -n shop -o jsonpath="{.metadata.generation} {.metadata.resourceVersion} {.status}"; echo; a4s status shop-hand; exit 1; }'
done
check "an image that is not there says so" bash -c 'kubectl create deployment lost --image=ghcr.io/example/not-there:1 -n shop; sleep 5; kubectl describe deploy lost -n shop | grep -q NotAccepted'
check "secrets are encrypted in the store" bash -c "! grep -a -q $phrase /var/lib/a4s-kube/objects.db*"
check "no secret in the history of a4s" bash -c "! grep -a -q $phrase /var/lib/a4s-server/events.log*"
kubectl get deploy,sts,pods -n shop
for unit in a4s-server a4s-node a4s-kine a4s-kube-apiserver a4s-kube-controller-manager a4s-kube; do
	echo "$unit $(($(systemctl show "$unit" -p MemoryCurrent --value) >> 20)) MB"
done | tee "$log/memory"
check "deleting the namespace" kubectl delete namespace shop --timeout=60s
# a4s takes no more than twelve copies away in ten minutes, whoever asks for it, and what comes
# before this uses up some of them. So a few may be left, if that is what holds them back.
check "no container is left, but for what the disruption budget holds" bash -c 'for i in $(seq 60); do
		left=$(ctr --address /run/a4s-containerd/containerd.sock -n a4s containers ls -q | wc -l)
		[ "$left" = 0 ] && exit 0; sleep 2
	done
	waiting=$(a4s status | awk "\$2 == \"leaving\" {print \$1}"); held=0
	for goal in $waiting; do said=$(a4s events --goal "$goal" --kind proposal.denied --since 5m | tail -1); [[ $said == *"disruption budget exhausted"* ]] && held=$((held + 1)); done
	[ "$left" -le 4 ] && [ "$held" -gt 0 ] && [ "$held" = "$(wc -w <<<"$waiting")" ] && exit 0
	echo "$left left, $held of these are held: $waiting"; a4s status; for goal in $waiting; do a4s diagnose "$goal"; done; exit 1'
check "nothing is mounted any more" bash -c '! grep -q "/run/a4s/files/.parts/" /proc/mounts'
check "taking the API away" bash scripts/remove-kube.sh --yes
check "a4s goes on without it" systemctl is-active a4s-server a4s-node
echo "::notice title=Kubernetes API with real containers::$(sed ':a;N;$!ba;s/\n/%0A/g' "$log/results")%0A%0A$(sed ':a;N;$!ba;s/\n/%0A/g' "$log/memory")"
if [ $bad = 1 ]; then
	echo "::error title=server::$(journalctl -u a4s-server -u a4s-node -o cat --no-pager | grep -E '"level":"(WARN|ERROR)"' | cut -c1-400 | sort | uniq -c | sort -rn | head -12 | sed ':a;N;$!ba;s/%/%25/g;s/\n/%0A/g')"
	echo "::error title=a4s-kube::$(journalctl -u a4s-kube -o cat --no-pager | grep -vE '"level":"INFO"' | cut -c1-400 | tail -12 | sed ':a;N;$!ba;s/%/%25/g;s/\n/%0A/g')"
fi
exit $bad
