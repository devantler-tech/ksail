#!/usr/bin/env bash
# The caller validates the archives and prepares the helper image before importing volumes.
set -euo pipefail

cache_dir=${1:?expected a mirror archive directory}

import_mirror() {
	local registry=$1
	[[ -f "$cache_dir/$registry.tar" ]] || return 0

	if ! docker volume create "$registry"; then
		[[ "$registry" != ecr-public.aws.com ]] || return 1
	elif docker run --rm \
		-v "$registry:/volume" \
		-v "$cache_dir:/backup:ro" \
		mirror.gcr.io/library/busybox:1.37 \
		sh -c 'cd /volume && tar -xf "/backup/$1.tar"' sh "$registry"; then
		echo "✅ Restored $registry mirror cache"
		return 0
	elif [[ "$registry" == ecr-public.aws.com ]]; then
		# ECR Public cannot refill a partial volume from upstream. Drop that
		# volume so a later attempt cannot use its incomplete contents.
		docker volume rm -f "$registry" >/dev/null 2>&1 || true
		echo "❌ Failed to import the $registry mirror; it cannot refill from upstream" >&2
		return 1
	fi

	echo "⚠️ Failed to import $registry mirror" >&2
	# Independent cache callers can refill these mirrors. The validated
	# producer path must successfully restore every archive it agreed to use.
	[[ -z "${ARTIFACT_IDS:-}" ]]
}

# Each import writes its own Docker volume. Overlap Docker Hub with the
# remaining imports, keeping at most two writers on the runner's disk.
import_mirror docker.io &
docker_hub_pid=$!
status=0
for registry in ghcr.io quay.io registry.k8s.io ecr-public.aws.com; do
	if ! import_mirror "$registry"; then
		status=1
		break
	fi
done

wait "$docker_hub_pid" || status=1
exit "$status"
