#!/usr/bin/env bash
# Apply a compiled a4s ruleset against a real Linux kernel and print the result.
#
# The Go tests assert what the compiler renders; this asserts that a real nft
# accepts it. A ruleset that is syntactically plausible but rejected by the
# kernel would pass every unit test and fail on the first host that used it.
#
# Requires Docker on a non-Linux workstation, or runs natively on Linux with
# unshare and permission to create a network namespace. The check never
# touches the host firewall.
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
ruleset="${1:-}"

if [ -z "$ruleset" ]; then
  ruleset="$(mktemp)"
  trap 'rm -f "$ruleset"' EXIT
  # Render a representative ruleset from the compiler itself rather than a
  # hand-written sample, so this checks what a4s actually emits.
  (cd "$root" && go run ./scripts/emit-policy) > "$ruleset"
fi

echo "checking ruleset:"
cat "$ruleset"
echo

check='
  nft -f "$1"
  echo "applied in isolated namespace"
  nft list table inet a4s
'

# These rules drop unmatched input and output. Fail closed if namespace
# creation fails, even when running as root.
if [ "$(id -u)" = "0" ] && command -v nft >/dev/null 2>&1 &&
    command -v unshare >/dev/null 2>&1; then
  unshare --net -- sh -ec "$check" sh "$ruleset"
  exit 0
fi

if ! command -v docker >/dev/null 2>&1; then
  echo "need docker, or root with nft and unshare" >&2
  exit 1
fi

docker run --rm --network=bridge --cap-add=NET_ADMIN -v "$ruleset":/ruleset.nft:ro alpine:3 sh -ec '
  apk add --no-cache nftables >/dev/null
  sh -ec "$1" sh /ruleset.nft
' sh "$check"
