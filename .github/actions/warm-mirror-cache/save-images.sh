#!/usr/bin/env bash
# Usage: save-images.sh <archive> <image>...
# Copies images from their registries into one archive for docker load, under their tags. An image
# pinned by digest is copied by that digest. Leaves no archive when an image cannot be copied.
#
# docker save must not be used here. Docker skips downloading a layer when another image already
# unpacked to the same content, even if that layer was compressed differently. docker save then
# leaves the whole image out and still reports success. skopeo always copies every layer.
set -euo pipefail

archive=${1:?archive path is required}
shift
[[ $# -gt 0 ]] || {
	echo "At least one image is required" >&2
	exit 2
}

layout=$(mktemp -d)
trap 'rm -rf "$layout"' EXIT
rm -f -- "$archive"

for image in "$@"; do
	name=${image%%@*} source=$image
	# Use only the digest for pinned sources. Keep its platform manifest and
	# config byte-for-byte so docker load and digest registration agree.
	options=()
	if [[ $image == *@* ]]; then
		source="${name%:*}@${image#*@}"
		options+=(--preserve-digests)
	fi
	skopeo copy --quiet --retry-times 3 "${options[@]}" "docker://$source" "oci:$layout:$name"
done

# docker load reads the full image name from this annotation.
jq '.manifests[].annotations |= (.["io.containerd.image.name"] = .["org.opencontainers.image.ref.name"])' \
	"$layout/index.json" >"$layout/index.new"
mv "$layout/index.new" "$layout/index.json"
tar -cf "$archive" -C "$layout" .
