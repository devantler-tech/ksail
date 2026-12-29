#!/usr/bin/env bash
# The trial must prove that the local tags came from the expected OCI
# archives before any pull can register a missing repository digest.
set -euo pipefail

bundle=${1:?bundle required}
directory=${2:?archive directory required}
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

fail() {
	echo "::error::$*" >&2
	exit 1
}

# Resolve the target independently of the archive. A foreign child may
# already exist locally alongside the one the node will actually use.
platform=$(docker version --format '{{.Server.Os}}/{{.Server.Arch}}') || fail "Cannot identify Docker platform"
case "$platform" in
linux/amd64) runner_arch=X64 ;;
linux/arm64) runner_arch=ARM64 ;;
*) fail "Unsupported Docker platform: $platform" ;;
esac
[[ ${RUNNER_OS:-Linux} == Linux && ${RUNNER_ARCH:-$runner_arch} == "$runner_arch" ]] ||
	fail "Runner and Docker platform disagree"
[[ ${DOCKER_DEFAULT_PLATFORM:-$platform} == "$platform" ]] || fail "Docker platform override differs from daemon"
readonly platform

# The classic image store returns the config ID. The containerd store
# returns the descriptor ID, which can be a multi-platform index after
# digest registration. Resolve that local ID without contacting a registry.
matches_config() {
	local id=$1 config=$2 manifest=$3
	[[ $id =~ ^sha256:[0-9a-f]{64}$ ]] || return 1
	[[ $id == "$config" || $id == "$manifest" ]] && return 0
	docker image save --platform "$platform" "$id" |
		tar -xOf - manifest.json |
		jq -es --arg path "blobs/sha256/${config#sha256:}" '
			length == 1 and (.[0] | type == "array" and length == 1 and .[0].Config == $path)
		' >/dev/null
}

# save-images.sh stores one OCI manifest per tag. Read only the named
# metadata blobs, never unpack paths from the tar into the workspace.
load_bundle() {
	local archive=$1 tag digest config id
	shift
	[[ -s $archive && ! -L $archive ]] || fail "Missing image archive: $archive"
	tar -xOf "$archive" ./index.json >"$work/index.json"
	jq -es --argjson count "$#" 'length == 1 and (.[0].manifests | length) == $count' "$work/index.json" >/dev/null ||
		fail "Unexpected image count in $archive"
	docker load -i "$archive" || fail "Cannot load $archive"

	for tag in "$@"; do
		digest=$(jq -er --arg tag "$tag" '
			[.manifests[] | select(.annotations["io.containerd.image.name"] == $tag) | .digest]
			| select(length == 1) | .[0]' "$work/index.json") || fail "Missing or duplicate archive tag: $tag"
		[[ $digest =~ ^sha256:[0-9a-f]{64}$ ]] || fail "Invalid manifest digest for $tag"
		tar -xOf "$archive" "./blobs/sha256/${digest#sha256:}" >"$work/manifest"
		[[ $(shasum -a 256 <"$work/manifest" | cut -d' ' -f1) == "${digest#sha256:}" ]] ||
			fail "Manifest mismatch for $tag"
		config=$(jq -er '.config.digest' "$work/manifest")
		[[ $config =~ ^sha256:[0-9a-f]{64}$ ]] || fail "Missing image config for $tag"
		tar -xOf "$archive" "./blobs/sha256/${config#sha256:}" >"$work/config"
		[[ $(shasum -a 256 <"$work/config" | cut -d' ' -f1) == "${config#sha256:}" ]] ||
			fail "Image config mismatch for $tag"
		jq -es --arg platform "$platform" '
			length == 1 and (.[0] | .os + "/" + .architecture) == $platform
		' "$work/config" >/dev/null || fail "Archive platform mismatch for $tag (expected $platform)"
		id=$(docker image inspect --format '{{.Id}}' "$tag") || fail "Missing loaded tag: $tag"
		matches_config "$id" "$config" "$digest" || fail "Loaded tag differs from archive: $tag"
		configs+=("$config")
		manifests+=("$digest")
		echo "Verified loaded image: $tag"
	done
}

configs=()
manifests=()
case "$bundle" in
kwok)
	mapfile -t tags < <(awk '/^FROM / {print $2}' pkg/svc/provisioner/cluster/kwok/Dockerfile.controlplane)
	[[ ${#tags[@]} == 6 ]] || fail "Expected all six KWOK control plane images"
	load_bundle "$directory/kwok-control-plane.tar" "${tags[@]}"
	exit 0
	;;
distribution)
	[[ ! -e $directory/kwok-control-plane.tar ]] || fail "Unexpected KWOK bundle"
	;;
*) fail "Unknown image bundle" ;;
esac

refs=()
for node in k3s kind talos; do
	manager=$node
	[[ $node != k3s ]] || manager=k3d
	dockerfile="pkg/fsutil/configmanager/$manager/Dockerfile"
	ref=$(awk '/^FROM / {i=2; while ($i ~ /^--/) i++; print $i; exit}' "$dockerfile")
	[[ $ref =~ :[^/@:]+@sha256:[0-9a-f]{64}$ ]] || fail "Expected a tagged and pinned image in $dockerfile"
	refs+=("$ref")
	tag=${ref%@*}
	# Match Docker Hub's implicit host and library namespace in save-images.
	if [[ $tag != */* ]]; then
		tag="docker.io/library/$tag"
	elif [[ ${tag%%/*} != *.* && ${tag%%/*} != *:* && ${tag%%/*} != localhost ]]; then
		tag="docker.io/$tag"
	fi
	load_bundle "$directory/$node-node.tar" "$tag"
done

# OCI load can lose the registry digest mapping. A pull is allowed to
# restore that mapping only for the exact config already loaded above.
for i in "${!refs[@]}"; do
	ref=${refs[i]}
	if ! id=$(docker image inspect --format '{{.Id}}' "$ref" 2>/dev/null); then
		docker pull "$ref" --quiet || fail "Digest registration failed for $ref"
		id=$(docker image inspect --format '{{.Id}}' "$ref") || fail "Digest still missing: $ref"
	fi
	matches_config "$id" "${configs[i]}" "${manifests[i]}" ||
		fail "Digest does not resolve to the loaded image: $ref"
	echo "Verified loaded digest: $ref"
done
