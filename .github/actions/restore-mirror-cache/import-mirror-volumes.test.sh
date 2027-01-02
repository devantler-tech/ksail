#!/usr/bin/env bash
# Exercise mirror import scheduling and failure handling without a Docker daemon.
set -euo pipefail

action_dir=$(CDPATH='' cd -- "$(dirname -- "$0")" && pwd -P)
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
cache="$work/mirror cache"
mkdir "$work/bin" "$cache"
export PATH="$work/bin:$PATH" CACHE_DIR="$cache"

cat >"$work/bin/docker" <<'SH'
#!/usr/bin/env bash
set -euo pipefail

stub_error() {
	printf '%s\n' "$*" >>"$DOCKER_STATE/stub-errors"
	exit 98
}

await_marker() {
	local marker=$1 deadline=$((SECONDS + 10))
	until [[ -f $DOCKER_STATE/$marker ]]; do
		((SECONDS < deadline)) || stub_error "Timed out waiting for $marker"
		sleep 0.05
	done
}

case "$1:${2-}" in
volume:create)
	[[ $# -eq 3 ]] || stub_error "Unexpected volume create: $*"
	mkdir "$DOCKER_STATE/volumes/$3" || stub_error "Could not create volume $3"
	;;
volume:rm)
	[[ $# -eq 4 && $3 == -f && $4 == ecr-public.aws.com ]] || stub_error "Unexpected volume removal: $*"
	rmdir "$DOCKER_STATE/volumes/$4" || stub_error "Could not remove volume $4"
	;;
run:--rm)
	[[ $# -ge 6 && $3 == -v && $4 == *:/volume && $5 == -v && $6 == "$CACHE_DIR:/backup:ro" ]] ||
		stub_error "Unexpected container mounts: $*"
	registry=${4%:/volume}
	[[ -d $DOCKER_STATE/volumes/$registry && -f $CACHE_DIR/$registry.tar ]] ||
		stub_error "Missing volume or archive for $registry"

	# GHCR cannot complete until Docker Hub starts. Docker Hub stays blocked
	# while the other imports reach their last expected archive.
	if [[ $registry == docker.io ]]; then
		: >"$DOCKER_STATE/docker-hub-started"
		await_marker foreground-reached-last
	else
		printf '%s\n' "$registry" >>"$DOCKER_STATE/foreground-imports"
		await_marker docker-hub-started
		if [[ $registry == "$LAST_FOREGROUND" ]]; then
			: >"$DOCKER_STATE/foreground-reached-last"
		fi
	fi

	: >"$DOCKER_STATE/finished/$registry"
	[[ " $FAIL_TAR " != *" $registry "* ]]
	;;
*) stub_error "Unexpected docker command: $*" ;;
esac
SH
chmod +x "$work/bin/docker"

all_foreground=(ghcr.io quay.io registry.k8s.io ecr-public.aws.com)
for registry in docker.io "${all_foreground[@]}"; do
	: >"$cache/$registry.tar"
done

fail() {
	cat "$state/log" >&2
	printf 'FAIL (%s): %s\n' "$scenario" "$1" >&2
	exit 1
}

run_case() {
	scenario=$1
	local artifact_ids=$2 failed_tars=$3 expected_status=$4 status=0
	shift 4
	state="$work/$scenario"
	mkdir -p "$state/volumes" "$state/finished"
	ARTIFACT_IDS="$artifact_ids" DOCKER_STATE="$state" FAIL_TAR="$failed_tars" LAST_FOREGROUND="${!#}" \
		bash "$action_dir/import-mirror-volumes.sh" "$cache" >"$state/log" 2>&1 || status=$?

	[[ ! -s $state/stub-errors ]] || fail "$(cat "$state/stub-errors")"
	[[ $status -eq $expected_status ]] || fail "Expected status $expected_status, got $status"
	[[ -f $state/finished/docker.io ]] || fail 'The importer returned before Docker Hub finished'
	[[ $(cat "$state/foreground-imports") == "$(printf '%s\n' "$@")" ]] || fail 'Unexpected foreground import order'
}

producer_ids=1,2,3,4
run_case producer-success "$producer_ids" '' 0 "${all_foreground[@]}"
[[ -d $state/volumes/ecr-public.aws.com ]] || fail 'A successful ECR import must keep its volume'

# Even when every foreground import succeeds, a failed producer import in
# the background must fail the action.
run_case producer-docker-hub-failure "$producer_ids" docker.io 1 "${all_foreground[@]}"
run_case producer-ghcr-failure "$producer_ids" ghcr.io 1 ghcr.io

# ECR Public needs a usable archive even for independent cache callers.
run_case fallback-ecr-failure '' ecr-public.aws.com 1 "${all_foreground[@]}"
[[ ! -e $state/volumes/ecr-public.aws.com ]] || fail 'A failed ECR import must remove its volume'

rm "$cache/quay.io.tar"
run_case fallback-with-optional-failures '' 'docker.io ghcr.io' 0 ghcr.io registry.k8s.io ecr-public.aws.com
[[ ! -e $state/volumes/quay.io ]] || fail 'The importer must skip a missing archive'

echo 'PASS: mirror import overlaps Docker Hub, joins both imports, and preserves failure handling'
