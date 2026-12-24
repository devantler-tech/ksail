#!/usr/bin/env bash
# Restores the Go build cache that main last published, so a pull request compiles only what it
# changed. GitHub's own cache cannot hold it: the managed code scans fill the 10 GB limit and evict
# everything else. Only runs of this repository's main branch are accepted. Without a usable cache
# the build is slower and otherwise the same, so nothing here fails the job.
set -euo pipefail

name=go-build-cache-main
work="$(mktemp -d "${RUNNER_TEMP:-/tmp}/go-build-cache.XXXXXX")"
trap 'rm -rf "$work"' EXIT

restore() {
	local id cache
	id="$(gh api "repos/$GITHUB_REPOSITORY/actions/artifacts?name=$name&per_page=100" --jq '
		[.artifacts[]
			| select(.expired | not)
			| select(.workflow_run.head_branch == "main")
			| select(.workflow_run.head_repository_id == .workflow_run.repository_id)]
		| max_by(.created_at) | .id // empty')" || return 1
	[[ "$id" =~ ^[0-9]+$ ]] || return 1
	timeout 240 gh api "repos/$GITHUB_REPOSITORY/actions/artifacts/$id/zip" >"$work/cache.zip" || return 1
	unzip -q "$work/cache.zip" -d "$work" || return 1
	rm "$work/cache.zip"
	cache="$(go env GOCACHE)"
	mkdir -p "$cache"
	# Go checks every entry it reads, so a partly unpacked cache is still safe to use.
	zstd -dc "$work/go-build-cache.tar.zst" | tar -xf - -C "$cache" || return 1
	echo "Restored the Go build cache from main (artifact $id, $(du -sh "$cache" | cut -f1))."
}

restore || echo "::notice::No Go build cache from main is available. Building everything."
