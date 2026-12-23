#!/usr/bin/env bash
# Runs the script with stand-ins for df, sudo and docker, so nothing on this machine is removed.
set -euo pipefail

script="$(cd "$(dirname "$0")" && pwd)/free-disk-space-early.sh"
work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT
export WORK="$work"
mkdir "$work/bin"
cat >"$work/bin/df" <<'STUB'
#!/usr/bin/env bash
[[ "$FREE" != unknown ]] || exit 1
printf 'Avail\n %sG\n' "$FREE"
STUB
cat >"$work/bin/sudo" <<'STUB'
#!/usr/bin/env bash
while [[ -e "$WORK/hold" ]]; do sleep 0.1; done
echo removed >>"$WORK/log"
STUB
cat >"$work/bin/docker" <<'STUB'
#!/usr/bin/env bash
echo pruned >>"$WORK/log"
STUB
chmod +x "$work/bin/"*
export PATH="$work/bin:$PATH"

fail() {
	echo "FAIL: $*" >&2
	exit 1
}

for free in 86 64; do
	: >"$work/log"
	touch "$work/hold"
	# Reading the output through a pipe also proves that the background process released it.
	output="$(FREE="$free" DOCKER_PRUNE=true bash "$script")"
	[[ "$output" == *"in the background"* ]] || fail "${free}G did not continue in the background"
	[[ "$(cat "$work/log")" == pruned ]] || fail "${free}G: Docker was not pruned first"
	rm "$work/hold"
	for _ in {1..50}; do
		! grep -q removed "$work/log" || break
		sleep 0.1
	done
	[[ "$(cat "$work/log")" == $'pruned\nremoved' ]] || fail "${free}G: the removal did not run once"
done

for free in 63 5; do
	: >"$work/log"
	FREE="$free" DOCKER_PRUNE=true bash "$script" >/dev/null
	[[ "$(sort "$work/log")" == $'pruned\nremoved' ]] || fail "${free}G did not wait for the removal"
done

# The cleanup itself also reads the free space, so an unreadable disk fails there as it did before.
: >"$work/log"
! FREE=unknown bash "$script" >/dev/null 2>&1 || fail "an unreadable disk was accepted"

: >"$work/log"
FREE=86 bash "$script" >/dev/null
sleep 0.5
[[ "$(cat "$work/log")" == removed ]] || fail "Docker was pruned without being asked to"
echo "free-disk-space-early: all cases passed"
