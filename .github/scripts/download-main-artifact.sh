#!/usr/bin/env bash
# Downloads and unpacks the newest artifact with this exact name that main has published. Only runs of
# this repository's main branch are accepted. Fails when there is none, so that the caller can build it.
set -euo pipefail

name="${1:?artifact name}"
directory="${2:?target directory}"
work="$(mktemp -d "${RUNNER_TEMP:-/tmp}/main-artifact.XXXXXX")"
trap 'rm -rf "$work"' EXIT

id="$(gh api "repos/$GITHUB_REPOSITORY/actions/artifacts?name=$name&per_page=100" --jq '
	[.artifacts[]
		| select(.expired | not)
		| select(.workflow_run.head_branch == "main")
		| select(.workflow_run.head_repository_id == .workflow_run.repository_id)]
	| max_by(.created_at) | .id // empty')"
[[ "$id" =~ ^[0-9]+$ ]] || exit 1
timeout 240 gh api "repos/$GITHUB_REPOSITORY/actions/artifacts/$id/zip" >"$work/artifact.zip"
unzip -q "$work/artifact.zip" -d "$work/content"
mkdir -p "$directory"
cp -R "$work/content/." "$directory/"
echo "Downloaded $name from main (artifact $id)."
