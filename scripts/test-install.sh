#!/bin/bash
# Does on a new machine what the documents say, and looks whether it is true:
#
#   sudo scripts/test-install.sh PARTS install    docs/getting-started.md, command by command
#   sudo scripts/test-install.sh PARTS agent      docs/local-ai.md, with a real model
#   sudo scripts/test-install.sh PARTS cloud      docs/cloud-ai.md, with a key that the provider rejects
#   sudo scripts/test-install.sh PARTS gpu        who gets which GPU, with devices that stand in for some
#   sudo scripts/test-install.sh PARTS recover    docs/recovery.md: the machine is lost and rebuilt
#
# It installs a4s and takes it away again, so it is for a machine that can be lost. CI has
# one. The parts are those of this source: `go run ./scripts/release parts` and a build.
set -uo pipefail
[ "$(id -u)" = 0 ] || { echo "run it as root" >&2; exit 1; }
[ ! -e /etc/a4s ] || { echo "there is an a4s here already, and this would take it away" >&2; exit 1; }
cd "$(dirname "${BASH_SOURCE[0]}")/.." || exit 1
source=$PWD parts=$(cd "${1:?name the directory with the parts}" && pwd) which=${2:?say install, agent, cloud, gpu, replicas or recover}
work=$(mktemp -d)

# On GitHub these lines are shown at the top of the run, where everybody can read them.
fail() {
	echo "FAIL  $1"
	{ journalctl -u 'a4s*' --no-pager -o cat | grep -v 'operator request' | tail -15 | tail -c 1500; echo; echo "$2" | tail -c 1500; } |
		sed ':a;N;$!ba;s/%/%25/g;s/\r//g;s/\n/%0A/g' | sed "s/^/::error title=$1::/"
	exit 1
}
check() { # what, command...
	local what=$1 out; shift
	if out=$("$@" 2>&1); then echo "ok    $what"; else fail "$what" "$* says: $out"; fi
}
fails() { local text=$1; shift; ! "$@" >"$work/said" 2>&1 && grep -F -- "$text" "$work/said" >/dev/null || { cat "$work/said"; return 1; }; }
has() { local text=$1; shift; "$@" 2>&1 | tee "$work/said" | grep -F -- "$text" >/dev/null || { cat "$work/said"; return 1; }; }

soon() { # seconds, command...: repeats it until it succeeds
	local end=$((SECONDS + $1)); shift
	until "$@"; do [ $SECONDS -lt $end ] || return 1; sleep 0.2; done
}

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
				s#hello\.localhost#&$port#g
				s#^(sudo a4s secret .*--set)#echo sk-ant-not-a-key | \1#" "$work/block"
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
			check "the app is gone" soon 30 has "No goals." a4s status
			;;
		*install.sh*"$parts")
			check "running it again changes nothing" bash "$source/scripts/install.sh" "$parts"
			# An update is judged by these, so without them a host could not update itself.
			check "the control plane serves its metrics" has 'a4s_build_info{version=' curl -fsS http://127.0.0.1:7481/metrics
			check "and the node agent as well" has 'a4s_node_build_info{version=' curl -fsS http://127.0.0.1:7482/metrics
			;;
		esac
	}
	page docs/getting-started.md
	check "nothing is left" test ! -e /etc/a4s -a ! -e /opt/a4s -a ! -e /var/lib/a4s -a ! -e /usr/local/bin/a4s
	check "no interface is left" bash -c '! ip link show a4s0 2>/dev/null'
	check "no rule is left" bash -c '! { iptables -S; iptables -t nat -S; nft list ruleset; } 2>/dev/null | grep -i a4s'
	;;
agent)
	# The process of the model, which has to be the same one after its network was closed.
	process() { /opt/a4s/bin/ctr --address /run/a4s-containerd/containerd.sock -n a4s tasks ls | awk '$1 ~ /^model-0(\.|$)/ {print $2}'; }
	before=""
	after() {
		case $(cat "$work/block") in
		'a4s new model'*--offline*)
			check "the model goes on running" test "$(process)" = "$before"
			check "and has no way out" bash -c '! grep -q to_cidr "$1"' _ "$work/model.json"
			;;
		'a4s new model'*)
			check "the model answers under its name" grep -q '^model is met: model.a4s.internal:8080' "$work/out"
			before=$(process)
			check "it is there" test -n "$before"
			;;
		'a4s new agent'*)
			if grep -q 'tokens-per-day 10 ' "$work/block"; then
				check "a budget ends its use of the model" grep -q 'the model budget of this workload is used up: 10 tokens per day' "$work/out"
			elif grep -q chat/completions "$work/block"; then
				check "the agent has an answer of the model" grep -qE '"role": ?"assistant"' "$work/out"
				check "its tokens are counted" grep -qE '^[0-9-]+ +agent +model/qwen3 +1 +[1-9]' "$work/out"
				check "as the model reports them" bash -c '! grep -q "\"estimated\"" /var/lib/a4s/model-usage.json'
				check "a metric says so as well" has 'a4s_model_requests_today{workload="agent",model="model/qwen3"} 1' soon 20 \
					bash -c 'curl -fsS http://127.0.0.1:7482/metrics | grep a4s_model_requests_today'
			else
				check "it cannot look up a name" grep -q 'Could not resolve host: example.com' "$work/out"
				check "it cannot connect" grep -qE '^curl: \((7|28)\).* 1\.1\.1\.1' "$work/out"
				# Who is locked in is told from who is not by the policy alone.
				a4s new free --once --image docker.io/curlimages/curl:8.24.0 \
					-- --silent --show-error --max-time 20 --output /dev/null https://example.com >"$work/free.json"
				check "one that is not offline can do both" a4s submit "$work/free.json" --wait
				# Nor past the DNS server of the node, at the one that the host asks.
				upstream=$(awk '/^nameserver/ && $2 !~ /^127\./ {print $2; exit}' /run/systemd/resolve/resolv.conf /etc/resolv.conf)
				# A job does not run again when only its policy changes, so each lookup is one of its own.
				lookup() { # name, flags...
					local name=$1; shift
					a4s new "$name" --once --image docker.io/library/busybox:1.37 --user 10001:10001 "$@" \
						-- nslookup -type=a example.com "$upstream" >"$work/$name.json" 2>"$work/said"
				}
				lookup open && lookup closed --offline || fail "lookups" "a4s new says: $(cat "$work/said")"
				check "with the internet it reaches the DNS server of the host" a4s submit "$work/open.json" --wait
				check "and without it does not" fails 'closed failed: allocation "closed-0" exited' a4s submit "$work/closed.json" --wait
				a4s new stranger --once --image docker.io/curlimages/curl:8.24.0 --to model:8080 \
					-- --silent --max-time 3 http://model.a4s.internal:8080/health >"$work/stranger.json"
				check "a stranger cannot call the model" fails 'stranger failed: allocation "stranger-0" exited' a4s submit "$work/stranger.json" --wait
				# Neither can one ask the gateway of the node for it, whose own goal says that it may.
				a4s new around --once --image docker.io/curlimages/curl:8.24.0 --model 'model/*' \
					-- --silent --max-time 5 http://models.node.a4s.internal:7470/model/v1/chat/completions --data '{"model": "qwen3"}' >"$work/around.json"
				check "another agent asks the model gateway" a4s submit "$work/around.json" --wait
				check "and the policy of the model counts" has 'network policy of model does not let around connect' a4s logs around
			fi
			;;
		esac
	}
	page docs/local-ai.md
	check "nothing is left" test ! -e /etc/a4s -a ! -e /opt/a4s -a ! -e /var/lib/a4s
	;;
cloud)
	after() {
		case $(cat "$work/block") in
		*'a4s secret keys.enc.yaml'*)
			check "the key is encrypted" bash -c 'grep -q "ANTHROPIC_API_KEY: ENC" "$1" && ! grep -q sk-ant "$1"' _ "$work/keys.enc.yaml"
			;;
		*v1/messages*)
			# The provider was asked with the key, and says that it is none.
			check "the provider answers" grep -q '"authentication_error"' "$work/out"
			check "the agent never has the key" bash -c '! grep -rq sk-ant "$1" /var/log/a4s /var/lib/a4s' _ "$work/agent.json"
			;;
		*'--to api.github.com'*)
			check "it reaches the host that it may" grep -q 'api.github.com: [2-5]' "$work/out"
			check "and no other one" grep -q 'example.com: 000' "$work/out"
			# By address as well, and with the name server of somebody else.
			a4s new sneak --once --image docker.io/curlimages/curl:8.24.0 --to api.github.com \
				-- --silent --show-error --max-time 3 https://1.1.1.1 >"$work/sneak.json"
			check "nor an address" fails 'sneak failed: allocation "sneak-0" exited' a4s submit "$work/sneak.json" --wait
			# What it looked up stays open when the node agent starts again, and the rules stay the same.
			a4s new steady --image docker.io/curlimages/curl:8.24.0 --to api.github.com -- sh -c \
				'at=$(nslookup api.github.com | sed -n "s/^Address: *\([0-9.]*\)$/\1/p" | tail -1); while sleep 1; do
				curl -s -o /dev/null -m 3 --resolve "api.github.com:443:$at" https://api.github.com/zen && echo yes || echo no; done' >"$work/steady.json"
			check "a service with a host" a4s submit "$work/steady.json" --wait
			check "gets there" soon 20 has yes a4s logs steady --lines 1
			systemctl restart a4s-node && sleep 4
			check "and does so after a restart of the node agent" has yes a4s logs steady --lines 1
			;;
		esac
	}
	page docs/cloud-ai.md
	check "nothing is left" test ! -e /etc/a4s -a ! -e /opt/a4s -a ! -e /var/lib/a4s
	;;
gpu)
	# No machine here has a GPU. Two devices of the kernel that a container cannot open stand in,
	# with a file about them like that of a vendor. Everything but the computing is real.
	mknod -m 600 /dev/a4s-gpu0 c 10 229 && mknod -m 600 /dev/a4s-gpu1 c 10 237 || fail "devices" "mknod"
	mkdir -p /etc/cdi
	driver() { # version
		cat >/etc/cdi/a4s-test.json <<U
{"cdiVersion": "0.6.0", "kind": "example.com/gpu", "containerEdits": {"env": ["DRIVER=$1"]}, "devices": [
  {"name": "0", "containerEdits": {"deviceNodes": [{"path": "/dev/gpu0", "hostPath": "/dev/a4s-gpu0"}]}},
  {"name": "1", "containerEdits": {"deviceNodes": [{"path": "/dev/gpu1", "hostPath": "/dev/a4s-gpu1"}]}},
  {"name": "all", "containerEdits": {"deviceNodes": [{"path": "/dev/gpu0", "hostPath": "/dev/a4s-gpu0"}, {"path": "/dev/gpu1", "hostPath": "/dev/a4s-gpu1"}]}}]}
U
	}
	driver 550
	GPUS="example.com/gpu=0,8000 example.com/gpu=1,24000" bash scripts/install.sh "$parts" >"$work/out" 2>&1 || fail "install" "$(cat "$work/out")"
	check "the host has both" has "example.com/gpu=1" a4s gpus
	# An app that says which GPUs it can open, as a user that is not root. It stops when it is asked
	# to, which busybox as the first process does not: a4s would wait 30 seconds before it kills it.
	app() { # name, flags...
		local name=$1; shift
		a4s new "$name" --image docker.io/library/busybox:1.37 --port 8080 --user 10001:10001 "$@" -- sh -c \
			'echo "driver $DRIVER"; for each in /dev/gpu*; do (: <$each) && echo "$each opens"; done; trap "exit 0" TERM; httpd -f -p 8080 -h /tmp & wait' >"$work/$name.json" 2>"$work/said"
	}
	opens() { [ "$(a4s logs "$1" --lines 50 | grep -o 'gpu[01] opens' | sort -u | tr '\n' ' ')" = "$2" ]; }
	app none && app small --gpus 1 && app large --gpus 1 --gpu-memory 20000 && app late --gpus 1 || fail "goals" "a4s new says: $(cat "$work/said")"
	for name in none small large; do check "$name runs" a4s submit "$work/$name.json" --wait; done
	check "who asks for none sees none" opens none ""
	check "the smallest that will do" opens small "gpu0 opens "
	check "the one with enough memory" opens large "gpu1 opens "
	check "a third one is accepted" a4s submit "$work/late.json"
	check "waits, and is told for whom" soon 30 has "small-0 has example.com/gpu=0 alone" a4s diagnose late
	a4s remove small >/dev/null
	check "it starts once that has gone" a4s submit "$work/late.json" --wait
	check "with the GPU that is free" opens late "gpu0 opens "

	a4s remove large >/dev/null
	for name in first second; do
		app "$name" --gpu-shared --gpu-memory 10000
		check "$name shares" a4s submit "$work/$name.json" --wait
		check "$name has the large one" opens "$name" "gpu1 opens "
	done
	app third --gpu-shared --gpu-memory 10000
	check "a third is accepted" a4s submit "$work/third.json"
	check "and waits, because the GPU is full" soon 30 has "example.com/gpu=1 has 4000 of 24000 MB left" a4s diagnose third

	# The driver is updated, and the app starts again some time later.
	driver 560
	/opt/a4s/bin/ctr --address /run/a4s-containerd/containerd.sock -n a4s tasks kill -s KILL late-0
	check "a container is made anew for another driver" soon 60 has "driver 560" a4s logs late
	check "and still has its GPU" opens late "gpu0 opens "
	bash scripts/uninstall.sh --yes
	rm -f /etc/cdi/a4s-test.json /dev/a4s-gpu0 /dev/a4s-gpu1
	;;
replicas)
	bash scripts/install.sh "$parts" >"$work/out" 2>&1 || fail "install" "$(cat "$work/out")"
	# A stand-in for a database: it serves what is in its volume, which says who it is and how often it
	# was started there.
	db() { # flags...
		a4s new db --image docker.io/library/busybox:1.37 --port 8080 --user 10001:10001 --from ask --volume db-data:/data "$@" -- sh -c \
			'n=$(($(cat /data/starts 2>/dev/null || echo 0) + 1)); echo $n >/data/starts; echo "$(hostname) start $n" >/data/index.html
			trap "exit 0" TERM; httpd -f -p 8080 -h /data & wait' >"$work/db.json" 2>"$work/said" || fail "goal db" "a4s new says: $(cat "$work/said")"
	}
	ask() { # name
		a4s new ask --once --image docker.io/library/busybox:1.37 --user 10001:10001 --offline --to db:8080 --env "AT=$SECONDS$RANDOM" \
			-- wget -T 5 -qO- "http://$1.a4s.internal:8080/" >"$work/ask.json" && a4s submit "$work/ask.json" --wait && a4s logs ask --lines 1
	}
	db
	check "one replica runs" a4s submit "$work/db.json" --wait
	check "under its name" has "db-0 start 1" ask db
	db --replicas 3
	check "it gets two more" a4s submit "$work/db.json" --wait
	check "all three serve" has "3/3" a4s status
	check "the first one was not touched and has its data" has "db-0 start 1" ask db-0.db
	check "the second one is reached by its own name" has "db-1 start 1" ask db-1.db
	check "and the third one" has "db-2 start 1" ask db-2.db
	check "there is no fourth" fails "failed" ask db-3.db
	check "each has a volume" bash -c '[ "$(find /var/lib/a4s -type d -name "db-data*" | sed "s,.*/,," | sort -u | tr "\n" " ")" = "db-data db-data-1 db-data-2 " ]'
	db --replicas 3 --env VERSION=2
	check "a new version needs an approval" fails "destroy-stateful" a4s submit "$work/db.json" --wait --timeout 20s
	check "and gets it" a4s approve --goal db --scope destroy-stateful --lifetime 10m
	check "then it arrives everywhere" a4s submit "$work/db.json" --wait
	for number in 0 1 2; do check "replica $number has its data from before" has "db-$number start 2" ask "db-$number.db"; done

	# A real one. Replica 0 is the primary, and the others copy it and follow it.
	a4s new pg --image docker.io/library/postgres:18-alpine --user 70:70 --memory 256 --port 5432 --replicas 3 --volume pg-data:/var/lib/postgresql \
		--from pg --from sql --to pg:5432 --offline --env PGDATA=/var/lib/postgresql/data -- sh -c '
			if [ "$(hostname)" != pg-0 ]; then
				[ -s "$PGDATA/PG_VERSION" ] || until pg_basebackup -h pg-0.pg.a4s.internal -U postgres -D "$PGDATA" -R; do rm -rf "$PGDATA"; sleep 1; done
				exec postgres
			fi
			[ -s "$PGDATA/PG_VERSION" ] || { initdb -U postgres -A trust >/dev/null && echo "host all all all trust
			host replication all all trust" >>"$PGDATA/pg_hba.conf"; }
			exec postgres -c "listen_addresses=*"' >"$work/pg.json" 2>"$work/said" || fail "goal pg" "a4s new says: $(cat "$work/said")"
	sql() { # replica, statement
		a4s new sql --once --image docker.io/library/postgres:18-alpine --user 70:70 --offline --to pg:5432 --env "AT=$SECONDS$RANDOM" \
			-- psql -h "$1.pg.a4s.internal" -U postgres -tAc "$2" >"$work/sql.json" && a4s submit "$work/sql.json" --wait && a4s logs sql --lines 1
	}
	check "PostgreSQL with two replicas" a4s submit "$work/pg.json" --wait --timeout 3m
	check "the primary writes" has "INSERT 0 1000" sql pg-0 "create table t as select 1 where false; insert into t select generate_series(1, 1000)"
	check "the first replica has it" soon 30 has "1000 t" sql pg-1 "select count(*) || ' ' || pg_is_in_recovery() from t"
	check "the second one too" soon 30 has "1000 t" sql pg-2 "select count(*) || ' ' || pg_is_in_recovery() from t"
	/opt/a4s/bin/ctr --address /run/a4s-containerd/containerd.sock -n a4s tasks kill -s KILL pg-2
	check "without one of them the primary goes on writing" has "INSERT 0 1000" sql pg-0 "insert into t select generate_series(1, 1000)"
	check "and the lost one comes back and catches up" soon 60 has "2000 t" sql pg-2 "select count(*) || ' ' || pg_is_in_recovery() from t"

	a4s new everywhere --image docker.io/library/busybox:1.37 --user 10001:10001 --every-node -- sh -c 'trap "exit 0" TERM; while sleep 1; do :; done' >"$work/everywhere.json"
	check "one on every node" a4s submit "$work/everywhere.json" --wait
	check "which is one here" bash -c 'a4s status | grep -qE "^everywhere +met +1/1"'
	node=$(jq -r '.world.nodes | keys[0]' /etc/a4s-server/inventory.json)
	check "it stays on a node that is emptied" has "run on every node: everywhere-0" a4s cordon --node "$node" --reason test
	sleep 8
	check "and goes on running there" soon 10 bash -c '/opt/a4s/bin/ctr --address /run/a4s-containerd/containerd.sock -n a4s tasks ls | grep -q "^everywhere-0.*RUNNING"'
	check "the node goes back into service" a4s cordon --node "$node" --undo
	bash scripts/uninstall.sh --yes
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
	soon 200 has podinfo curl -sk -m 5 "https://hello.localhost$port" >/dev/null
	check "the app is back by itself after $((SECONDS - begin)) s" has podinfo curl -sk "https://hello.localhost$port"
	check "and a4s says so" has "met: " a4s submit "$work/hello.json" --wait
	check "history goes on where it was" test "$(a4s events --limit 1 | awk '{print $1}')" -gt "$events"
	check "the approval is still there" has approval a4s events --goal hello --kind approval.granted
	bash scripts/uninstall.sh --yes
	;;
*) echo "say install, agent, cloud, gpu or recover" >&2; exit 1 ;;
esac
