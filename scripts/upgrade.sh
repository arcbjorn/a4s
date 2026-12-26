#!/bin/bash
# Replaces the a4s of this host with another build, and goes back by itself if that does
# not come through.
#
#   upgrade.sh <a4s binary> [sha256]       replace it
#   upgrade.sh --check <a4s binary>        only try whether the new build reads the history
#   upgrade.sh --release v0.3.0            download a release, compare its checksum, replace it
#
# For a host that was set up with install-beside.sh: server and node are systemd units and
# share one binary. Containers and the gateway go on running meanwhile.
#
# What it does: a trial with a copy of the event log, a copy of everything an older build
# needs to come back, the server, then the node, and then a wait until the node is
# connected and every goal that was met is met again. An older build does not read a
# history that a newer one has upgraded, so going back restores the history too. What was
# submitted or decided in between is lost with it, which is why it does not wait for long.
#
# Changed or new options belong into the units first. Read docs/upgrading.md for those.
set -euo pipefail

SERVER=${SERVER_UNIT:-a4s-server}
NODE=${NODE_UNIT:-a4s-node}
# How long the new build has to get everything back to how it was.
PATIENCE=${PATIENCE:-90}
KEEP=${KEEP:-5}
REPOSITORY=${REPOSITORY:-https://github.com/arcbjorn/a4s}

die() { echo "upgrade: $*" >&2; exit 1; }
say() { echo "upgrade: $*"; }
[ "$(id -u)" = 0 ] || die "run it as root"

work=$(mktemp -d /var/tmp/a4s-upgrade.XXXXXX)
trap 'rm -rf "$work"' EXIT
check=no
case "${1:-}" in
--check) check=yes; shift ;;
--release)
	version=${2:-}; [[ "$version" =~ ^v[0-9]+\.[0-9]+\.[0-9]+$ ]] || die "a release is called like v0.3.0"
	case $(uname -m) in x86_64) arch=amd64 ;; aarch64) arch=arm64 ;; *) die "there is no release for $(uname -m)" ;; esac
	name=a4s-${version#v}-linux-$arch
	for file in "$name" SHA256SUMS; do
		curl -fsSL --proto '=https' -o "$work/$file" "$REPOSITORY/releases/download/$version/$file" || die "cannot download $file of $version"
	done
	(cd "$work" && grep " $name\$" SHA256SUMS | sha256sum -c --quiet) || die "the checksum of $name is wrong"
	set -- "$work/$name"
	;;
esac
[ -s "${1:-}" ] || die "name the binary, see the top of this script"
if [ -n "${2:-}" ]; then echo "$2  $1" | sha256sum -c --quiet || die "the checksum is wrong"; fi
install -m 755 "$1" "$work/a4s"
new=$("$work/a4s" version | head -1) || die "that is no a4s for this machine"

# What runs is taken from the running server, so this script needs no settings of its own.
pid=$(systemctl show "$SERVER" -p MainPID --value)
[ "${pid:-0}" != 0 ] || die "$SERVER does not run"
mapfile -d '' -t line < "/proc/$pid/cmdline"
option() { # the value of an option of the server
	local i
	for ((i = 0; i < ${#line[@]}; i++)); do
		case ${line[i]} in "--$1") echo "${line[i + 1]:-}"; return ;; "--$1="*) echo "${line[i]#*=}"; return ;; esac
	done
}
binary=${line[0]} log=$(option event-log) anchor=$(option anchor) inventory=$(option file) metrics=$(option metrics)
user=$(systemctl show "$SERVER" -p User --value); user=${user:-root}
[ -x "$binary" ] && [ -s "$log" ] || die "cannot tell from $SERVER where its binary and event log are"
[ "$(readlink -f "$binary")" = "$binary" ] || die "$binary is a link"
old=$("$binary" version | head -1)
if cmp -s "$work/a4s" "$binary"; then say "$old runs already"; exit 0; fi

# The trial. The options that decide whether goals are valid are those of the unit file,
# which may have changed since the server was started.
unit=$(systemctl cat "$SERVER" | sed ':a;/\\$/{N;s/\\\n/ /;ba}' | sed -n 's/^ExecStart=//p' | tail -1)
words=($unit); trial=(--event-log "$work/try/events.log" --status)
for ((i = 0; i < ${#words[@]}; i++)); do
	case ${words[i]} in --file | --environment | --workload-policy) trial+=("${words[i]}" "${words[i + 1]}") ;; esac
done
install -d -m 755 "$work"; chmod 755 "$work"; install -d -m 700 "$work/try"
"$binary" backup --event-log "$log" --out "$work/try/events.log" >/dev/null || die "cannot copy the event log"
chown -R "$user": "$work/try"
runuser -u "$user" -- "$work/a4s" server "${trial[@]}" || die "the new build does not accept the history or the options; nothing was changed"
if [ $check = yes ]; then say "$new reads the history that $old wrote. Nothing was changed"; exit 0; fi

# Goals that are not met, as far as this server can be asked.
unmet() { if [ -n "$metrics" ]; then curl -fsS -m 5 "http://$metrics/metrics" | sed -n 's/^a4s_goal_met{goal="\([^"]*\)"} 0$/\1/p' | sort; fi; }
before=$(unmet || true)
state=$(systemctl cat "$NODE" 2>/dev/null | grep -oE -- '--controller-state[ =][^ ]+' | tail -1 | sed 's/.*[ =]//' || true)
state=${state:-/var/lib/a4s/controller.json}
store=$(dirname "$log")/upgrades; way_back=$store/$(date -u +%Y%m%dT%H%M%SZ)
install -d -m 700 "$store" "$way_back"

put_back() {
	say "GOING BACK to $old"
	systemctl stop "$SERVER" "$NODE" || true
	rm -f "$log" "$log"-wal "$log"-shm
	cp -p "$way_back"/log/* "$(dirname "$log")/"
	[ ! -e "$way_back/anchor" ] || cp -p "$way_back/anchor" "$anchor"
	# The node has met a later controller by now and would refuse the one that comes back.
	if [ -e "$way_back/controller" ]; then cp -p "$way_back/controller" "$state"; else rm -f "$state"; fi
	install -m 755 "$way_back/a4s" "$binary.next" && mv "$binary.next" "$binary"
	systemctl start "$SERVER" "$NODE"
}

say "$old is replaced by $new"
systemctl stop "$SERVER"
install -d -m 700 "$way_back/log"
cp -p "$log" "$way_back/log/"; for part in "$log"-wal "$log"-shm; do [ ! -e "$part" ] || cp -p "$part" "$way_back/log/"; done
[ -z "$anchor" ] || [ ! -e "$anchor" ] || cp -p "$anchor" "$way_back/anchor"
[ ! -e "$state" ] || cp -p "$state" "$way_back/controller"
cp -p "$binary" "$way_back/a4s"
install -m 755 "$work/a4s" "$binary.next" && mv "$binary.next" "$binary"
since=$(date +%s)
trap 'put_back; rm -rf "$work"' ERR
systemctl daemon-reload
systemctl start "$SERVER"
systemctl restart "$NODE"

came_through() {
	systemctl is-active -q "$SERVER" "$NODE" || return 1
	# Read to the end: grep -q stops at the first match, journalctl then fails on the closed
	# pipe, and with pipefail that looks as if no node had connected.
	journalctl -u "$SERVER" --since "@$since" -o cat | grep 'node connected' >/dev/null || return 1
	local after; after=$(unmet) || return 1
	[ -z "$(comm -13 <(echo "$before") <(echo "$after"))" ]
}
done=no
for ((i = 0; i < PATIENCE; i++)); do
	sleep 1
	# Goals are still counted as they were in the first moments.
	if ((i >= 15)) && came_through; then done=yes; break; fi
done
trap 'rm -rf "$work"' ERR
if [ $done != yes ]; then
	journalctl -u "$SERVER" -u "$NODE" --since "@$since" -o cat | grep -E 'ERROR|WARN|level=(error|warn)|^a4s:' | tail -15 >&2 || true
	say "not met, and met before: $(comm -13 <(echo "$before") <(unmet || true) | tr '\n' ' ')" >&2
	put_back
	exit 1
fi
say "$new runs, and everything is as it was, after $i seconds. The way back is $way_back"
ls -1d "$store"/*/ | head -n -"$KEEP" | while read -r past; do rm -rf "$past"; done
