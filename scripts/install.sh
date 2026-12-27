#!/bin/bash
# Installs a4s on this host: server, node, containerd and Caddy.
#
#   curl -fsSL https://github.com/arcbjorn/a4s/releases/latest/download/install.sh | sudo bash
#
#   install.sh [--version v0.4.0]    gets a release, checks its signature and installs it
#   install.sh DIRECTORY             installs the parts in a directory, from `a4s update fetch`
#
# Settings are variables, such as `sudo ENVIRONMENT=production bash install.sh`:
#
#   ENVIRONMENT   test, or production, which refuses goals that leave their network policy,
#                 user or node open, and ends none because its file is gone from git
#   CPU_MILLIS    what all workloads may use together, in thousandths of a processor and in
#   MEMORY_MB     megabytes; half a processor and 768 MB less than the host has if not said
#   GPUS          which GPUs containers may get: auto, which is all that the files in /etc/cdi and
#                 /var/run/cdi describe, none, or names as `a4s gpus` lists them, with spaces
#                 between; NAME,16000 says how many megabytes one has that nobody could measure
#   METRICS       where a scraper may read the metrics of the server, such as 100.64.0.7:7481,
#   NODE_METRICS  and those of the node; nowhere if not said
#   NODE_ID       the name of this node, that of the host if not said
#   RECOVERY_KEY  the public half of an age key that is kept elsewhere; with it the whole
#                 controller is packed for that key every day, see docs/recovery.md
#   GATEWAY_PORTS the ports that Caddy will serve on, which have to be free; "80 443" if not
#                 said. Another one is for routes with that port, where something else has 443
#   SUBNET, SERVICE_SUBNET, DNS, MEMORY_MAX    see below
#
# They are kept in /etc/a4s/install.env. Running this again replaces programs and units, and
# keeps settings, keys and data.
#
# It can stand next to something else that runs containers, such as K3s: a4s has its own
# containerd with its own socket and state, its own CNI plugins and its own networks. No
# package is installed. The host's firewall is opened for the containers of a4s, to each
# other, to names and to the internet, and for nothing else. The bridge plugin adds an
# outbound NAT rule per container and turns on IPv4 forwarding. uninstall.sh takes
# everything but the forwarding away again.
set -euo pipefail

die() { echo "install: $*" >&2; exit 1; }
say() { echo "install: $*"; }

releases=https://github.com/arcbjorn/a4s/releases
version="" parts=""
while [ $# -gt 0 ]; do
	case $1 in
	--version) version=${2:-}; [ -n "$version" ] || die "--version needs one, such as v0.4.0"; shift 2 ;;
	-h | --help)
		[ -f "$0" ] || die "it says so at the top of https://github.com/arcbjorn/a4s/blob/master/scripts/install.sh"
		sed -n '2,/^set /{/^#/s/^# \{0,1\}//p}' "$0"; exit 0 ;;
	-*) die "unknown option $1" ;;
	*) [ -d "$1" ] || die "$1 is no directory with parts"; parts=$(cd "$1" && pwd); shift ;;
	esac
done

[ "$(uname -s)" = Linux ] || die "a4s runs on Linux. Elsewhere you can try the simulator, see the README"
[ "$(id -u)" = 0 ] || die "run it as root, for example with sudo"
[ -d /run/systemd/system ] || die "this host is not run by systemd, which starts a4s"
[ -e /sys/fs/cgroup/cgroup.controllers ] || die "this host has no cgroup v2, which holds containers to their limits"
missing=""
for tool in curl nft iptables ip ss; do command -v $tool >/dev/null || missing="$missing $tool"; done
[ -z "$missing" ] || die "not installed:$missing. On Debian and Ubuntu: apt install curl nftables iptables iproute2"

# What was said the last time goes on until somebody says something else.
kept="NODE_ID ENVIRONMENT CPU_MILLIS MEMORY_MB SUBNET SERVICE_SUBNET DNS MEMORY_MAX METRICS NODE_METRICS GATEWAY_PORTS RECOVERY_KEY GPUS"
if [ -e /etc/a4s/install.env ]; then
	while IFS='=' read -r name value; do
		case " $kept " in *" $name "*) [ -n "${!name+said}" ] || printf -v "$name" %s "$value" ;; esac
	done </etc/a4s/install.env
elif [ -e /etc/a4s/node.json ]; then
	# From before there was such a file. What the units and the inventory say is right.
	[ -n "${ENVIRONMENT:-}" ] || ! grep -q -- '--environment production' /etc/systemd/system/a4s-server.service || ENVIRONMENT=production
	inventory_stays=yes
fi

# An allocation network and one for services that no route on the host covers.
SUBNET=${SUBNET:-172.30.42.0/24}
SERVICE_SUBNET=${SERVICE_SUBNET:-172.30.43.0/24}
# Where containers ask for each other's names: the host's address in their network.
DNS=${DNS:-${SUBNET%.*}.1:53}
# What a4s itself may use, without the workloads. They have limits of their own.
MEMORY_MAX=${MEMORY_MAX:-400M}
atleast() { [ "$1" -gt "$2" ] && echo "$1" || echo "$2"; }
CPU_MILLIS=${CPU_MILLIS:-$(atleast $(($(nproc) * 1000 - 500)) 500)}
MEMORY_MB=${MEMORY_MB:-$(atleast $(($(awk '/^MemTotal/{print $2}' /proc/meminfo) / 1024 - 768)) 128)}
NODE_ID=${NODE_ID:-$(hostname -s | tr '[:upper:]_' '[:lower:]-')}
METRICS=${METRICS:-}
NODE_METRICS=${NODE_METRICS:-}
GATEWAY_PORTS=${GATEWAY_PORTS:-80 443}
case $GATEWAY_PORTS in *[!0-9\ ]*) die "GATEWAY_PORTS are numbers with a space between them, and not $GATEWAY_PORTS" ;; esac
GPUS=${GPUS:-auto}
RECOVERY_KEY=${RECOVERY_KEY:-}
case $RECOVERY_KEY in "" | age1*) ;; *) die "RECOVERY_KEY is the public half of an age key, which begins with age1" ;; esac
ENVIRONMENT=${ENVIRONMENT:-test}
case $ENVIRONMENT in test | production) ;; *) die "ENVIRONMENT is test or production, not $ENVIRONMENT" ;; esac
case $NODE_ID in *[!a-z0-9-]* | -* | *- | "") die "NODE_ID has small letters, digits and dashes, and not $NODE_ID" ;; esac

# The first program comes with a checksum from the same place. It has the keys of a4s in it
# and checks the signature of everything else, itself included.
if [ -z "$parts" ]; then
	case $(uname -m) in
	x86_64) arch=amd64 ;;
	aarch64) arch=arm64 ;;
	*) die "there is no release for $(uname -m)" ;;
	esac
	if [ -z "$version" ]; then
		version=$(curl -fsSLI -o /dev/null -w '%{url_effective}' "$releases/latest") || die "cannot reach $releases"
		version=${version##*/}
	fi
	[[ $version =~ ^v[0-9]+\.[0-9]+\.[0-9]+(-rc\.[0-9]+)?$ ]] || die "$version is not a version"
	work=$(mktemp -d)
	trap 'rm -rf "$work"' EXIT
	name=a4s-${version#v}-linux-$arch
	say "getting a4s $version"
	curl -fsSL --retry 3 -o "$work/a4s" "$releases/download/$version/$name" || die "there is no $name in $version"
	curl -fsSL --retry 3 -o "$work/sums" "$releases/download/$version/SHA256SUMS"
	(cd "$work" && awk -v name="$name" '$2 == name {print $1 "  a4s"}' sums >sum && [ -s sum ] && sha256sum --quiet -c sum) ||
		die "$name is not what its checksum says"
	chmod 755 "$work/a4s"
	"$work/a4s" update fetch --into "$work/parts" "$version" || die "the parts of $version could not be checked"
	parts=$work/parts
fi
needed="a4s caddy runc containerd.tar.gz cni.tar.gz"
[ ! -d "$parts/bin" ] || needed="bin/a4s bin/caddy bin/runc bin/containerd bin/containerd-shim-runc-v2 bin/ctr cni/bridge cni/host-local cni/loopback"
for part in $needed; do
	[ -s "$parts/$part" ] || die "$parts/$part is missing"
done

# Stop before anything is written if this host already uses what a4s would.
if [ ! -e /etc/a4s/node.json ]; then
	for path in /opt/a4s /etc/a4s /etc/a4s-server /var/lib/a4s /var/lib/a4s-server; do
		[ ! -e $path ] || die "$path exists and is not from this script"
	done
	for port in $GATEWAY_PORTS 2019 7443 7480; do
		user=$(ss -Hltnp "sport = :$port")
		[ -z "$user" ] || die "port $port is in use by $(sed -n 's/.*users:(("\([^"]*\)",pid=\([0-9]*\).*/\1 (process \2)/p' <<<"$user" | head -1).$(case " $GATEWAY_PORTS " in *" $port "*) echo " To serve on another one: GATEWAY_PORTS=8443" ;; esac)"
	done
	# uninstall.sh goes by this name, so nobody else may have it.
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
if [ -d "$parts/bin" ]; then
	for part in "$parts"/bin/* "$parts"/cni/*; do
		to=/opt/a4s/${part#"$parts"/}
		install -m 755 "$part" "$to.new" && mv "$to.new" "$to"
	done
else
binaries="a4s caddy runc"
[ ! -s "$parts/sops" ] || binaries="$binaries sops"
for part in $binaries; do install -m 755 "$parts/$part" /opt/a4s/bin/$part.new; done
for part in $binaries; do mv /opt/a4s/bin/$part.new /opt/a4s/bin/$part; done
tar -C /opt/a4s --no-same-owner --unlink-first -xzf "$parts/containerd.tar.gz" \
	bin/containerd bin/containerd-shim-runc-v2 bin/ctr
tar -C /opt/a4s/cni --no-same-owner --unlink-first -xzf "$parts/cni.tar.gz" ./bridge ./host-local ./loopback
fi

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
	say "no key in /etc/a4s-server/image-signers, so images need no signature"
fi

# What single workloads may have beyond the rest is in files that somebody puts there.
policy="" ceiling=""
[ -e /etc/a4s-server/workload-policy.json ] && policy=" --workload-policy /etc/a4s-server/workload-policy.json"
[ -e /etc/a4s/container-ceiling.json ] && ceiling=" --container-ceiling /etc/a4s/container-ceiling.json"

# The files of the vendors say which GPUs there are. The server counts them, and the node hands
# out no others.
inventory_gpus=$(/opt/a4s/bin/a4s gpus --json --only "$GPUS") || die "GPUS=\"$GPUS\" is not possible here"
gpus=$(grep -o '"device":"[^"]*"' <<<"$inventory_gpus" | cut -d'"' -f4 | paste -sd, -) || true
[ -z "$gpus" ] || [ -z "${inventory_stays:-}" ] ||
	say "/etc/a4s-server/inventory.json stays as it is, so add this to its node: \"gpus\": $inventory_gpus"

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
    --update-status /var/lib/a4s-update/status.json \\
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
# Files about GPUs that are written at every boot come first. Without a GPU there is no such unit.
After=network-online.target a4s-containerd.service nvidia-cdi-refresh.service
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
    --open-host-firewall$ceiling${gpus:+ --gpus $gpus}${NODE_METRICS:+ --metrics $NODE_METRICS} \\
    --gateway-admin 127.0.0.1:2019 --gateway-upstreams /run/a4s-gateway \\
    --gateway-access-log-file /var/log/a4s/gateway/access.log --seccomp --log-format json
StateDirectory=a4s
StateDirectoryMode=0700
LogsDirectory=a4s/allocations
NoNewPrivileges=true
RestrictRealtime=true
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

# Updates of all of this, see docs/upgrading.md. The server only writes down which release
# is wanted. Without that, this looks once a day whether there is a later one, and nothing
# more. It is not in a4s.slice: it has to outlive what it replaces.
unit a4s-update.service <<U
[Unit]
Description=Bring a4s to the release that is wanted
After=network-online.target a4s-server.service a4s-node.service
Wants=network-online.target
[Service]
Type=oneshot
ExecStart=/opt/a4s/bin/a4s update run --wanted /var/lib/a4s-server/wanted-release.json
TimeoutStartSec=45min
TimeoutStopSec=5min
Nice=5
StateDirectory=a4s-update
StateDirectoryMode=0755
ReadWritePaths=/opt/a4s /var/lib/a4s-server /var/lib/a4s
ProtectSystem=strict
ProtectHome=true
PrivateTmp=true
PrivateDevices=true
NoNewPrivileges=true
CapabilityBoundingSet=CAP_DAC_OVERRIDE CAP_CHOWN CAP_FOWNER CAP_SETUID CAP_SETGID
RestrictAddressFamilies=AF_INET AF_INET6 AF_UNIX
RestrictNamespaces=true
RestrictRealtime=true
LockPersonality=true
ProtectKernelTunables=true
ProtectKernelModules=true
ProtectControlGroups=true
ProtectClock=true
ProtectHostname=true
SystemCallArchitectures=native
U

unit a4s-update.path <<U
[Unit]
Description=Update a4s as soon as another release is wanted
[Path]
PathChanged=/var/lib/a4s-server/wanted-release.json
[Install]
WantedBy=multi-user.target
U

unit a4s-update.timer <<U
[Unit]
Description=Update a4s when its window opens, and finish what was interrupted
[Timer]
OnBootSec=2min
OnUnitInactiveSec=15min
[Install]
WantedBy=timers.target
U

[ -n "${inventory_stays:-}" ] || cat >/etc/a4s-server/inventory.json <<U
{"world": {"revision": 0, "nodes": {"$NODE_ID": {"id": "$NODE_ID", "labels": {"host": "$NODE_ID"},
  "capacity": {"cpu_millis": $CPU_MILLIS, "memory_mb": $MEMORY_MB},
  "gpus": $inventory_gpus, "healthy": true}}}}
U
echo "{\"node\": \"$NODE_ID\", \"subnet\": \"$SUBNET\"}" >/etc/a4s/node.json
chown -R a4s:a4s /etc/a4s-server
chmod 700 /etc/a4s-server
chmod 600 /etc/a4s/ops /etc/a4s/node-identity

systemctl daemon-reload
systemctl enable a4s-containerd a4s-caddy a4s-server a4s-node 2>/dev/null
systemctl restart a4s-containerd a4s-caddy a4s-server
systemctl restart a4s-node
systemctl enable --now a4s-update.path a4s-update.timer 2>/dev/null

# What a lost controller is rebuilt from. It is written once, and then belongs to whoever adds
# a machine to send it to.
if [ -n "$RECOVERY_KEY" ]; then
	[ -e /etc/a4s/recovery.json ] || cat >/etc/a4s/recovery.json <<U
{
  "event_log": "/var/lib/a4s-server/events.log",
  "anchor": "/var/lib/a4s-server/anchor.jsonl",
  "include": [
    "/etc/a4s", "/etc/a4s-server",
    "/etc/systemd/system/a4s.slice", "/etc/systemd/system/a4s-containerd.service", "/etc/systemd/system/a4s-caddy.service",
    "/etc/systemd/system/a4s-server.service", "/etc/systemd/system/a4s-node.service",
    "/etc/systemd/system/a4s-update.service", "/etc/systemd/system/a4s-update.path", "/etc/systemd/system/a4s-update.timer",
    "/etc/systemd/system/a4s-recovery.service", "/etc/systemd/system/a4s-recovery.timer",
    "/var/lib/a4s-server/secret-files", "/var/lib/a4s-server/releases.json",
    "/var/lib/a4s/secrets", "/var/lib/a4s/age-key.txt", "/var/lib/a4s/node-ledger.jsonl", "/var/lib/a4s/desired-state.jsonl",
    "/var/lib/a4s/volume-state.jsonl", "/var/lib/a4s/init-journal.jsonl", "/var/lib/a4s/controller.json", "/var/lib/a4s/routes.json",
    "/var/lib/a4s/network-policy.json", "/var/lib/a4s/service-zone.json", "/var/lib/a4s/service-addresses.json",
    "/var/lib/a4s-caddy/caddy"
  ],
  "controller_state": "/var/lib/a4s/controller.json",
  "binaries": ["/opt/a4s/bin/a4s"],
  "recipients": ["$RECOVERY_KEY"],
  "signing_key": "/etc/a4s-server/control-1",
  "key_id": "control-1",
  "directory": "/var/lib/a4s-recovery/archives",
  "status": "/var/lib/a4s-recovery/status.json",
  "keep": 14,
  "send": []
}
U
	unit a4s-recovery.service <<U
[Unit]
Description=Encrypted copy of the a4s controller
After=network-online.target
Wants=network-online.target
[Service]
Type=oneshot
# It goes to every machine under "send" in that file, and stays here if there is none.
ExecStart=/opt/a4s/bin/a4s recovery create --config /etc/a4s/recovery.json --send
TimeoutStartSec=15min
Nice=10
IOSchedulingClass=idle
StateDirectory=a4s-recovery
StateDirectoryMode=0711
ProtectSystem=strict
ProtectHome=true
PrivateTmp=true
PrivateDevices=true
# Reading the event log of a running server takes its lock files.
ReadWritePaths=/var/lib/a4s-server
NoNewPrivileges=true
CapabilityBoundingSet=CAP_DAC_OVERRIDE CAP_CHOWN CAP_FOWNER
RestrictAddressFamilies=AF_INET AF_INET6 AF_UNIX
RestrictNamespaces=true
RestrictRealtime=true
LockPersonality=true
ProtectKernelTunables=true
ProtectKernelModules=true
ProtectControlGroups=true
ProtectClock=true
ProtectHostname=true
SystemCallArchitectures=native
U
	unit a4s-recovery.timer <<U
[Unit]
Description=Pack the a4s controller every day
[Timer]
OnCalendar=daily
RandomizedDelaySec=1h
Persistent=true
[Install]
WantedBy=timers.target
U
	systemctl daemon-reload
	systemctl enable --now a4s-recovery.timer 2>/dev/null
fi

: >/etc/a4s/install.env
for name in $kept; do echo "$name=${!name}" >>/etc/a4s/install.env; done
# So that commands of an operator on this host need no address and no key.
[ -e /etc/a4s/client.json ] ||
	echo '{"server": "http://127.0.0.1:7480", "key_id": "ops", "operator_key": "/etc/a4s/ops"}' >/etc/a4s/client.json
if [ ! -e /usr/local/bin/a4s ] || [ -L /usr/local/bin/a4s ]; then
	install -d /usr/local/bin && ln -sfn /opt/a4s/bin/a4s /usr/local/bin/a4s
fi

# It is there when the server answers and the node is connected to it.
for _ in $(seq 30); do
	case "$(/opt/a4s/bin/a4s status --json 2>/dev/null)" in *'"connected":'[1-9]*) ready=yes; break ;; esac
	sleep 1
done
if [ -z "${ready:-}" ]; then
	systemctl --no-pager --lines=0 status a4s-containerd a4s-caddy a4s-server a4s-node | grep -E '^.? ?a4s|Active:' >&2 || true
	journalctl -u a4s-server -u a4s-node -u a4s-containerd -u a4s-caddy --since -2min --no-pager -o cat | tail -15 >&2
	die "a4s was installed, and does not run as it should. The lines above are the last of its logs"
fi
say "$(/opt/a4s/bin/a4s version --short) runs on node $NODE_ID, for $ENVIRONMENT, with $CPU_MILLIS thousandths of a processor and $MEMORY_MB MB for workloads${gpus:+, and with GPU $gpus}"
cat <<U

Try it:

  a4s new hello --image ghcr.io/stefanprodan/podinfo:6.17.0 --port 9898 --host hello.localhost > hello.json
  sudo a4s submit hello.json --wait
  curl -k https://hello.localhost

How it goes on: https://github.com/arcbjorn/a4s/blob/master/docs/getting-started.md
U
