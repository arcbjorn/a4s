#!/bin/bash
# Makes a release: builds it, signs it, and pushes the tag that publishes it.
#
#   release.sh v0.3.0 --key FILE [--key-id release-1] [--from v0.2.0] [--security] [--dry-run]
#
# GitHub never has the key. This machine builds the release and signs what it is made of.
# The signature travels in the message of the tag. The workflow of the tag builds the same
# commit again and publishes only if its files are, byte for byte, the ones that were
# signed. So one of the two machines alone cannot bring a changed program out.
#
# docs/releasing.md has the whole of it, and what to do when a key is lost.
set -euo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")/.."

die() { echo "release: $*" >&2; exit 1; }
say() { echo "release: $*"; }

version=${1:-}
[[ "$version" =~ ^v[0-9]+\.[0-9]+\.[0-9]+(-rc\.[0-9]+)?$ ]] || die "name the version, such as v0.3.0 or v0.3.0-rc.1"
shift
key="" key_id=release-1 dry=no from="" security=""
while [ $# -gt 0 ]; do
	case $1 in
	--key) key=${2:-}; shift 2 ;;
	--key-id) key_id=${2:-}; shift 2 ;;
	--from) from=${2:-}; shift 2 ;;
	--security) security=yes; shift ;;
	--dry-run) dry=yes; shift ;;
	*) die "unknown option $1" ;;
	esac
done
[ -r "$key" ] || die "--key names the private key, which this user has to be able to read"

[ -z "$(git status --porcelain)" ] || die "the working tree has changes"
git fetch --quiet origin master --tags
commit=$(git rev-parse HEAD)
[ "$commit" = "$(git rev-parse origin/master)" ] || die "this is not what is on master"
[ -z "$(git tag -l "$version")" ] || die "$version exists already. A release is never made twice: take the next number"
go run ./scripts/release notes --version "$version" CHANGELOG.md >/dev/null

# Every check of this commit, with nothing but curl.
runs=$(curl -fsSL "https://api.github.com/repos/arcbjorn/a4s/commits/$commit/check-runs?per_page=100")
good=$(jq '[.check_runs[] | select(.conclusion == "success")] | length' <<<"$runs")
other=$(jq -r '.check_runs[] | select(.conclusion != "success") | "\(.name): \(.conclusion // .status)"' <<<"$runs")
[ -z "$other" ] || die "the checks of this commit are not green: $other"
[ "$good" -gt 0 ] || die "this commit has not been checked yet"
say "$good checks of $commit are green"

FROM=$from SECURITY=$security ./scripts/build-release.sh "${version#v}"
go run ./scripts/release sign --key "$key" --key-id "$key_id" dist/release.json >dist/signature
go run ./scripts/release seal --signatures dist/signature dist/release.json >dist/release.dsse

message=$(mktemp)
trap 'rm -f "$message"' EXIT
{
	echo "a4s $version"
	echo
	[ -z "$from" ] || echo "From: $from"
	[ -z "$security" ] || echo "Security: yes"
	cat dist/signature
} >"$message"
if [ $dry = yes ]; then say "dry run: nothing was tagged"; exit 0; fi
git tag --annotate --file "$message" --cleanup=verbatim "$version" "$commit"
git push --quiet origin "refs/tags/$version"
say "$version is on its way: https://github.com/arcbjorn/a4s/actions/workflows/release.yml"
