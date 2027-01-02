#!/usr/bin/env bash
# Pull every image in a list through the local mirror of its registry, which fills that mirror.
# Several images are pulled at once. A failed pull is reported and does not stop the rest: the
# system tests can still get that image from its own registry.
set -euo pipefail

# fill_mirror <mirror reference>: downloads the whole image through the mirror and throws it away.
# docker pull would skip a layer that another image already unpacked to the same content, so the
# mirror would never receive it.
fill_mirror() {
	local ref=$1 name=${1%%@*} target status=0
	local -a copy_options=(--quiet --retry-times 3 --src-tls-verify=false)
	# Containerd export repair reads manifest metadata for all platforms even
	# when it only needs one platform's layers. Cache every variant of the
	# system-test export fixture and require the same coverage in offline checks.
	case "${name#*/}" in
	traefik/whoami | traefik/whoami:*) copy_options+=(--all) ;;
	esac
	# skopeo takes a tag or a digest, never both.
	[[ "$ref" != *@* || "${name##*/}" != *:* ]] || ref="${name%:*}@${ref#*@}"
	target=$(mktemp -d)
	skopeo copy "${copy_options[@]}" "docker://$ref" "dir:$target" || status=$?
	rm -rf "$target"
	return "$status"
}

# Check the same Hub images and paths that the producer fills.
mirror_reference() {
	local image=$1 ref first="${1%%/*}"

	case "$image" in
	ghcr.io/*) ref="localhost:5001/${image#ghcr.io/}" ;;
	quay.io/*) ref="localhost:5002/${image#quay.io/}" ;;
	registry.k8s.io/*) ref="localhost:5003/${image#registry.k8s.io/}" ;;
	docker.io/*) ref="localhost:5000/${image#docker.io/}" ;;
	*/*)
		# Like Docker, treat a first part with a dot or colon, or "localhost", as a registry host.
		# There is no mirror for those. Everything else is on Docker Hub. See issue #4301.
		case "$first" in
		*.* | *:* | localhost) ref=$image ;;
		*) ref="localhost:5000/$image" ;;
		esac
		;;
	*) ref="localhost:5000/library/$image" ;;
	esac
	printf '%s\n' "$ref"
}

# pull_image <image>: prints what it did, and "FAILED <image>" when nothing worked.
pull_image() {
	local image=$1 ref
	if [[ $image == ecr-public.aws.com/* ]]; then
		echo "Deferred to the ECR Public copy step: $image"
		return
	fi
	ref=$(mirror_reference "$image")
	if [[ "$ref" != "$image" ]]; then
		if fill_mirror "$ref"; then
			echo "$ref"
			return
		fi
		echo "⚠️ Mirror failed, trying direct: $image"
	fi

	if docker pull "$image" --quiet 2>/dev/null; then
		return
	fi

	echo "FAILED $image"
}

# Restore an isolated registry without a proxy or a direct fallback. Copying
# to a new directory forces a read of every layer, even on a primed runner.
verify_hub() {
	local images=$1 directory=$2 image ref count=0
	local name="hub-check-$GITHUB_RUN_ID-$GITHUB_RUN_ATTEMPT"
	# The subshell keeps the cleanup trap and its locals together.
	(
		trap 'docker rm -f "$name" >/dev/null 2>&1 || true; docker volume rm -f "$name" >/dev/null 2>&1 || true' EXIT
		docker volume create "$name" >/dev/null
		docker run --pull=never --rm --network none -v "$name:/volume" -v "$directory:/backup:ro" \
			mirror.gcr.io/library/busybox:1.37 sh -c 'cd /volume && tar -xf /backup/docker.io.tar'
		docker run --pull=never -d --name "$name" -p 127.0.0.1:5506:5000 \
			-v "$name:/var/lib/registry" registry:3 >/dev/null
		curl -fsS --retry 10 --retry-connrefused --retry-delay 1 --max-time 5 http://127.0.0.1:5506/v2/ >/dev/null

		while IFS= read -r image || [[ -n $image ]]; do
			[[ -n $image ]] || continue
			ref=$(mirror_reference "$image")
			[[ $ref == localhost:5000/* ]] || continue
			fill_mirror "127.0.0.1:5506/${ref#localhost:5000/}" || {
				echo "::error::Restored Docker Hub mirror cannot serve $image offline" >&2
				exit 1
			}
			count=$((count + 1))
		done <"$images"
		[[ $count -gt 0 ]] || {
			echo "::error::No Docker Hub images verified" >&2
			exit 1
		}
		echo "Verified $count Docker Hub images offline"
	)
}

if [[ ${1:-} == --verify-hub ]]; then
	verify_hub "$2" "$3"
	exit
fi

if [[ ${1:-} == --one ]]; then
	pull_image "$2"
	exit
fi

images=${1:?image list is required}
log=$(mktemp)
trap 'rm -f "$log"' EXIT

echo "📥 Pulling images through mirrors..."
tr '\n' '\0' <"$images" | xargs -0 -n 1 -P 6 bash "$0" --one | tee "$log"

total=$(wc -l <"$images" | tr -d ' ')
failed=$(grep -c '^FAILED ' "$log" || true)
echo "✅ Pulled $((total - failed))/$total images successfully"
if [[ "$failed" -gt 0 ]]; then
	echo "⚠️ $failed images failed (may be platform-specific)"
fi

# Later runs may only reuse the mirrors when they hold every image.
if ! grep -qE '^(FAILED|⚠️ Mirror failed)' "$log"; then
	echo "all-mirrored=true" >>"${GITHUB_OUTPUT:-/dev/null}"
fi
