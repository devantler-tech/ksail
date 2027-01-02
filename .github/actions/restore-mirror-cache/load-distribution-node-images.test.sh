#!/usr/bin/env bash
# Check ordinary node image restores without a Docker daemon or registry.
set -euo pipefail

action_dir=$(CDPATH='' cd -- "$(dirname -- "$0")" && pwd -P)
work=$(mktemp -d)
trap 'rm -r -- "$work"' EXIT
cd "$work"
images="$work/node images"
mkdir -- bin "$images"
export PATH="$work/bin:$PATH" FIXTURE="$work" TEST_IMAGE_DIR="$images"

cat >bin/docker <<'SH'
#!/usr/bin/env bash
set -euo pipefail

unexpected() {
	printf '%s\n' "$*" >>"$FIXTURE/unexpected"
	exit 98
}

case "${1-}:${2-}" in
load:-i)
	[[ $# -eq 3 && $3 == "$TEST_IMAGE_DIR/"*.tar && -f $3 ]] || unexpected "$@"
	printf 'load %s\n' "${3##*/}" >>"$FIXTURE/calls"
	[[ $MODE != load-failed ]]
	;;
image:inspect)
	[[ $# -eq 3 && $3 == *@sha256:* ]] || unexpected "$@"
	printf 'inspect %s\n' "$3" >>"$FIXTURE/calls"
	[[ $MODE == present ]] || { [[ $MODE == register ]] && grep -Fxq -- "$3" "$FIXTURE/pulled"; }
	;;
pull:*)
	[[ $# -eq 3 && $2 == *@sha256:* && $3 == --quiet ]] || unexpected "$@"
	printf 'pull %s\n' "$2" >>"$FIXTURE/calls"
	[[ $MODE != pull-failed ]] || exit 1
	printf '%s\n' "$2" >>"$FIXTURE/pulled"
	;;
*) unexpected "$@" ;;
esac
SH
chmod +x bin/docker

for manager in k3d kind talos; do
	mkdir -p "pkg/fsutil/configmanager/$manager"
done
k3s_ref="rancher/k3s:v1@sha256:$(printf '%064d' 1)"
kind_ref="kindest/node:v1@sha256:$(printf '%064d' 2)"
talos_ref="ghcr.io/example/talos:v1@sha256:$(printf '%064d' 3)"
printf 'FROM %s\n' "$k3s_ref" >pkg/fsutil/configmanager/k3d/Dockerfile
printf 'FROM %s\n' "$kind_ref" >pkg/fsutil/configmanager/kind/Dockerfile
printf "FROM --platform=\$BUILDPLATFORM %s AS node\nFROM example/helper:v1\n" "$talos_ref" >pkg/fsutil/configmanager/talos/Dockerfile
touch -- "$images"/{k3s,kind,talos}-node.tar

fail() {
	cat output >&2
	printf 'FAIL (%s): %s\n' "$scenario" "$1" >&2
	exit 1
}

run_case() {
	scenario=$1
	local mode=$2 expected_status=$3 status=0
	shift 3
	: >calls
	: >pulled
	: >unexpected
	MODE="$mode" bash "$action_dir/load-distribution-node-images.sh" "$images" "$@" >output 2>&1 || status=$?
	[[ $status -eq $expected_status ]] || fail "Expected status $expected_status, got $status"
	[[ ! -s unexpected ]] || fail "Unexpected Docker command: $(cat unexpected)"
}

assert_calls() {
	diff -u <(
		if (($# > 0)); then
			printf '%s\n' "$@"
		fi
	) calls || fail 'Unexpected Docker calls'
}

run_case selected-talos present 0 Talos
assert_calls 'load talos-node.tar' "inspect $talos_ref"

run_case selected-talos-repull register 0 Talos
assert_calls 'load talos-node.tar' "inspect $talos_ref" "pull $talos_ref" "inspect $talos_ref"
grep -Fq 'Digest reference registered:' output || fail 'The registered digest was not reported'

run_case selected-k3s present 0 K3s
assert_calls 'load k3s-node.tar' "inspect $k3s_ref"

run_case selected-vanilla present 0 Vanilla
assert_calls 'load kind-node.tar' "inspect $kind_ref"

all_calls=('load k3s-node.tar' 'load kind-node.tar' 'load talos-node.tar' "inspect $k3s_ref" "inspect $kind_ref" "inspect $talos_ref")
run_case default present 0
assert_calls "${all_calls[@]}"

run_case empty-selection present 0 ''
assert_calls "${all_calls[@]}"

run_case vcluster present 0 VCluster
assert_calls "${all_calls[@]}"

run_case kwok-selection present 0 KWOK
assert_calls

touch -- "$images/kwok-control-plane.tar"
run_case kwok-archive present 0
assert_calls

run_case unknown-distribution present 2 Unrecognized
assert_calls
grep -Fq 'Unknown host distribution: Unrecognized' output || fail 'The refusal did not identify the distribution'
rm -- "$images/kwok-control-plane.tar"

run_case failed-load load-failed 0 Talos
assert_calls 'load talos-node.tar' "inspect $talos_ref" "pull $talos_ref" "inspect $talos_ref"
grep -Fq 'Failed to load talos-node.tar' output || fail 'The failed load was not reported'
grep -Fq 'Pull succeeded but digest still not resolvable' output || fail 'The unresolved digest was not reported'
grep -Fq 'Provisioner will attempt its own pull' output || fail 'The provisioner fallback was not reported'

rm -- "$images/talos-node.tar"
run_case missing-archive pull-failed 0 Talos
assert_calls "inspect $talos_ref" "pull $talos_ref"
grep -Fq 'talos-node.tar not found' output || fail 'The missing archive was not reported'
grep -Fq 'Failed to re-pull digest reference:' output || fail 'The failed pull was not reported'
grep -Fq 'Provisioner will attempt its own pull' output || fail 'The provisioner fallback was not reported'

echo 'PASS: selected node images, exact digest registration, compatibility and provisioner fallbacks'
