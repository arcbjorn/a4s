#!/bin/bash
# Says whether this code went through all of CI, and fails if it did not.
#
#   check-ci.sh [COMMIT]
#
# A commit that only changes documents does not install a4s or run charts again. So for each
# workflow the last run counts whose commit has the same code as this one, and there has to be
# such a run: that nothing is red is not enough. A release is made after this, here and on GitHub.
set -euo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")/.."
commit=$(git rev-parse "${1:-HEAD}^{commit}")
login=()
[ -z "${GITHUB_TOKEN:-}" ] || login=(-H "Authorization: Bearer $GITHUB_TOKEN")

for workflow in ci install kubernetes; do
	# What would have started it, as in .github/workflows.
	code=(. ':(exclude)*.md' ':(exclude)docs')
	[ $workflow != ci ] || code=(.)
	runs=$(curl -fsSL "${login[@]}" "https://api.github.com/repos/arcbjorn/a4s/actions/workflows/$workflow.yml/runs?branch=master&event=push&per_page=50")
	verdict="it has not seen this code"
	while read -r sha status conclusion; do
		git merge-base --is-ancestor "$sha" "$commit" 2>/dev/null || continue
		git diff --quiet "$sha" "$commit" -- "${code[@]}" || break
		[ $workflow != install ] || git diff --quiet "$sha" "$commit" -- docs/getting-started.md docs/local-ai.md || break
		# One that a later push called off says nothing.
		[ "$conclusion" != cancelled ] || continue
		verdict=$conclusion
		[ "$status" = completed ] || verdict=$status
		break
	done < <(jq -r '.workflow_runs[] | "\(.head_sha) \(.status) \(.conclusion)"' <<<"$runs")
	[ "$verdict" = success ] || { echo "$workflow: $verdict" >&2; exit 1; }
	echo "$workflow: green, for ${sha:0:12}"
done
