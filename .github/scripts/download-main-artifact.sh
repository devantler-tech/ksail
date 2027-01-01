#!/usr/bin/env bash
# Downloads and unpacks the newest artifact with this exact name that main's own code has published.
# That is a run for a push to main, or a merge queue run whose commit became main. The branch name
# alone is not enough: a tag or a pull request can carry the name main too, and a queued commit may
# never be merged. So main must contain the run's commit. Fails when there is none, so that the
# caller can build it. --verified-ci-push additionally requires the main push CI workflow and
# verifies the archive bytes against the digest GitHub recorded when it was uploaded.
set -euo pipefail

name="${1:?artifact name}"
directory="${2:?target directory}"
mode="${3:-}"
[[ -z "$mode" || "$mode" == --verified-ci-push ]] || exit 2
work="$(mktemp -d "${RUNNER_TEMP:-/tmp}/main-artifact.XXXXXX")"
trap 'rm -rf "$work"' EXIT

artifact_filter='select(.expired | not)
	| select(.workflow_run.head_branch == "main"
		or (.workflow_run.head_branch | startswith("gh-readonly-queue/main/")))'
if [[ "$mode" == --verified-ci-push ]]; then
	artifact_filter='select(.expired == false and .workflow_run.head_branch == "main"
		and (.workflow_run.repository_id | type == "number" and . > 0)
		and (.digest | type == "string" and test("^sha256:[0-9a-f]{64}$")))'
fi
candidates="$(gh api "repos/$GITHUB_REPOSITORY/actions/artifacts?name=$name&per_page=100" --jq '
	[.artifacts[] | '"$artifact_filter"'
		| select(.workflow_run.head_repository_id == .workflow_run.repository_id)]
	| sort_by(.created_at) | reverse | .[:5][]
	| "\(.id) \(.workflow_run.id) \(.workflow_run.head_sha) \(.workflow_run.head_branch) \(.digest // "-") \(.name)"')"

found=""
while read -r id run commit branch digest candidate; do
	[[ "$id" =~ ^[0-9]+$ && "$run" =~ ^[0-9]+$ && "$commit" =~ ^[0-9a-f]{40}$ ]] || continue
	query=.event
	if [[ "$mode" == --verified-ci-push ]]; then
		[[ "$candidate" == "$name" ]] || continue
		query='select(.event == "push" and .path == ".github/workflows/ci.yaml") | .event'
	fi
	event="$(gh api "repos/$GITHUB_REPOSITORY/actions/runs/$run" --jq "$query")" || continue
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
if [[ "$mode" == --verified-ci-push ]]; then
	printf '%s  %s\n' "${digest#sha256:}" "$work/artifact.zip" | sha256sum --check --status
fi
mkdir -p "$directory"
unzip -qo "$work/artifact.zip" -d "$directory"
echo "Downloaded $name from main (artifact $found)."
