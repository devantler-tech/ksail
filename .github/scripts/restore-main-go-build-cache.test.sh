#!/usr/bin/env bash
# Runs the script against a stand-in for GitHub's artifact list.
set -euo pipefail

script="$(cd "$(dirname "$0")" && pwd)/restore-main-go-build-cache.sh"
work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT
export WORK="$work" RUNNER_TEMP="$work/tmp" GITHUB_REPOSITORY=example/ksail
mkdir -p "$work/bin" "$work/tmp" "$work/source"
cat >"$work/bin/gh" <<'STUB'
#!/usr/bin/env bash
[[ -z "${GH_FAILS:-}" ]] || exit 1
if [[ "$2" == */zip ]]; then
	printf '%s\n' "$2" >"$WORK/downloaded"
	cat "$WORK/cache.zip"
elif [[ "$2" == */actions/runs/* ]]; then
	jq -n --arg event "${EVENT:-push}" '{event: $event}' | jq -r "$4"
elif [[ "$2" == */compare/main...* ]]; then
	jq -n --arg status "${POSITION:-behind}" '{status: $status}' | jq -r "$4"
else
	jq -r "$4" "$WORK/artifacts.json"
fi
STUB
# shellcheck disable=SC2016 # the stand-in expands it
printf '#!/usr/bin/env bash\necho "$WORK/gocache"\n' >"$work/bin/go"
printf '#!/usr/bin/env bash\nshift\nexec "$@"\n' >"$work/bin/timeout"
chmod +x "$work/bin/"*
export PATH="$work/bin:$PATH"

fail() {
	echo "FAIL: $*" >&2
	exit 1
}

artifact() { # id created branch head-repository expired
	jq -n --argjson id "$1" --arg created "$2" --arg branch "$3" --argjson head "$4" --argjson expired "$5" \
		'{id: $id, created_at: $created, expired: $expired,
			workflow_run: {id: ($id + 100), head_sha: ("a" * 40), head_branch: $branch,
				head_repository_id: $head, repository_id: 1}}'
}

run() {
	rm -rf "$work/gocache" "$work/downloaded"
	bash "$script"
}

echo compiled >"$work/source/entry"
tar -C "$work/source" -cf - . | zstd -q -o "$work/go-build-cache.tar.zst"
(cd "$work" && zip -q cache.zip go-build-cache.tar.zst)

{
	artifact 1 2026-01-01T00:00:00Z main 1 false
	artifact 2 2026-01-02T00:00:00Z main 1 false
	artifact 3 2026-01-03T00:00:00Z main 2 false    # a fork's main
	artifact 4 2026-01-04T00:00:00Z feature 1 false # a pull request
	artifact 5 2026-01-05T00:00:00Z main 1 true     # expired
} | jq -s '{artifacts: .}' >"$work/artifacts.json"
run >/dev/null
[[ "$(cat "$work/downloaded")" == */artifacts/2/zip ]] || fail "did not pick the newest cache from main"
[[ "$(cat "$work/gocache/entry")" == compiled ]] || fail "the cache was not unpacked"

POSITION=identical run >/dev/null
[[ -e "$work/gocache/entry" ]] || fail "refused a cache from main's newest commit"
[[ "$(EVENT=pull_request run)" == *"Building everything"* && ! -e "$work/downloaded" ]] ||
	fail "accepted a cache from a pull request that starts at main"
for position in ahead diverged; do
	[[ "$(POSITION=$position run)" == *"Building everything"* && ! -e "$work/downloaded" ]] ||
		fail "accepted a cache from a commit that is not on main ($position)"
done

{
	artifact 3 2026-01-03T00:00:00Z main 2 false
	artifact 4 2026-01-04T00:00:00Z feature 1 false
} | jq -s '{artifacts: .}' >"$work/artifacts.json"
[[ "$(run)" == *"Building everything"* && ! -e "$work/downloaded" ]] || fail "accepted a cache from elsewhere"

[[ "$(GH_FAILS=1 run 2>/dev/null)" == *"Building everything"* ]] || fail "an API error was not tolerated"

artifact 2 2026-01-02T00:00:00Z main 1 false | jq -s '{artifacts: .}' >"$work/artifacts.json"
echo damaged >"$work/cache.zip"
[[ "$(run 2>/dev/null)" == *"Building everything"* ]] || fail "a damaged cache was not tolerated"
[[ -z "$(ls -A "$work/tmp")" ]] || fail "temporary files were left behind"
echo "restore-main-go-build-cache: all cases passed"
