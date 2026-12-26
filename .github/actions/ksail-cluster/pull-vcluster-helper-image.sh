#!/usr/bin/env bash
# Obtain the alpine image that vCluster starts as a helper container.
#
# vCluster runs `docker run alpine` several times while it creates a cluster.
# Docker pulls a missing image from Docker Hub, which often refuses shared CI
# runners with "429 Too Many Requests", and the create then fails. An image that
# is already present is not pulled, so get it from another source first and tag
# it with the name vCluster uses. Docker Hub is only the last resort.
set -euo pipefail

helper_image=alpine:latest
attempts=2

if docker image inspect "$helper_image" >/dev/null 2>&1; then
	echo "✅ ${helper_image} is already present"
	exit 0
fi

for source in \
	mirror.gcr.io/library/alpine:latest \
	public.ecr.aws/docker/library/alpine:latest \
	docker.io/library/alpine:latest; do
	for ((attempt = 1; attempt <= attempts; attempt++)); do
		if docker pull --quiet "$source" && docker tag "$source" "$helper_image"; then
			echo "✅ ${helper_image} obtained from ${source}"
			exit 0
		fi
		echo "⚠️ Pull of ${source} failed (attempt ${attempt}/${attempts})" >&2
		sleep "$((attempt * 5))"
	done
done

echo "❌ Failed to obtain ${helper_image}, which vCluster needs to create a cluster" >&2
exit 1
