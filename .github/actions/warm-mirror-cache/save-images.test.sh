#!/usr/bin/env bash
# Checks what save-images.sh copies, how it names the images, and that a failed copy leaves no
# archive.
set -euo pipefail

script="$(cd "$(dirname "$0")" && pwd)/save-images.sh"
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

fail() {
	echo "FAIL: $1" >&2
	exit 1
}

# The skopeo stub adds the image to the layout's index, as skopeo does, and refuses "missing".
mkdir "$work/bin"
cat >"$work/bin/skopeo" <<'STUB'
#!/usr/bin/env bash
source=${*: -2:1} target=${*: -1}
if [[ $source == *@* ]]; then
	[[ " $* " == *" --preserve-digests "* ]] || exit 98
else
	[[ " $* " != *" --preserve-digests "* ]] || exit 99
fi
echo "$source" >>"$COPIED"
[[ "$source" != *missing* ]] || exit 1
target=${target#oci:}
layout=${target%%:*} name=${target#*:}
[[ -f "$layout/index.json" ]] || echo '{"manifests":[]}' >"$layout/index.json"
index=$(jq --arg name "$name" \
	'.manifests += [{annotations: {"org.opencontainers.image.ref.name": $name}}]' "$layout/index.json")
echo "$index" >"$layout/index.json"
STUB
chmod +x "$work/bin/skopeo"
export COPIED="$work/copied" PATH="$work/bin:$PATH"

bash "$script" "$work/out.tar" registry.example/app:1 registry.example:5000/team/node:v2@sha256:abc
[[ "$(cat "$COPIED")" == $'docker://registry.example/app:1\ndocker://registry.example:5000/team/node@sha256:abc' ]] ||
	fail "unexpected copies: $(cat "$COPIED")"
names=$(tar -xOf "$work/out.tar" ./index.json | jq -r '.manifests[].annotations["io.containerd.image.name"]')
[[ "$names" == $'registry.example/app:1\nregistry.example:5000/team/node:v2' ]] || fail "unexpected names: $names"

if bash "$script" "$work/out.tar" registry.example/app:1 registry.example/missing:1; then
	fail 'a failed copy must fail the script'
fi
[[ ! -e "$work/out.tar" ]] || fail 'a failed copy must leave no archive'
echo "PASS: images are archived whole and under their tags"
