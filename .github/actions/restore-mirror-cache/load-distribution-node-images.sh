#!/usr/bin/env bash
# Warm the host Docker daemon for ordinary jobs, with provisioner fallback.
set -euo pipefail

directory=${1:?image directory required}
distribution=${2:-}
case "$distribution" in
K3s) managers=(k3d) ;;
Vanilla) managers=(kind) ;;
Talos) managers=(talos) ;;
'' | VCluster) managers=(k3d kind talos) ;;
KWOK)
	echo 'KWOK jobs create no distribution nodes'
	exit 0
	;;
*)
	printf 'Unknown host distribution: %q\n' "$distribution" >&2
	exit 2
	;;
esac

if [[ -f $directory/kwok-control-plane.tar ]]; then
	echo 'KWOK jobs create no distribution nodes'
	exit 0
fi

for manager in "${managers[@]}"; do
	name="$manager-node"
	[[ $manager != k3d ]] || name=k3s-node
	archive="$directory/$name.tar"
	if [[ ! -f $archive ]]; then
		echo "⚠️ $name.tar not found — provisioner will pull from upstream registry"
	elif docker load -i "$archive"; then
		echo "✅ $name image pre-loaded"
	else
		echo "⚠️ Failed to load $name.tar — provisioner will pull from upstream registry"
	fi
done

# Docker load restores tags. Verify and, when needed, register the exact
# references the provisioners use. A pull can reuse the loaded layers.
for manager in "${managers[@]}"; do
	dockerfile="pkg/fsutil/configmanager/$manager/Dockerfile"
	if [[ ! -f $dockerfile ]]; then
		echo "⚠️ Expected Dockerfile not found: $dockerfile"
		continue
	fi
	if ! image_ref=$(awk '$1 == "FROM" {i=2; while ($i ~ /^--/) i++; print $i; exit}' "$dockerfile") || [[ -z $image_ref ]]; then
		echo "⚠️ No image reference found in $dockerfile"
		continue
	fi
	if [[ $image_ref != *@* ]]; then
		echo "✅ Tag-only reference, no digest verification needed: $image_ref"
		continue
	fi
	if docker image inspect "$image_ref" >/dev/null 2>&1; then
		echo "✅ Exact digest reference available: $image_ref"
		continue
	fi

	echo "ℹ️ Digest reference missing after docker load: $image_ref"
	echo '   Re-pulling to register digest mapping...'
	if ! docker pull "$image_ref" --quiet; then
		echo "⚠️ Failed to re-pull digest reference: $image_ref"
	elif docker image inspect "$image_ref" >/dev/null 2>&1; then
		echo "✅ Digest reference registered: $image_ref"
		continue
	else
		echo "⚠️ Pull succeeded but digest still not resolvable: $image_ref"
	fi
	echo '   Provisioner will attempt its own pull at cluster creation time.'
done
