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
	# skopeo takes a tag or a digest, never both.
	[[ "$ref" != *@* || "${name##*/}" != *:* ]] || ref="${name%:*}@${ref#*@}"
	target=$(mktemp -d)
	skopeo copy --quiet --retry-times 3 --src-tls-verify=false "docker://$ref" "dir:$target" || status=$?
	rm -rf "$target"
	return "$status"
}

# pull_image <image>: prints what it did, and "FAILED <image>" when nothing worked.
pull_image() {
	local image=$1 ref first="${1%%/*}"

	case "$image" in
	ghcr.io/*) ref="localhost:5001/${image#ghcr.io/}" ;;
	quay.io/*) ref="localhost:5002/${image#quay.io/}" ;;
	registry.k8s.io/*) ref="localhost:5003/${image#registry.k8s.io/}" ;;
	docker.io/*) ref="localhost:5000/${image#docker.io/}" ;;
	ecr-public.aws.com/*)
		# Copied into the plain ECR mirror by the next step; a proxy pull cannot fill it (see the
		# mirror creation step).
		echo "Deferred to the ECR Public copy step: $image"
		return
		;;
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
