#!/bin/bash
# Removes a4s from this host, including all workloads, volumes and certificates.
#
#   uninstall.sh --yes
#
# Only files, units, interfaces and firewall rules that belong to a4s are removed. Archives in
# /var/lib/a4s-recovery are kept.
set -uo pipefail
[ "$(id -u)" = 0 ] || { echo "root is required" >&2; exit 1; }
[ "${1:-}" = --yes ] || { echo "this deletes a4s and all its data on $(hostname). Confirm with --yes" >&2; exit 1; }
[ -e /etc/a4s/node.json ] || { echo "a4s is not installed on this host" >&2; exit 1; }

# The node first, or it would bring its workloads back.
systemctl disable --now a4s-update.path a4s-update.timer a4s-recovery.timer a4s-node a4s-server a4s-caddy 2>/dev/null

ctr="/opt/a4s/bin/ctr --address /run/a4s-containerd/containerd.sock --namespace a4s"
for task in $($ctr tasks ls -q 2>/dev/null); do $ctr tasks kill -s KILL "$task" 2>/dev/null; done
for _ in $(seq 20); do [ -n "$($ctr tasks ls 2>/dev/null | grep RUNNING)" ] || break; sleep 0.1; done
for task in $($ctr tasks ls -q 2>/dev/null); do $ctr tasks rm -f "$task" >/dev/null 2>&1; done
for container in $($ctr containers ls -q 2>/dev/null); do $ctr containers rm "$container" >/dev/null 2>&1; done
systemctl disable --now a4s-containerd 2>/dev/null
pkill -KILL -f '^/opt/a4s/bin/containerd-shim-runc-v2 '
systemctl stop a4s.slice 2>/dev/null

# Deepest first. Nothing may be deleted through a mount that is still there.
awk '{print $2}' /proc/self/mounts | grep -E '^/(var/)?run/a4s(-containerd)?/|^/var/lib/a4s(-containerd)?/' | sort -r |
	while read -r mount; do umount "$mount" || umount -l "$mount"; done
if grep -qE ' /(var/)?run/a4s(-containerd)?/| /var/lib/a4s(-containerd)?/' /proc/self/mounts; then
	echo "nothing was deleted: a file system is still mounted" >&2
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
echo "a4s was removed from $(hostname)"
