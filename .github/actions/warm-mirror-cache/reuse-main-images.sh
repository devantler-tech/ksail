#!/usr/bin/env bash
# Downloads the image archives that main already prepared for this exact image list. Fails when any
# of them is missing or damaged and leaves nothing behind, so that the caller pulls the images.
set -euo pipefail

suffix=${1:?artifact name suffix is required}
key=${2:?mirror cache key is required}
actions=$(cd "$(dirname "$0")" && pwd)
mirrors=${MIRROR_DIRECTORY:-/tmp/mirror-cache}
kwok=${KWOK_DIRECTORY:-/tmp/kwok-cache}
nodes=${NODE_DIRECTORY:-/tmp/dist-node-cache}

discard() {
	rm -rf -- "$mirrors" "$kwok" "$nodes"
}
trap discard EXIT

downloads=()
for part in mirror-cache-docker mirror-cache-ghcr mirror-cache-quay mirror-cache-other \
	kwok-images distribution-images; do
	case "$part" in
	kwok-images) target=$kwok ;;
	distribution-images) target=$nodes ;;
	*) target=$mirrors ;;
	esac
	bash "$actions/../../scripts/download-main-artifact.sh" "$part-$suffix" "$target" &
	downloads+=("$!")
done

complete=true
for download in "${downloads[@]}"; do
	wait "$download" || complete=false
done
[[ "$complete" == true ]] || exit 1

bash "$actions/mirror-artifact.sh" verify "$mirrors" "$key"
for archive in "$kwok/kwok-control-plane.tar" "$nodes"/{k3s,kind,talos}-node.tar; do
	[[ -s "$archive" ]] || exit 1
done
trap - EXIT
