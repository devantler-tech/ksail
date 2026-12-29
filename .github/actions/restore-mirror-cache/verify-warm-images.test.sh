#!/usr/bin/env bash
# Real OCI metadata, disposable image state and no daemon or registry access.
set -euo pipefail

action_dir=$(cd "$(dirname "$0")" && pwd)
root=$(cd "$action_dir/../../.." && pwd)
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
cd "$work"
mkdir bin nodes
export PATH="$work/bin:$PATH"
export RUNNER_OS=Linux RUNNER_ARCH=X64 SERVER_PLATFORM=linux/amd64 DOCKER_DEFAULT_PLATFORM=
export IMAGE_ARCH=amd64

# Keep the fixture independent of which tags Dependabot last updated.
for manager in k3d kind talos; do
	dir=pkg/fsutil/configmanager/$manager
	mkdir -p "$dir"
	cp "$root/$dir/Dockerfile" "$dir/"
done
kwok=pkg/svc/provisioner/cluster/kwok/Dockerfile.controlplane
mkdir -p "$(dirname "$kwok")"
cp "$root/$kwok" "$kwok"

# The simulated load registers only the tags carried in this archive.
# A pull can restore even an image that did not come from the archive.
cat >bin/docker <<'SH'
#!/usr/bin/env bash
set -euo pipefail
case $1 in
version)
	[[ $2 == --format && $3 == '{{.Server.Os}}/{{.Server.Arch}}' ]] || exit 94
	echo "$SERVER_PLATFORM"
	;;
load)
	[[ $MODE != load-failed ]] || exit 1
	while read -r tag id manifest; do
		[[ $MODE != pull-only ]] || continue
		[[ $MODE != missing-kwok || $tag != */kubectl:* ]] || continue
		[[ $MODE != wrong-local ]] || id=wrong
		echo "$tag $id $manifest" >>loaded
	done <"$3.tags"
	;;
image)
	if [[ $2 == save ]]; then
		[[ $3 == --platform && ( $4 == linux/amd64 || $4 == linux/arm64 ) && $5 == sha256:* ]] || exit 98
		config=$(awk -v id="$5" '$3==id {print $2; found=1} END {exit !found}' exports)
		# The other platform exists too, with its own image config.
		[[ $4 == "linux/$IMAGE_ARCH" ]] || config=other
		[[ $MODE != containerd-wrong ]] || config=wrong
		printf '[{"Config":"blobs/sha256/%s"}]' "${config#sha256:}" >manifest.json
		tar -cf - manifest.json
		exit
	fi
	[[ $2 == inspect && $3 == --format && $4 == '{{.Id}}' ]] || exit 97
	key=${5%@*}
	if [[ $key != */* ]]; then key=docker.io/library/$key; elif [[ $key != *.*/* ]]; then key=docker.io/$key; fi
	if [[ $5 == *@* ]]; then
		if [[ $MODE != present && $MODE != containerd-present && $MODE != wrong-existing ]]; then
			grep -Fxq -- "$5" pulled || exit 1
			[[ $MODE != unresolved ]] || exit 1
		fi
		if [[ $MODE == wrong-pull || $MODE == wrong-existing ]]; then echo wrong; exit 0; fi
	fi
	read -r _ config manifest < <(awk -v key="$key" '$1==key' loaded)
	if [[ $MODE == containerd* && $5 == *@* ]]; then
		echo "$key $config ${5##*@}" >>exports
		echo "${5##*@}"
	elif [[ $MODE == containerd* ]]; then
		echo "$manifest"
	else
		echo "$config"
	fi
	;;
pull)
	[[ $2 == *@sha256:* && $3 == --quiet ]] || exit 96
	echo "$2" >>pulled
	[[ $MODE != refused ]]
	;;
*) exit 95 ;;
esac
SH
chmod +x bin/docker

blob() {
	local file=$1 digest
	digest=$(shasum -a 256 <"$file" | cut -d' ' -f1)
	mv "$file" "layout/blobs/sha256/$digest"
	echo "sha256:$digest"
}

archive() {
	local out=$1 tag config manifest
	shift
	mkdir -p layout/blobs/sha256
	: >"$out.tags"
	: >descriptors
	for tag in "$@"; do
		printf '{"fixture":"%s","os":"linux","architecture":"%s"}' "$tag" "$IMAGE_ARCH" >config
		config=$(blob config)
		printf '{"config":{"digest":"%s"}}' "$config" >manifest
		manifest=$(blob manifest)
		printf '{"digest":"%s","annotations":{"io.containerd.image.name":"%s"}}\n' "$manifest" "$tag" >>descriptors
		echo "$tag $config $manifest" >>"$out.tags"
	done
	jq -s '{manifests:.}' descriptors >layout/index.json
	tar -cf "$out" -C layout .
	rm -rf layout
}

trial() {
	local result=$1 bundle=$2 mode=$3 pulls=$4
	: >loaded
	: >pulled
	: >exports
	if MODE="$mode" bash "$action_dir/verify-warm-images.sh" "$bundle" nodes >log 2>&1; then
		[[ $result == pass ]] || {
			cat log >&2
			echo "Unexpected success: $mode" >&2
			exit 1
		}
	else
		if [[ $result != fail ]] || ! grep -Fq '::error::' log; then
			cat log >&2
			echo "Unexpected error: $mode" >&2
			exit 1
		fi
	fi
	[[ $(wc -l <pulled) -eq $pulls ]] || {
		echo "Wrong pull count: $mode" >&2
		exit 1
	}
}

distribution() {
	local node manager tag
	for node in "$@"; do
		manager=$node
		[[ $node != k3s ]] || manager=k3d
		tag=$(awk '/^FROM / {print $2;exit}' "pkg/fsutil/configmanager/$manager/Dockerfile")
		tag=${tag%@*}
		[[ $tag == *.*/* ]] || tag="docker.io/$tag"
		archive "nodes/$node-node.tar" "$tag"
	done
}

# A local multi-platform index can already contain the archived child.
# That child must belong to this daemon before any digest pull is allowed.
IMAGE_ARCH=arm64
distribution k3s kind talos
trial fail distribution containerd-present 0
grep -Fq 'Archive platform mismatch' log
trial fail distribution present 0
grep -Fq 'Archive platform mismatch' log
trial fail distribution registered 0
SERVER_PLATFORM=linux/arm64 RUNNER_ARCH=ARM64 trial pass distribution containerd-present 0
SERVER_PLATFORM=linux/arm64 RUNNER_ARCH=ARM64 trial pass distribution present 0

IMAGE_ARCH=amd64
distribution k3s kind talos
# Even a mismatch in the last archive must fail before the first pull.
IMAGE_ARCH=arm64 distribution talos
trial fail distribution containerd 0
grep -Fq 'Archive platform mismatch' log
distribution talos
RUNNER_ARCH=ARM64 trial fail distribution present 0
DOCKER_DEFAULT_PLATFORM=linux/arm64 trial fail distribution containerd-present 0
SERVER_PLATFORM=unknown trial fail distribution present 0
trial pass distribution present 0
trial pass distribution registered 3
trial pass distribution containerd 3
trial fail distribution containerd-wrong 1
trial fail distribution refused 1
trial fail distribution unresolved 1
trial fail distribution wrong-existing 0
trial fail distribution wrong-pull 1
trial fail distribution load-failed 0
trial fail distribution pull-only 0
trial fail distribution wrong-local 0
trial fail kwok missing 0
rm nodes/talos-node.tar
trial fail distribution incomplete 0
archive nodes/talos-node.tar ghcr.io/example/unrelated:v1
trial fail distribution wrong-archive 0
grep -Fq 'Missing or duplicate archive tag:' log
echo 'FROM example:latest' >pkg/fsutil/configmanager/k3d/Dockerfile
trial fail distribution no-digest 0

mapfile -t tags < <(awk '/^FROM / {print $2}' "$kwok")
IMAGE_ARCH=arm64
archive nodes/kwok-control-plane.tar "${tags[@]}"
trial fail kwok present 0
grep -Fq 'Archive platform mismatch' log
trial fail kwok containerd 0
SERVER_PLATFORM=linux/arm64 RUNNER_ARCH=ARM64 trial pass kwok present 0
IMAGE_ARCH=amd64
archive nodes/kwok-control-plane.tar "${tags[@]}"
trial pass kwok present 0
trial pass kwok containerd 0
[[ $(wc -l <loaded) -eq 6 ]]
trial fail kwok missing-kwok 0
grep -Fq 'Missing loaded tag:' log
trial fail distribution mixed 0
archive nodes/kwok-control-plane.tar "${tags[@]:0:5}"
trial fail kwok incomplete 0
echo 'PASS: warm node archives match loaded tags and digest mappings'
