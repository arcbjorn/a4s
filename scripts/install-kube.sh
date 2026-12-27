#!/bin/bash
# Puts an original Kubernetes API in front of the a4s of this host, so that kubectl, Helm and
# other tools for Kubernetes work with it. See docs/kubernetes-api.md.
#
#   install-kube.sh <directory with the parts>
#
# For a host from install.sh. The parts come from
# `a4s update fetch --add-on kube --into <directory>`, which gets and checks them:
# kube-apiserver, kube-controller-manager, kubectl, kine and a4s-kube.
#
# Four services are added, as a user of their own: kine keeps the objects in a file,
# kube-apiserver answers, kube-controller-manager cleans up what is deleted and tells the API where
# Services lead, and a4s-kube makes goals from workloads. They take about 200 MB. Nothing else runs as root, and nobody
# but this user reaches the store. What the goals may do is decided by a4s, as before.
#
# Running it again replaces the programs and units and keeps keys and objects.
set -euo pipefail

# Where the API listens. Another address than this host's own needs a firewall in front.
ADDRESS=${ADDRESS:-127.0.0.1}
PORT=${PORT:-6443}
# More names or addresses that the certificate is for, such as DNS:kube.example.com.
MORE_NAMES=${MORE_NAMES:-}
# What Services are given as an address. Nothing answers there: apps go by name.
SERVICE_RANGE=${SERVICE_RANGE:-10.250.0.0/16}
MEMORY_MAX=${MEMORY_MAX:-1G}

die() { echo "install-kube: $*" >&2; exit 1; }
[ "$(id -u)" = 0 ] || die "run it as root"
[ -d "${1:-}/bin" ] || die "name the directory with the parts"
parts=$(cd "$1" && pwd)
programs="kube-apiserver kube-controller-manager kubectl kine a4s-kube"
for program in $programs; do [ -s "$parts/bin/$program" ] || die "$parts/bin/$program is missing"; done
[ -e /etc/a4s/node.json ] && [ -d /etc/a4s-server/operators ] || die "there is no a4s from install.sh here"
[ -x /opt/a4s/bin/sops ] || die "a4s has no sops here, and Secrets need it"
command -v openssl >/dev/null || die "openssl is not installed"
[ "$ADDRESS" = 127.0.0.1 ] || echo "install-kube: the API will listen on $ADDRESS:$PORT. Whoever holds a certificate for it can start apps." >&2

value() { sed -n "s/.*\"$1\": *\"\([^\"]*\)\".*/\1/p" /etc/a4s/node.json; }
node=$(value node) subnet=$(value subnet)
# Where containers with a service account reach the API: a4s-kube passes them on from there.
bridge=${subnet%.*}.1
seal_to=$(sed -n 's/^# public key: //p' /var/lib/a4s/age-key.txt)
api=$(sed -n 's/.*--api \([^ ]*\).*/\1/p' /etc/systemd/system/a4s-server.service | head -1)
[ -n "$node" ] && [ -n "$subnet" ] && [ -n "$seal_to" ] && [ -n "$api" ] || die "cannot tell how a4s is set up here"

id a4s-kube >/dev/null 2>&1 || useradd --system --no-create-home --home /var/lib/a4s-kube --shell /usr/sbin/nologin a4s-kube
etc=/etc/a4s-kube pki=/etc/a4s-kube/pki
install -d -m 750 -o root -g a4s-kube $etc $pki
install -d -m 700 -o a4s-kube -g a4s-kube /var/lib/a4s-kube
for program in $programs; do install -m 755 "$parts/bin/$program" /opt/a4s/bin/$program.new; done
for program in $programs; do mv /opt/a4s/bin/$program.new /opt/a4s/bin/$program; done

# Certificates. The authority stays on this host, and every program has one of its own.
cd $pki
umask 027
new_key() { openssl ecparam -name prime256v1 -genkey -noout | openssl pkcs8 -topk8 -nocrypt -out "$1"; }
if [ ! -e ca.crt ]; then
	new_key ca.key
	openssl req -x509 -new -key ca.key -days 3650 -subj /CN=a4s-kube -out ca.crt
	chmod 600 ca.key
fi
certificate() { # name, subject, usage, names
	[ ! -e "$1.crt" ] || [ -n "${5:-}" ] || return 0
	[ -e "$1.key" ] || new_key "$1.key"
	openssl req -new -key "$1.key" -subj "$2" -out "$1.csr"
	printf 'basicConstraints=CA:FALSE\nkeyUsage=digitalSignature\nextendedKeyUsage=%s\n%s\n' "$3" "${4:+subjectAltName=$4}" >"$1.ext"
	openssl x509 -req -in "$1.csr" -CA ca.crt -CAkey ca.key -CAcreateserial -days 3650 -extfile "$1.ext" -out "$1.crt" 2>/dev/null
	rm -f "$1.csr" "$1.ext"
}
names="DNS:localhost,DNS:kubernetes,DNS:kubernetes.default.svc,DNS:kubernetes.default.svc.cluster.local,IP:127.0.0.1,IP:$bridge"
[ "$ADDRESS" = 127.0.0.1 ] || names="$names,IP:$ADDRESS"
# Made anew each time, because the names can be other ones.
certificate apiserver /CN=kube-apiserver serverAuth "$names${MORE_NAMES:+,$MORE_NAMES}" again
certificate logs /CN=a4s-kube serverAuth IP:127.0.0.1
certificate apiserver-client /CN=kube-apiserver-client clientAuth
certificate admin /O=system:masters/CN=admin clientAuth
certificate a4s-kube /O=system:masters/CN=a4s-kube clientAuth
certificate controller-manager /CN=system:kube-controller-manager clientAuth
[ -e service-account.key ] || openssl genrsa -out service-account.key 2048 2>/dev/null
cd /
if [ ! -e $etc/encryption.yaml ]; then
	cat >$etc/encryption.yaml <<U
apiVersion: apiserver.config.k8s.io/v1
kind: EncryptionConfiguration
resources:
- resources: [secrets]
  providers:
  - secretbox: {keys: [{name: one, secret: $(head -c 32 /dev/urandom | base64)}]}
  - identity: {}
U
fi
kubeconfig() { # file, certificate
	cat >"$etc/$1.kubeconfig" <<U
apiVersion: v1
kind: Config
clusters: [{name: a4s, cluster: {server: "https://$ADDRESS:$PORT", certificate-authority-data: $(base64 -w0 $pki/ca.crt)}}]
users: [{name: $1, user: {client-certificate-data: $(base64 -w0 "$pki/$1.crt"), client-key-data: $(base64 -w0 "$pki/$1.key")}}]
contexts: [{name: a4s, context: {cluster: a4s, user: $1}}]
current-context: a4s
U
}
for name in admin a4s-kube controller-manager; do kubeconfig $name; done
[ -e $etc/operator ] || /opt/a4s/bin/a4s keygen --out $etc/operator
chown -R root:a4s-kube $etc
chmod 640 $pki/*.key $etc/operator $etc/encryption.yaml $etc/*.kubeconfig
chmod 600 $pki/ca.key $pki/admin.key $etc/admin.kubeconfig
new_operator=no
cmp -s $etc/operator.pub /etc/a4s-server/operators/kube.pub || new_operator=yes
install -m 644 -o a4s -g a4s $etc/operator.pub /etc/a4s-server/operators/kube.pub

unit() { cat >"/etc/systemd/system/$1"; }
# What all of them have in common.
confined="User=a4s-kube
Group=a4s-kube
Slice=a4s-kube.slice
CapabilityBoundingSet=
NoNewPrivileges=true
ProtectSystem=strict
ProtectHome=true
PrivateTmp=true
PrivateDevices=true
ProtectKernelTunables=true
ProtectKernelModules=true
ProtectControlGroups=true
RestrictNamespaces=true
RestrictSUIDSGID=true
LockPersonality=true
SystemCallArchitectures=native
OOMScoreAdjust=400
Restart=always
RestartSec=5s"
unit a4s-kube.slice <<U
[Unit]
Description=The Kubernetes API in front of a4s
[Slice]
MemoryMax=$MEMORY_MAX
CPUWeight=40
U
unit a4s-kine.service <<U
[Unit]
Description=Store of the Kubernetes API in front of a4s
[Service]
Type=exec
$confined
RuntimeDirectory=a4s-kine
RuntimeDirectoryMode=0700
StateDirectory=a4s-kube
StateDirectoryMode=0700
ExecStart=/opt/a4s/bin/kine --listen-address unix:///run/a4s-kine/kine.sock --metrics-bind-address 0 \\
    --endpoint "sqlite:///var/lib/a4s-kube/objects.db?_journal=WAL&cache=shared&_busy_timeout=30000&_txlock=immediate"
[Install]
WantedBy=multi-user.target
U
unit a4s-kube-apiserver.service <<U
[Unit]
Description=Kubernetes API in front of a4s
After=network-online.target a4s-kine.service
Wants=network-online.target
Requires=a4s-kine.service
[Service]
Type=notify
$confined
ExecStart=/opt/a4s/bin/kube-apiserver --etcd-servers=unix:///run/a4s-kine/kine.sock \\
    --bind-address=$ADDRESS --advertise-address=$ADDRESS --secure-port=$PORT --endpoint-reconciler-type=none \\
    --tls-cert-file=$pki/apiserver.crt --tls-private-key-file=$pki/apiserver.key --client-ca-file=$pki/ca.crt \\
    --kubelet-certificate-authority=$pki/ca.crt --kubelet-client-certificate=$pki/apiserver-client.crt --kubelet-client-key=$pki/apiserver-client.key \\
    --kubelet-preferred-address-types=InternalIP \\
    --service-account-issuer=https://kubernetes.default.svc.cluster.local --service-account-key-file=$pki/service-account.key \\
    --service-account-signing-key-file=$pki/service-account.key --service-cluster-ip-range=$SERVICE_RANGE \\
    --authorization-mode=RBAC --anonymous-auth=false --profiling=false --encryption-provider-config=$etc/encryption.yaml \\
    --enable-aggregator-routing=true --disable-admission-plugins=ServiceAccount,StorageObjectInUseProtection
[Install]
WantedBy=multi-user.target
U
unit a4s-kube-controller-manager.service <<U
[Unit]
Description=Cleans up behind deleted objects of the Kubernetes API in front of a4s, and finds the pods of Services
After=a4s-kube-apiserver.service
Requires=a4s-kube-apiserver.service
[Service]
Type=exec
$confined
ExecStart=/opt/a4s/bin/kube-controller-manager --kubeconfig=$etc/controller-manager.kubeconfig --leader-elect=false --secure-port=0 \\
    --root-ca-file=$pki/ca.crt \\
    --controllers=namespace-controller,garbage-collector-controller,serviceaccount-controller,ttl-after-finished-controller,endpointslice-controller,root-ca-certificate-publisher-controller
[Install]
WantedBy=multi-user.target
U
unit a4s-kube.service <<U
[Unit]
Description=Makes goals of a4s from the objects of its Kubernetes API
After=a4s-server.service a4s-kube-apiserver.service
Requires=a4s-kube-apiserver.service
[Service]
Type=exec
$confined
StateDirectory=a4s-kube
StateDirectoryMode=0700
ExecStart=/opt/a4s/bin/a4s-kube --kubeconfig $etc/a4s-kube.kubeconfig --server http://$api --key-id kube --operator-key $etc/operator \\
    --node $node --network $subnet --seal-to $seal_to --logs /var/log/a4s/allocations \\
    --api-for-containers $bridge:6443 --listen 127.0.0.1:10250 --tls-cert $pki/logs.crt --tls-key $pki/logs.key --client-ca $pki/ca.crt --log-format json
[Install]
WantedBy=multi-user.target
U
echo 6443 >/etc/a4s/host-ports
systemctl daemon-reload
[ $new_operator = no ] || systemctl restart a4s-server
systemctl enable a4s-kine a4s-kube-apiserver a4s-kube-controller-manager a4s-kube 2>/dev/null
systemctl restart a4s-kine a4s-kube-apiserver
kubectl="/opt/a4s/bin/kubectl --kubeconfig $etc/admin.kubeconfig"
# The one controller that has rights of its own needs them: what it cleans up can be of any kind.
$kubectl create clusterrolebinding a4s-controller-manager --clusterrole=cluster-admin --user=system:kube-controller-manager >/dev/null 2>&1 || true
systemctl restart a4s-kube-controller-manager a4s-kube
sleep 3
systemctl is-active a4s-kine a4s-kube-apiserver a4s-kube-controller-manager a4s-kube
echo "The Kubernetes API is ready: export KUBECONFIG=$etc/admin.kubeconfig"
