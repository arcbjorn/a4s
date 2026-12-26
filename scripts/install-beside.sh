#!/bin/bash
# Installs a4s on one host next to something else that runs containers there,
# such as K3s. Server, node, containerd and Caddy all run on this host.
#
#   install-beside.sh <directory with the parts>
#
# The parts: a4s, caddy, runc, containerd.tar.gz and cni.tar.gz, already verified.
# With a sops binary among them, 3.12 or later, goals can use secret files.
#
# Nothing here is shared with the neighbour. a4s has its own containerd with its
# own socket and state, its own CNI plugins and its own networks. No package is
# installed. The host's firewall is opened for the containers of a4s, to each other,
# to names and to the internet, and for nothing else. The bridge plugin adds an
# outbound NAT rule per container and turns on IPv4 forwarding, as K3s does too.
# remove-beside.sh takes everything but the forwarding away again.
#
# Running it again replaces the binaries and units and keeps keys and state.
set -euo pipefail

# An allocation network and one for services that no route on the host covers.
SUBNET=${SUBNET:-172.30.42.0/24}
SERVICE_SUBNET=${SERVICE_SUBNET:-172.30.43.0/24}
# Where containers ask for each other's names: the host's address in their network.
DNS=${SUBNET%.*}.1:53
# What a4s itself may use, without the workloads. They have limits of their own.
MEMORY_MAX=${MEMORY_MAX:-400M}
# What its workloads may use together, which is what the server plans with.
CPU_MILLIS=${CPU_MILLIS:-500}
MEMORY_MB=${MEMORY_MB:-128}
NODE_ID=${NODE_ID:-$(hostname -s)}
# Where a scraper may read the metrics, such as 100.64.0.7:7481. Without it, nowhere.
METRICS=${METRICS:-}
# The same for what the copies on this node use, such as 100.64.0.7:7482.
NODE_METRICS=${NODE_METRICS:-}
# What this is for: test, or production, which refuses goals that leave their network
# policy, user or node open and ends none because its file is gone from the repository.
ENVIRONMENT=${ENVIRONMENT:-test}

die() { echo "install-beside: $*" >&2; exit 1; }
[ "$(id -u)" = 0 ] || die "run it as root"
[ -d "${1:-}" ] || die "name the directory with the parts"
parts=$(cd "$1" && pwd)
for part in a4s caddy runc containerd.tar.gz cni.tar.gz; do
	[ -s "$parts/$part" ] || die "$parts/$part is missing"
done
case $ENVIRONMENT in test | production) ;; *) die "ENVIRONMENT is test or production, not $ENVIRONMENT" ;; esac
for tool in nft iptables ip; do command -v $tool >/dev/null || die "$tool is not installed"; done

# Stop before anything is written if this host already uses what a4s would.
if [ ! -e /etc/a4s/node.json ]; then
	for path in /opt/a4s /etc/a4s /etc/a4s-server /var/lib/a4s /var/lib/a4s-server; do
		[ ! -e $path ] || die "$path exists and is not from this script"
	done
	for port in 80 443 2019 7443 7480; do
		[ -z "$(ss -Hltn "sport = :$port")" ] || die "port $port is in use"
	done
	# remove-beside.sh goes by this name, so nobody else may have it.
	if ip link show a4s0 >/dev/null 2>&1 || [ -n "$(iptables -t nat -S | grep 'name: \\"a4s0\\"')" ]; then
		die "this host already has a network named a4s0"
	fi
	for net in $SUBNET $SERVICE_SUBNET; do
		address=${net%.*}.1
		case "$(ip -4 route get "$address" 2>/dev/null)" in
		*" via "* | "") ;;
		*) die "$net is already a network of this host" ;;
		esac
	done
fi

install -d -m 755 /opt/a4s/bin /opt/a4s/cni /etc/a4s /etc/a4s-server/nodes /etc/a4s-server/operators
binaries="a4s caddy runc"
[ ! -s "$parts/sops" ] || binaries="$binaries sops"
for part in $binaries; do install -m 755 "$parts/$part" /opt/a4s/bin/$part.new; done
for part in $binaries; do mv /opt/a4s/bin/$part.new /opt/a4s/bin/$part; done
tar -C /opt/a4s --no-same-owner --unlink-first -xzf "$parts/containerd.tar.gz" \
	bin/containerd bin/containerd-shim-runc-v2 bin/ctr
tar -C /opt/a4s/cni --no-same-owner --unlink-first -xzf "$parts/cni.tar.gz" ./bridge ./host-local ./loopback

id a4s >/dev/null 2>&1 || useradd --system --no-create-home --home /var/lib/a4s-server --shell /usr/sbin/nologin a4s
id a4s-caddy >/dev/null 2>&1 || useradd --system --no-create-home --home /var/lib/a4s-caddy --shell /usr/sbin/nologin a4s-caddy

a4s=/opt/a4s/bin/a4s
if [ ! -e /etc/a4s/node.json ]; then
	$a4s keys init --keyset /etc/a4s/keyset.json --key-id control-1 --out /etc/a4s-server/control-1
	$a4s keygen --out /etc/a4s/node-identity
	$a4s keygen --out /etc/a4s/ops
	install -m 644 /etc/a4s/node-identity.pub "/etc/a4s-server/nodes/$NODE_ID.pub"
	install -m 644 /etc/a4s/ops.pub /etc/a4s-server/operators/ops.pub
fi

cat >/etc/a4s/containerd.toml <<U
version = 3
root = "/var/lib/a4s-containerd"
state = "/run/a4s-containerd"
# Two defaults of containerd that lie outside of what belongs to a4s.
imports = ["/etc/a4s/containerd.d/*.toml"]
disabled_plugins = ["io.containerd.cri.v1.images", "io.containerd.cri.v1.runtime", "io.containerd.grpc.v1.cri"]
[grpc]
  address = "/run/a4s-containerd/containerd.sock"
[plugins."io.containerd.internal.v1.opt"]
  path = "/opt/a4s/containerd"
U
echo '{"admin":{"listen":"127.0.0.1:2019"}}' >/etc/a4s/caddy.json

unit() { cat >"/etc/systemd/system/$1"; }

# Images are only checked against the keys that are here.
signed=--require-signed-images=false
if [ -n "$(ls /etc/a4s-server/image-signers/*.pub 2>/dev/null)" ]; then
	signed="--image-signers /etc/a4s-server/image-signers --require-signed-images=true"
elif [ "$ENVIRONMENT" = production ]; then
	echo "install-beside: no key in /etc/a4s-server/image-signers, so images need no signature" >&2
fi

# What single workloads may have beyond the rest is in files that somebody puts there.
policy="" ceiling=""
[ -e /etc/a4s-server/workload-policy.json ] && policy=" --workload-policy /etc/a4s-server/workload-policy.json"
[ -e /etc/a4s/container-ceiling.json ] && ceiling=" --container-ceiling /etc/a4s/container-ceiling.json"

# The kernel takes a4s first when memory runs out, and not the neighbour.
unit a4s.slice <<U
[Unit]
Description=a4s, without its workloads
[Slice]
MemoryMax=$MEMORY_MAX
CPUWeight=50
U

unit a4s-containerd.service <<U
[Unit]
Description=containerd of a4s
After=network.target
[Service]
Type=notify
Slice=a4s.slice
Environment=PATH=/opt/a4s/bin:/usr/sbin:/usr/bin:/sbin:/bin
ExecStart=/opt/a4s/bin/containerd --config /etc/a4s/containerd.toml
Delegate=yes
KillMode=process
OOMScoreAdjust=300
LimitNOFILE=1048576
Restart=always
RestartSec=5s
[Install]
WantedBy=multi-user.target
U

unit a4s-caddy.service <<U
[Unit]
Description=Caddy, the gateway of a4s
After=network-online.target
Wants=network-online.target
[Service]
Type=notify
Slice=a4s.slice
User=a4s-caddy
Group=a4s-caddy
Environment=XDG_DATA_HOME=/var/lib/a4s-caddy XDG_CONFIG_HOME=/var/lib/a4s-caddy
ExecStart=/opt/a4s/bin/caddy run --config /etc/a4s/caddy.json
StateDirectory=a4s-caddy
StateDirectoryMode=0700
LogsDirectory=a4s/gateway
LogsDirectoryMode=0750
AmbientCapabilities=CAP_NET_BIND_SERVICE
CapabilityBoundingSet=CAP_NET_BIND_SERVICE
NoNewPrivileges=true
ProtectSystem=strict
ProtectHome=true
PrivateTmp=true
PrivateDevices=true
OOMScoreAdjust=300
Restart=always
RestartSec=5s
[Install]
WantedBy=multi-user.target
U

unit a4s-server.service <<U
[Unit]
Description=a4s control plane server
After=network-online.target
Wants=network-online.target
[Service]
Type=exec
Slice=a4s.slice
ExecStart=/opt/a4s/bin/a4s server \\
    --file /etc/a4s-server/inventory.json \\
    --event-log /var/lib/a4s-server/events.log --anchor /var/lib/a4s-server/anchor.jsonl \\
    --signing-key /etc/a4s-server/control-1 --key-id control-1 \\
    --listen 127.0.0.1:7443 --node-keys /etc/a4s-server/nodes \\
    --api 127.0.0.1:7480 --operator-keys /etc/a4s-server/operators${METRICS:+ --metrics $METRICS} \\
    --environment $ENVIRONMENT $signed$policy \\
    --release-manifest /var/lib/a4s-server/releases.json --recovery-status /var/lib/a4s-recovery/status.json \\
    --require-encryption --require-attestation --log-format json
User=a4s
Group=a4s
StateDirectory=a4s-server
StateDirectoryMode=0700
CapabilityBoundingSet=
NoNewPrivileges=true
ProtectSystem=strict
ProtectHome=true
PrivateTmp=true
PrivateDevices=true
OOMScoreAdjust=300
Restart=on-failure
RestartSec=5s
TimeoutStopSec=30
[Install]
WantedBy=multi-user.target
U

# As in init/systemd/a4s-node.service, and for the same reason without a mount
# namespace of its own.
unit a4s-node.service <<U
[Unit]
Description=a4s node agent
After=network-online.target a4s-containerd.service
Wants=network-online.target
Requires=a4s-containerd.service
[Service]
Type=exec
Slice=a4s.slice
Environment=PATH=/opt/a4s/bin:/usr/sbin:/usr/bin:/sbin:/bin
ExecStart=/opt/a4s/bin/a4s node --node-id $NODE_ID \\
    --server 127.0.0.1:7443 --identity-key /etc/a4s/node-identity --keyset /etc/a4s/keyset.json \\
    --containerd /run/a4s-containerd/containerd.sock --namespace a4s \\
    --ledger /var/lib/a4s/node-ledger.jsonl --desired-state /var/lib/a4s/desired-state.jsonl \\
    --log-dir /var/log/a4s/allocations --cni-bin /opt/a4s/cni --cni-conf /etc/a4s/cni \\
    --subnet $SUBNET --service-subnet $SERVICE_SUBNET --dns $DNS \\
    --controller-state /var/lib/a4s/controller.json --init-journal /var/lib/a4s/init-journal.jsonl \\
    --open-host-firewall$ceiling${NODE_METRICS:+ --metrics $NODE_METRICS} \\
    --gateway-admin 127.0.0.1:2019 --gateway-upstreams /run/a4s-gateway \\
    --gateway-access-log-file /var/log/a4s/gateway/access.log --seccomp --log-format json
StateDirectory=a4s
StateDirectoryMode=0700
LogsDirectory=a4s/allocations
NoNewPrivileges=true
RestrictRealtime=true
RestrictSUIDSGID=true
LockPersonality=true
ProtectClock=true
ProtectHostname=true
SystemCallArchitectures=native
CapabilityBoundingSet=CAP_NET_ADMIN CAP_NET_RAW CAP_NET_BIND_SERVICE CAP_SYS_ADMIN CAP_CHOWN CAP_DAC_OVERRIDE CAP_FOWNER CAP_SETUID CAP_SETGID CAP_MKNOD CAP_AUDIT_WRITE
OOMScoreAdjust=300
Restart=on-failure
RestartSec=5s
TimeoutStopSec=30
[Install]
WantedBy=multi-user.target
U

cat >/etc/a4s-server/inventory.json <<U
{"world": {"revision": 0, "nodes": {"$NODE_ID": {"id": "$NODE_ID", "labels": {"host": "$NODE_ID"},
  "capacity": {"cpu_millis": $CPU_MILLIS, "memory_mb": $MEMORY_MB}, "healthy": true}}}}
U
echo "{\"node\": \"$NODE_ID\", \"subnet\": \"$SUBNET\"}" >/etc/a4s/node.json
chown -R a4s:a4s /etc/a4s-server
chmod 700 /etc/a4s-server
chmod 600 /etc/a4s/ops /etc/a4s/node-identity

systemctl daemon-reload
systemctl enable a4s-containerd a4s-caddy a4s-server a4s-node 2>/dev/null
systemctl restart a4s-containerd a4s-caddy a4s-server
systemctl restart a4s-node
sleep 3
systemctl is-active a4s-containerd a4s-caddy a4s-server a4s-node
