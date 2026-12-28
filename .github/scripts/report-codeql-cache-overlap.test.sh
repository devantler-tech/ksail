#!/usr/bin/env bash
set -euo pipefail

script_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
run_started=2026-12-28T10:00:00Z

fixture="$(jq -cn '
  def entry($id; $key; $ref; $size; $created):
    {id: $id, key: $key, ref: $ref, size_in_bytes: $size, created_at: $created};
  def go_cache($digit): "codeql-dependencies-1-Linux-go-" + ($digit * 64);
  [
    {total_count: 5, actions_caches: [
      entry(1; go_cache("1"); "refs/heads/main"; 100; "2026-12-27T14:00:00Z"),
      entry(2; go_cache("2"); "refs/heads/main"; 200; "2026-12-28T08:00:00Z")
    ]},
    {total_count: 5, actions_caches: [
      entry(3; go_cache("3"); "refs/heads/main"; 500; "2026-12-28T10:08:00.123Z"),
      entry(4; go_cache("4"); "refs/pull/42/merge"; 999; "2026-12-28T10:22:00Z"),
      entry(5; "go-build-v1-Linux-coverage"; "refs/heads/main"; 333; "2026-12-28T10:24:00Z")
    ]}
  ]
')"

report="$(bash "$script_dir/report-codeql-cache-overlap.sh" "$run_started" <<< "$fixture")"
grep -Fx -- '- Newest cache size: 500 bytes' <<< "$report"
grep -Fx -- '- Older caches: 2, 300 bytes' <<< "$report"

report="$(bash "$script_dir/report-codeql-cache-overlap.sh" 2026-12-28T10:10:00Z <<< "$fixture")"
grep -Fx 'No new main-branch Go CodeQL dependency cache appeared during this run.' <<< "$report"

for filter in '.[0:1]' '.[1].actions_caches[0].id = 1' \
  '.[0].actions_caches[1].created_at = "2026-12-28T10:08:00.999Z"'; do
  invalid="$(jq -c "$filter" <<< "$fixture")"
  if bash "$script_dir/report-codeql-cache-overlap.sh" "$run_started" <<< "$invalid" 2>/dev/null; then
    echo "expected rejection of cache fixture: $filter" >&2
    exit 1
  fi
done
