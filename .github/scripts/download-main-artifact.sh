#!/usr/bin/env bash
# Downloads and unpacks the newest artifact with this exact name that main's own code has published.
# That is a run for a push to main, or a merge queue run whose commit became main. The branch name
# alone is not enough: a tag or a pull request can carry the name main too, and a queued commit may
# never be merged. So main must contain the run's commit. Fails when there is none, so that the
# caller can build it.
set -euo pipefail

name="${1:?artifact name}"
directory="${2:?target directory}"
work="$(mktemp -d "${RUNNER_TEMP:-/tmp}/main-artifact.XXXXXX")"
trap 'rm -rf "$work"' EXIT

candidates="$(gh api "repos/$GITHUB_REPOSITORY/actions/artifacts?name=$name&per_page=100" --jq '
	[.artifacts[]
		| select(.expired | not)
		| select(.workflow_run.head_branch == "main"
			or (.workflow_run.head_branch | startswith("gh-readonly-queue/main/")))
		| select(.workflow_run.head_repository_id == .workflow_run.repository_id)]
	| sort_by(.created_at) | reverse | .[:5][]
	| "\(.id) \(.workflow_run.id) \(.workflow_run.head_sha) \(.workflow_run.head_branch)"')"

found=""
while read -r id run commit branch; do
	[[ "$id" =~ ^[0-9]+$ && "$run" =~ ^[0-9]+$ && "$commit" =~ ^[0-9a-f]{40}$ ]] || continue
	event="$(gh api "repos/$GITHUB_REPOSITORY/actions/runs/$run" --jq .event)" || continue
	if [[ "$branch" == main ]]; then
		[[ "$event" == push ]] || continue
	else
		[[ "$event" == merge_group ]] || continue
	fi
	position="$(gh api "repos/$GITHUB_REPOSITORY/compare/main...$commit" --jq .status)" || continue
	[[ "$position" == identical || "$position" == behind ]] || continue
	found="$id"
	break
done <<<"$candidates"
[[ -n "$found" ]] || exit 1

timeout 240 gh api "repos/$GITHUB_REPOSITORY/actions/artifacts/$found/zip" >"$work/artifact.zip"
mkdir -p "$directory"
unzip -qo "$work/artifact.zip" -d "$directory"
echo "Downloaded $name from main (artifact $found)."
