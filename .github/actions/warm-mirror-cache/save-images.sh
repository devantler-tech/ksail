#!/usr/bin/env bash
# Usage: save-images.sh <archive> <image>...
# Saves images to one archive for docker load. docker save reports success even when it leaves out a
# part of an image that Docker no longer holds, and the test jobs then cannot start that image. So
# every part is checked, and an incomplete image is pulled from its own registry once more.
# Fails, and leaves no archive, when the images are still incomplete.
set -euo pipefail

archive=${1:?archive path is required}
shift
[[ $# -gt 0 ]] || {
	echo "At least one image is required" >&2
	exit 2
}

# complete: every image is listed in the archive, with its configuration and all of its layers.
complete() {
	local manifest files missing
	manifest=$(tar -xOf "$archive" manifest.json) || return 1
	files=$(tar -tf "$archive") || return 1

	missing=$(jq -rn --argjson images "$manifest" --arg files "$files" '
		($files | split("\n") | map({(.): true}) | add) as $present |
		($images | map(.RepoTags // []) | add // [] | map({(.): true}) | add // {}) as $tags |
		($ARGS.positional[] | sub("^docker\\.io/(library/)?"; "") as $short |
			select(($tags[.] or $tags[$short]) | not) | "image \(.)"),
		($images[] | (.RepoTags[0] // "untagged") as $name | (.Config, .Layers[]) |
			select($present[.] | not) | "\($name): \(.)")
	' --args "$@") || return 1
	[[ -z "$missing" ]] && return
	echo "⚠️ The archive lacks:" >&2
	printf '  %s\n' "$missing" >&2
	return 1
}

if docker save "$@" -o "$archive" && complete "$@"; then
	exit
fi

echo "Pulling the images again: $*" >&2
for image in "$@"; do
	docker pull --quiet "$image" || true
done
if docker save "$@" -o "$archive" && complete "$@"; then
	exit
fi

rm -f -- "$archive"
exit 1
