#!/usr/bin/env bash
# Checks that save-images.sh never leaves an archive that lacks a part of an image.
set -euo pipefail

script="$(cd "$(dirname "$0")" && pwd)/save-images.sh"
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

fail() {
	echo "FAIL: $1" >&2
	exit 1
}

# archive <name> <image listed> <blob present>...: an archive as docker save writes it.
archive() {
	local name=$1 image=$2 dir="$work/$1"
	shift 2
	mkdir -p "$dir/blobs/sha256"
	printf '[{"Config":"blobs/sha256/config","RepoTags":["%s"],"Layers":["blobs/sha256/one","blobs/sha256/two"]}]' \
		"$image" >"$dir/manifest.json"
	local blob
	for blob in "$@"; do : >"$dir/blobs/sha256/$blob"; done
	(cd "$dir" && tar -cf "$work/$name.tar" manifest.json blobs)
}
archive whole registry.example/app:1 config one two
archive hub app:1 config one two
archive no-config registry.example/app:1 one two
archive no-layer registry.example/app:1 config one
archive other registry.example/other:1 config one two

# The docker stub saves $FIRST, and $SECOND once an image has been pulled.
mkdir "$work/bin"
cat >"$work/bin/docker" <<'STUB'
#!/usr/bin/env bash
case "$1" in
pull) echo "$3" >>"$PULLED" ;;
save)
	source=$FIRST
	[[ -s "$PULLED" ]] && source=$SECOND
	for target; do :; done
	cp "$source" "$target"
	;;
esac
STUB
chmod +x "$work/bin/docker"

# run <first> <second> <image>: sets status, and records the pulls.
run() {
	export PULLED="$work/pulled" FIRST="$work/$1.tar" SECOND="$work/$2.tar"
	: >"$PULLED"
	rm -f "$work/out.tar"
	status=0
	PATH="$work/bin:$PATH" bash "$script" "$work/out.tar" "$3" >/dev/null 2>&1 || status=$?
}

run whole whole registry.example/app:1
[[ $status == 0 && -f "$work/out.tar" && ! -s "$PULLED" ]] || fail 'a complete image is saved without a pull'
run hub hub docker.io/library/app:1
[[ $status == 0 && ! -s "$PULLED" ]] || fail 'a Docker Hub image is found under its short name'
for broken in no-config no-layer other; do
	run "$broken" whole registry.example/app:1
	[[ $status == 0 && "$(cat "$PULLED")" == registry.example/app:1 ]] || fail "$broken is repaired by a pull"
	cmp -s "$work/out.tar" "$work/whole.tar" || fail "$broken is replaced by the complete archive"
	run "$broken" "$broken" registry.example/app:1
	[[ $status == 1 && ! -e "$work/out.tar" ]] || fail "$broken must not be published"
done
echo "PASS: only complete image archives are published"
