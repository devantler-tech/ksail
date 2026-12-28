#!/usr/bin/env bash
# Report superseded main-branch Go CodeQL dependency caches. Reads a complete,
# paginated Actions cache response on stdin and takes the run's start in UTC.
set -euo pipefail

if [[ $# != 1 ]]; then
  echo "usage: report-codeql-cache-overlap.sh RUN_STARTED_AT < cache-pages.json" >&2
  exit 2
fi

jq -ers --arg started "$1" '
  def epoch: sub("\\.[0-9]+Z$"; "Z") | fromdateiso8601;
  def valid_entry:
    (.id | type == "number" and . > 0 and . == floor)
    and (.ref | type == "string")
    and (.key | type == "string")
    and (.size_in_bytes | type == "number" and . >= 0);
  ($started | epoch) as $run_started
  | if length != 1 or (.[0] | type) != "array" or (.[0] | length) == 0 then
      error("expected complete cache pages")
    else .[0] end
  | .[0].total_count as $total
  | if ($total | type != "number" or . < 0 or . != floor)
      or any(.[]; .total_count != $total or (.actions_caches | type) != "array") then
      error("invalid cache page")
    else [.[].actions_caches[]] end
  | if length != $total or any(.[]; valid_entry | not)
      or ([.[].id] | unique | length) != $total then
      error("incomplete or inconsistent cache inventory")
    else . end
  | map(select(.ref == "refs/heads/main" and
      (.key | test("^codeql-dependencies-1-Linux-go-[0-9a-f]{64}$")))
      | . + {created: (.created_at | epoch)})
  | sort_by(.created)
  | if length == 0 or .[-1].created < $run_started then
      "No new main-branch Go CodeQL dependency cache appeared during this run."
    else
      .[-1] as $newest
      | if ([.[] | select(.created == $newest.created)] | length) != 1 then
          error("ambiguous newest Go CodeQL dependency cache")
        else .[:-1] end
      | "Go CodeQL cache overlap on main",
        "",
        "- Newest cache size: \($newest.size_in_bytes) bytes",
        "- Older caches: \(length), \(map(.size_in_bytes) | add // 0) bytes"
    end
'
