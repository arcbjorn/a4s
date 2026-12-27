#!/bin/bash
# Puts what a release of this source would have into a directory, for tests on a host.
#
#   get-parts.sh DIRECTORY [kube]
#
# What others made is kept in others/, so that it is only fetched once. It was compared with
# the checksums of release/parts.json then.
set -euo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")/.."
into=${1:?name a directory}
programs=(./cmd/a4s)
[ "${2:-}" != kube ] || programs+=(./cmd/a4s-kube)
fetch() {
	[ ! -e others/done ] || return 0
	rm -rf others
	go run ./scripts/release parts --into others
	[ "${1:-}" != kube ] || go run ./scripts/release parts --add-on kube --into others
	touch others/done
}
fetch "${2:-}" & others=$!
mkdir -p "$into/bin"
CGO_ENABLED=0 go build -trimpath -o "$into/bin/" "${programs[@]}"
wait $others
cp -R others/bin others/cni "$into/"
