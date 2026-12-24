#!/usr/bin/env bash
# Downloads and unpacks the newest artifact with this exact name that a push to main has published.
# The branch name alone is not enough: a tag or a pull request can carry the name main too, so the run
# must also be a push of a commit that main contains. Fails otherwise, so that the caller can build it.
set -euo pipefail

name="${1:?artifact name}"
directory="${2:?target directory}"
work="$(mktemp -d "${RUNNER_TEMP:-/tmp}/main-artifact.XXXXXX")"
trap 'rm -rf "$work"' EXIT

found="$(gh api "repos/$GITHUB_REPOSITORY/actions/artifacts?name=$name&per_page=100" --jq '
	[.artifacts[]
		| select(.expired | not)
		| select(.workflow_run.head_branch == "main")
		| select(.workflow_run.head_repository_id == .workflow_run.repository_id)]
	| max_by(.created_at) // empty | "\(.id) \(.workflow_run.id) \(.workflow_run.head_sha)"')"
read -r id run commit <<<"$found"
[[ "$id" =~ ^[0-9]+$ && "$run" =~ ^[0-9]+$ && "$commit" =~ ^[0-9a-f]{40}$ ]] || exit 1
event="$(gh api "repos/$GITHUB_REPOSITORY/actions/runs/$run" --jq .event)"
[[ "$event" == push ]] || exit 1
position="$(gh api "repos/$GITHUB_REPOSITORY/compare/main...$commit" --jq .status)"
[[ "$position" == identical || "$position" == behind ]] || exit 1

timeout 240 gh api "repos/$GITHUB_REPOSITORY/actions/artifacts/$id/zip" >"$work/artifact.zip"
mkdir -p "$directory"
unzip -qo "$work/artifact.zip" -d "$directory"
echo "Downloaded $name from main (artifact $id)."
