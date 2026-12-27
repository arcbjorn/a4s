#!/bin/bash
# Fails unless this code passed all of CI.
#
#   check-ci.sh [COMMIT]
#
# Workflows skip changes that do not affect them, so a commit can have no run of its own. For each
# workflow, this uses the last run on master whose commit contains the same relevant files. A workflow
# without such a run counts as failed. Releases require this check, locally and on GitHub.
set -euo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")/.."
commit=$(git rev-parse "${1:-HEAD}^{commit}")
login=()
[ -z "${GITHUB_TOKEN:-}" ] || login=(-H "Authorization: Bearer $GITHUB_TOKEN")

for workflow in documents ci install kubernetes; do
	# The paths that start the workflow, as in .github/workflows.
	code=(. ':(exclude)*.md' ':(exclude)docs')
	[ $workflow != documents ] || code=(.)
	runs=$(curl -fsSL "${login[@]}" "https://api.github.com/repos/arcbjorn/a4s/actions/workflows/$workflow.yml/runs?branch=master&event=push&per_page=50")
	verdict="no run for this code"
	while read -r sha status conclusion; do
		git merge-base --is-ancestor "$sha" "$commit" 2>/dev/null || continue
		git diff --quiet "$sha" "$commit" -- "${code[@]}" || break
		[ $workflow != install ] || git diff --quiet "$sha" "$commit" -- docs/getting-started.md docs/local-ai.md docs/cloud-ai.md || break
		# A later push cancelled it.
		[ "$conclusion" != cancelled ] || continue
		verdict=$conclusion
		[ "$status" = completed ] || verdict=$status
		break
	done < <(jq -r '.workflow_runs[] | "\(.head_sha) \(.status) \(.conclusion)"' <<<"$runs")
	[ "$verdict" = success ] || { echo "$workflow: $verdict" >&2; exit 1; }
	echo "$workflow: green, for ${sha:0:12}"
done
