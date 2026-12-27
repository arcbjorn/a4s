#!/bin/bash
# Has the release before write a history, and this source read it. And compares every field
# of an event, because a history cannot have all of them.
#
#   check-replay.sh [tag]        the newest release if none is named
#
# A server that cannot read its own history does not start. `a4s update` finds that out
# before it touches anything, and then the release is of no use to anybody.
set -euo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")/.."
tag=${1:-$(git tag -l 'v*' --sort=-v:refname | grep -v -- - | head -1)}
[ -n "$tag" ] || { echo "there is no release to compare with" >&2; exit 1; }
work=$(mktemp -d)
trap 'git worktree remove --force "$work/before" 2>/dev/null; rm -rf "$work"' EXIT
git worktree add --quiet --detach "$work/before" "$tag"
# The writer is this one, and everything it calls is that of the old release.
mkdir -p "$work/before/scripts/replay" && cp scripts/replay/main.go "$work/before/scripts/replay/"
(cd "$work/before" && GOTOOLCHAIN="go$(cat .go-version)" go run ./scripts/replay write "$work/events.log" examples &&
	go run ./scripts/replay shape >"$work/fields-before")
GOTOOLCHAIN="go$(cat .go-version)"
export GOTOOLCHAIN
go run ./scripts/replay shape >"$work/fields"
go run ./scripts/replay compare "$work/fields-before" "$work/fields"
go build -o "$work/a4s" ./cmd/a4s
(cd "$work/before" && go build -o "$work/a4s-before" ./cmd/a4s)
read_with() { "$1" history --event-log "$work/events.log" --limit 100000 --json; }
read_with "$work/a4s-before" >"$work/then"
read_with "$work/a4s" >"$work/now" || { echo "this source does not read a history of $tag" >&2; exit 1; }
[ -s "$work/then" ] || { echo "there is nothing in that history" >&2; exit 1; }
if ! cmp -s "$work/then" "$work/now"; then
	echo "it writes the events of $tag in another way:" >&2
	diff "$work/then" "$work/now" | head -20 >&2
	exit 1
fi
"$work/a4s" backup --event-log "$work/events.log" --out "$work/copy.log" >/dev/null
"$work/a4s" backup --verify "$work/copy.log"
echo "a history of $tag is read and written the same"
