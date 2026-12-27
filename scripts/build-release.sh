#!/usr/bin/env bash
# Build release binaries with stamped version metadata and checksums.
#
# Every artifact records the exact commit it came from, and the checksum file
# lets someone verify what they downloaded is what was built. Both exist so a
# report from a running cluster can be traced back to a specific source tree.
#
# The same commit gives the same bytes, wherever it is built: the release is signed on one
# machine and published by another, which only does so if its files are the signed ones.
# So nothing of this machine or of this moment may get into them.
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$root"

# With a platform it only builds the programs for that one, and with "finish" it does the rest with
# the programs that are in dist/ already. The workflow of a release builds side by side like this.
version="${1:-}" only="${2:-}"
if [ -z "$version" ]; then
  echo "usage: $0 <version> [linux/amd64 | ... | finish]" >&2
  echo "example: $0 0.3.0" >&2
  exit 1
fi

commit="$(git rev-parse HEAD)"
# The time of the commit and not of the build.
date="$(TZ=UTC git log -1 --date=format-local:%Y-%m-%dT%H:%M:%SZ --format=%cd)"
# Exactly this Go, downloaded if need be, and none of the settings of whoever builds.
GOTOOLCHAIN="go$(cat .go-version)"
export GOTOOLCHAIN GOFLAGS="" GOAMD64=v1 GOARM64=v8.0 GOEXPERIMENT="" GOWORK=off

if ! git diff --quiet || ! git diff --cached --quiet; then
  # A release built from a dirty tree cannot be reproduced from its commit,
  # which defeats the reason the commit is stamped in at all.
  echo "refusing to build a release from a modified working tree" >&2
  exit 1
fi

out="$root/dist"
[ "$only" = finish ] || rm -rf "$out"
mkdir -p "$out"

ldflags="-s -w -X main.version=$version -X main.commit=$commit -X main.date=$date"

# Linux is the only supported target for the node; the operator CLI is useful
# elsewhere, so darwin is built too.
build() {
  local goos="$1" goarch="$2"
  local name="a4s-$version-$goos-$goarch"
  echo "building $name"
  GOOS="$goos" GOARCH="$goarch" CGO_ENABLED=0 \
    go build -trimpath -buildvcs=false -ldflags "$ldflags" -o "$out/$name" ./cmd/a4s
  # The converter is a program of its own, so that the types of Kubernetes stay out of
  # the one that runs on the nodes.
  GOOS="$goos" GOARCH="$goarch" CGO_ENABLED=0 \
    go build -trimpath -buildvcs=false -ldflags "$ldflags" -o "$out/a4s-convert-$version-$goos-$goarch" ./cmd/a4s-convert
  # The add-on that has a Kubernetes API in front only runs next to a node.
  [ "$goos" = linux ] || return 0
  GOOS="$goos" GOARCH="$goarch" CGO_ENABLED=0 \
    go build -trimpath -buildvcs=false -ldflags "$ldflags" -o "$out/a4s-kube-$version-$goos-$goarch" ./cmd/a4s-kube
}

case "$only" in
"") for platform in linux/amd64 linux/arm64 darwin/amd64 darwin/arm64; do build "${platform%/*}" "${platform#*/}"; done ;;
finish) ;;
*/*) build "${only%/*}" "${only#*/}"; exit 0 ;;
*) echo "$only is no platform" >&2; exit 1 ;;
esac

# Building takes minutes, and somebody may have changed a file in the meantime. That would be
# signed, and only found out when the other machine builds something else.
if ! git diff --quiet || ! git diff --cached --quiet || [ "$(git rev-parse HEAD)" != "$commit" ]; then
  echo "the working tree has changed while the release was built" >&2
  exit 1
fi

(
  cd "$out"
  if command -v sha256sum >/dev/null 2>&1; then
    sha256sum a4s-* > SHA256SUMS
  else
    shasum -a 256 a4s-* > SHA256SUMS
  fi
)

go run ./scripts/release manifest --version "v$version" --commit "$commit" --date "$date" \
  ${FROM:+--from "$FROM"} ${SECURITY:+--security} --dist "$out" > "$out/release.json"

echo
echo "built $version from $commit"
cat "$out/SHA256SUMS"
sha256sum "$out/release.json" 2>/dev/null || shasum -a 256 "$out/release.json"
