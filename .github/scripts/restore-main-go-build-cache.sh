#!/usr/bin/env bash
# Restores the Go build cache that main last published, so a pull request compiles only what it
# changed. GitHub's own cache cannot hold it: the managed code scans fill the 10 GB limit and evict
# everything else. Without a usable cache the build is slower and otherwise the same, so nothing here
# fails the job.
set -euo pipefail

scripts="$(cd "$(dirname "$0")" && pwd)"
work="$(mktemp -d "${RUNNER_TEMP:-/tmp}/go-build-cache.XXXXXX")"
trap 'rm -rf "$work"' EXIT

restore() {
	local cache
	bash "$scripts/download-main-artifact.sh" go-build-cache-main "$work" || return 1
	cache="$(go env GOCACHE)"
	mkdir -p "$cache"
	# Go checks every entry it reads, so a partly unpacked cache is still safe to use.
	zstd -dc "$work/go-build-cache.tar.zst" | tar -xf - -C "$cache" || return 1
	echo "Restored the Go build cache from main ($(du -sh "$cache" | cut -f1))."
}

restore || echo "::notice::No Go build cache from main is available. Building everything."
