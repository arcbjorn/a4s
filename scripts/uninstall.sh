#!/bin/bash
# Takes away everything install.sh put on a host, with the workloads, their
# volumes and the certificates. Nothing of a neighbour is touched: each path, unit,
# interface and rule below belongs to a4s by name.
#
#   uninstall.sh --yes
#
# The archives of a4s recovery in /var/lib/a4s-recovery stay.
set -uo pipefail
[ "$(id -u)" = 0 ] || { echo "run it as root" >&2; exit 1; }
[ "${1:-}" = --yes ] || { echo "this deletes a4s and its data on $(hostname); say --yes" >&2; exit 1; }
[ -e /etc/a4s/node.json ] || { echo "nothing here is from install.sh" >&2; exit 1; }

# The node first, or it would bring its workloads back.
systemctl disable --now a4s-update.path a4s-update.timer a4s-recovery.timer a4s-node a4s-server a4s-caddy 2>/dev/null

ctr="/opt/a4s/bin/ctr --address /run/a4s-containerd/containerd.sock --namespace a4s"
for task in $($ctr tasks ls -q 2>/dev/null); do $ctr tasks kill -s KILL "$task" 2>/dev/null; done
sleep 2
for task in $($ctr tasks ls -q 2>/dev/null); do $ctr tasks rm -f "$task" >/dev/null 2>&1; done
for container in $($ctr containers ls -q 2>/dev/null); do $ctr containers rm "$container" >/dev/null 2>&1; done
systemctl disable --now a4s-containerd 2>/dev/null
pkill -KILL -f '^/opt/a4s/bin/containerd-shim-runc-v2 '
systemctl stop a4s.slice 2>/dev/null

# Deepest first. Nothing may be deleted through a mount that is still there.
awk '{print $2}' /proc/self/mounts | grep -E '^/(var/)?run/a4s(-containerd)?/|^/var/lib/a4s(-containerd)?/' | sort -r |
	while read -r mount; do umount "$mount" || umount -l "$mount"; done
if grep -qE ' /(var/)?run/a4s(-containerd)?/| /var/lib/a4s(-containerd)?/' /proc/self/mounts; then
	echo "something is still mounted, so nothing was deleted" >&2
	exit 1
fi

ip link delete a4s0 2>/dev/null
# The bridge plugin's outbound rules carry the name of the network.
iptables -t nat -S | grep 'name: \\"a4s0\\"' | grep '^-A POSTROUTING' | sed 's/^-A/-D/' |
	while read -r rule; do eval "iptables -t nat $rule"; done
for chain in $(iptables -t nat -S | grep 'name: \\"a4s0\\"' | awk '/^-A CNI-/{print $2}' | sort -u); do
	iptables -t nat -F "$chain" && iptables -t nat -X "$chain"
done
# The way through the host's firewall, from --open-host-firewall.
for chain in FORWARD INPUT; do
	iptables -S "A4S-$chain" >/dev/null 2>&1 || continue
	while iptables -D "$chain" -j "A4S-$chain" 2>/dev/null; do :; done
	iptables -F "A4S-$chain" && iptables -X "A4S-$chain"
done

rm -f /etc/systemd/system/a4s-{node,server,caddy,containerd,update,recovery}.service /etc/systemd/system/a4s-{update.path,update.timer,recovery.timer} /etc/systemd/system/a4s.slice
[ "$(readlink /usr/local/bin/a4s)" != /opt/a4s/bin/a4s ] || rm /usr/local/bin/a4s
systemctl daemon-reload
systemctl reset-failed 'a4s*' 2>/dev/null
rm -rf --one-file-system /opt/a4s /etc/a4s /etc/a4s-server /var/lib/a4s /var/lib/a4s-server \
	/var/lib/a4s-containerd /var/lib/a4s-caddy /var/lib/a4s-update /var/log/a4s /run/a4s /run/a4s-gateway /run/a4s-containerd /var/lib/cni/networks/a4s0
rmdir /sys/fs/cgroup/a4s 2>/dev/null
userdel a4s 2>/dev/null
userdel a4s-caddy 2>/dev/null
echo "a4s is gone from $(hostname)"
