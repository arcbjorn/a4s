#!/usr/bin/env bash
# Check network policy against a real Linux kernel, with real packets.
#
# The Go tests assert which rules the node writes. This asserts that nft accepts
# them, and that they permit and refuse what they should between containers on a
# bridge. A plausible ruleset that the kernel rejects, or that no packet ever
# passes, would survive every unit test. The same goes for the rules that let
# containers through a host firewall which denies by default.
#
# Runs as root on Linux with nft, iptables, ip and unshare, or in Docker. Everything
# happens in a network namespace made for it, so the host's network and firewall
# are not touched.
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT

(cd "$root" && CGO_ENABLED=0 GOOS=linux go test -c -o "$work/node.test" ./node)
(cd "$root" && go run ./scripts/emit-policy) > "$work/rules.nft"

check='
  # Fail here and not halfway if this is still the host network.
  [ -z "$(ip route)" ] || { echo "this is not a network of its own" >&2; exit 1; }
  nft -f "$1/rules.nft"
  nft list table inet a4s
  nft delete table inet a4s
  cd "$1"
  A4S_NETNS_TEST=1 ./node.test -test.v -test.run "$2"
'

tests="^TestFirewallFiltersContainerTraffic$ ^TestHostFirewallLetsContainersThrough$"

if [ "$(id -u)" = "0" ] && command -v nft >/dev/null 2>&1 && command -v iptables >/dev/null 2>&1 &&
    command -v ip >/dev/null 2>&1 && command -v unshare >/dev/null 2>&1; then
  for test in $tests; do unshare --net -- sh -ec "$check" sh "$work" "$test"; done
  exit 0
fi

if ! command -v docker >/dev/null 2>&1; then
  echo "need docker, or root with nft, iptables, ip and unshare" >&2
  exit 1
fi

docker run --rm --privileged -v "$work":/work alpine:3 sh -ec '
  apk add --no-cache nftables iptables iproute2 util-linux >/dev/null
  for test in $2; do unshare --net -- sh -ec "$1" sh /work "$test"; done
' sh "$check" "$tests"
