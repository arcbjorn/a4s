#!/bin/bash
# Does on a new machine what the documents say, and looks whether it is true:
#
#   sudo scripts/test-install.sh PARTS install    docs/getting-started.md, command by command
#   sudo scripts/test-install.sh PARTS agent      docs/local-ai.md, with a real model
#   sudo scripts/test-install.sh PARTS recover    docs/recovery.md: the machine is lost and rebuilt
#
# It installs a4s and takes it away again, so it is for a machine that can be lost. CI has
# one. The parts are those of this source: `go run ./scripts/release parts` and a build.
set -uo pipefail
[ "$(id -u)" = 0 ] || { echo "run it as root" >&2; exit 1; }
[ ! -e /etc/a4s ] || { echo "there is an a4s here already, and this would take it away" >&2; exit 1; }
cd "$(dirname "${BASH_SOURCE[0]}")/.." || exit 1
source=$PWD parts=$(cd "${1:?name the directory with the parts}" && pwd) which=${2:?say install, agent or recover}
work=$(mktemp -d)

# On GitHub these lines are shown at the top of the run, where everybody can read them.
fail() {
	echo "FAIL  $1"
	{ echo "$2"; journalctl -u 'a4s*' --no-pager -o cat | tail -25; } | tail -c 3000 |
		sed ':a;N;$!ba;s/%/%25/g;s/\r//g;s/\n/%0A/g' | sed "s/^/::error title=$1::/"
	exit 1
}
check() { # what, command...
	local what=$1 out; shift
	if out=$("$@" 2>&1); then echo "ok    $what"; else fail "$what" "$* says: $out"; fi
}
has() { local text=$1; shift; "$@" 2>&1 | tee "$work/said" | grep -F -- "$text" >/dev/null || { cat "$work/said"; return 1; }; }

page() { # file: its commands, one block after the other
	local file=$1 number=0 block=""
	while IFS= read -r line; do
		case $line in
		'```bash') block=yes; : >"$work/block" ;;
		'```')
			[ -n "$block" ] || continue
			block="" number=$((number + 1))
			# The release of this source is not out yet, so its parts and scripts are from here.
			sed -i -E "s#curl -fsSL \S*/install.sh \| sudo bash#bash $source/scripts/install.sh $parts#
				s#curl -fsSL \S*/uninstall.sh \| sudo bash -s --#bash $source/scripts/uninstall.sh#
				s#hello\.localhost#&$port#g" "$work/block"
			grep -q '^git clone' "$work/block" && continue
			head -1 "$work/block" | cut -c1-100
			# The one who reads the page has a shell that goes on, and stops when something fails.
			(cd "$work" && bash -euo pipefail "$work/block") >"$work/out" 2>&1 || fail "$file, block $number" "$(cat "$work/block"; echo ---; cat "$work/out")"
			sed 's/^/      /' "$work/out" | tail -12
			after "$number"
			;;
		*) [ -z "$block" ] || printf '%s\n' "$line" >>"$work/block" ;;
		esac
	done <"$file"
	echo "ok    $number blocks of $file"
}

# Some machines of GitHub have a program of their own on 443. It stays, and a4s serves on
# another port, as docs/install.md says for such a host.
port=""
if [ -n "$(ss -Hltn 'sport = :443')" ]; then
	export GATEWAY_PORTS=8443
	port=:8443
	echo "::notice title=port 443::it is taken by $(ss -Hltnp 'sport = :443' | awk '{print $4, $6}'), so this uses 8443"
fi

case $which in
install)
	after() {
		case $(head -1 "$work/block") in
		'curl -k'*) check "the app answers" grep -q podinfo "$work/out" ;;
		'sed -i'*) check "two copies serve" grep -qE '^hello +met +2/2' "$work/out" ;;
		'sudo a4s remove'*)
			for _ in $(seq 30); do case "$(a4s status)" in *"
hello "*) sleep 1 ;; *) break ;; esac; done
			check "the app is gone" has "There are no goals yet" a4s status
			;;
		*install.sh*"$parts") check "running it again changes nothing" bash "$source/scripts/install.sh" "$parts" ;;
		esac
	}
	page docs/getting-started.md
	check "nothing is left" test ! -e /etc/a4s -a ! -e /opt/a4s -a ! -e /var/lib/a4s -a ! -e /usr/local/bin/a4s
	check "no interface is left" bash -c '! ip link show a4s0 2>/dev/null'
	check "no rule is left" bash -c '! { iptables -S; iptables -t nat -S; nft list ruleset; } 2>/dev/null | grep -i a4s'
	;;
agent)
	# The process of the model, which has to be the same one after its network was closed.
	process() { /opt/a4s/bin/ctr --address /run/a4s-containerd/containerd.sock -n a4s tasks ls | awk '$1 == "model-0" {print $2}'; }
	before=""
	after() {
		case $(head -1 "$work/block") in
		'a4s new model'*--internet*)
			check "the model answers under its name" grep -q '^model is met: model.a4s.internal:8080' "$work/out"
			before=$(process)
			check "it is there" test -n "$before"
			;;
		'a4s new model'*)
			check "the model goes on running" test "$(process)" = "$before"
			check "and has no way out" bash -c '! grep -q to_cidr "$1"' _ "$work/model.json"
			;;
		'a4s new agent'*)
			if grep -q chat/completions "$work/block"; then
				check "the agent has an answer of the model" grep -qE '"role": ?"assistant"' "$work/out"
			else
				check "it cannot look up a name" grep -q 'Could not resolve host: example.com' "$work/out"
				check "it cannot connect" grep -qE '^curl: \((7|28)\).* 1\.1\.1\.1' "$work/out"
				# Who is locked in is told from who is not by the policy alone.
				a4s new free --once --image docker.io/curlimages/curl:8.24.0 --internet \
					-- --silent --show-error --max-time 20 --output /dev/null https://example.com >"$work/free.json"
				check "one with --internet can do both" a4s submit "$work/free.json" --wait
				check "a stranger cannot call the model" bash -c '
					a4s new stranger --once --image docker.io/curlimages/curl:8.24.0 --to model:8080 \
						-- --silent --max-time 5 http://model.a4s.internal:8080/health >"$1/stranger.json"
					! a4s submit "$1/stranger.json" --wait' _ "$work"
			fi
			;;
		esac
	}
	page docs/local-ai.md
	check "nothing is left" test ! -e /etc/a4s -a ! -e /opt/a4s -a ! -e /var/lib/a4s
	;;
recover)
	command -v age-keygen >/dev/null || fail "age" "age is not installed"
	age-keygen -o "$work/offline.key" 2>/dev/null
	RECOVERY_KEY=$(age-keygen -y "$work/offline.key") bash scripts/install.sh "$parts" >"$work/out" 2>&1 || fail "install" "$(cat "$work/out")"
	a4s new hello --image ghcr.io/stefanprodan/podinfo:6.17.0 --port 9898 --host "hello.localhost$port" >"$work/hello.json"
	check "an app runs" a4s submit "$work/hello.json" --wait
	check "an approval is given" a4s approve --goal hello --scope public-route --lifetime 24h
	check "the controller is packed" systemctl start a4s-recovery.service
	events=$(a4s events --limit 1 | awk '{print $1}')

	# Somebody else has the archives and the offline key. The machine is gone.
	mkdir "$work/store" && cp /var/lib/a4s-recovery/archives/* "$work/store/" && cp /etc/a4s-server/control-1.pub "$work/store/"
	bash scripts/uninstall.sh --yes >/dev/null 2>&1 && rm -rf /var/lib/a4s-recovery
	check "the machine is blank" test ! -e /etc/a4s -a ! -e /var/lib/a4s-server

	# A new machine, as docs/recovery.md says.
	bash scripts/install.sh "$parts" >"$work/out" 2>&1 || fail "install again" "$(cat "$work/out")"
	archive=$(find "$work/store" -name 'a4s-*.age' | sort | tail -1)
	opened=(--from "$archive" --identity "$work/offline.key" --public-key "$work/store/control-1.pub" --binaries "$work/store")
	check "the archive is intact" a4s recovery verify "${opened[@]}"
	systemctl stop a4s-node a4s-server a4s-caddy a4s-containerd
	check "it is put back" a4s recovery restore "${opened[@]}" --replace --reason "the machine was lost"
	systemctl daemon-reload && systemctl start a4s-containerd a4s-caddy a4s-server a4s-node
	# Nobody submits anything. The image is not on this machine, and history says that the app runs.
	begin=$SECONDS
	for _ in $(seq 100); do case "$(curl -sk -m 5 "https://hello.localhost$port")" in *podinfo*) break ;; esac; sleep 2; done
	check "the app is back by itself after $((SECONDS - begin)) s" has podinfo curl -sk "https://hello.localhost$port"
	check "and a4s says so" has "met: " a4s submit "$work/hello.json" --wait
	check "history goes on where it was" test "$(a4s events --limit 1 | awk '{print $1}')" -gt "$events"
	check "the approval is still there" has approval a4s events --goal hello --kind approval.granted
	bash scripts/uninstall.sh --yes
	;;
*) echo "say install, agent or recover" >&2; exit 1 ;;
esac
