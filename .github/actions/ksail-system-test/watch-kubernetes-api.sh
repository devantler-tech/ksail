#!/usr/bin/env bash
# watch-kubernetes-api.sh — measure whether the Kubernetes API answers while something else runs.
#
#   watch  KUBECONFIG LOG STOP   ask /readyz about twice a second until the file STOP exists
#   verify LOG                   fail when the API was away, or when the log does not prove it was not
#
# The log has one line per answer: start and end in milliseconds, then ok or fail. The last line is
# "end", so a watcher that died early is never read as an API that never failed.
set -euo pipefail

# The longest time without a good answer that still counts as reachable. The API address stays on
# its server during the removal, so nothing planned takes the API away. But one lost request takes
# up to 2 seconds to time out, and etcd may need a moment to choose a new leader. Five seconds
# leaves room for one of those, and two timed-out requests in a row already come close to it.
max_gap_ms=5000
min_answers=10

now_ms() {
	perl -MTime::HiRes=time -e 'printf "%d\n", time * 1000'
}

watch_api() {
	local kubeconfig="$1" log="$2" stop="$3" start result last=false
	: >"$log"
	while [[ "$last" == false ]]; do
		# Read the stop file first, so that one more answer always follows it.
		[[ ! -e "$stop" ]] || last=true
		start=$(now_ms)
		result=fail
		# A new process each time, so an old connection cannot hide that new ones fail.
		# kubectl can repeat a refused request by itself, beyond --request-timeout, so an outage can
		# show up as one slow "ok". That is why verify judges the time and not the number of failures.
		if kubectl --kubeconfig "$kubeconfig" get --raw=/readyz --request-timeout=2s >/dev/null 2>&1; then
			result=ok
		fi
		printf '%s %s %s\n' "$start" "$(now_ms)" "$result" >>"$log"
		[[ "$last" == true ]] || sleep 0.5
	done
	echo end >>"$log"
}

verify_log() {
	local status=0 report line at
	report=$(awk -v min="$min_answers" -v max_gap="$max_gap_ms" '
		function bad(message) { print "❌ ERROR: " message; failed = 1 }
		function gap(until) { if (until - good > longest) { longest = until - good; longest_from = good } }
		ended { bad("the API log goes on after its end"); exit }
		$0 == "end" { ended = 1; next }
		NF != 3 || $1 !~ /^[0-9]+$/ || $2 !~ /^[0-9]+$/ || ($3 != "ok" && $3 != "fail") {
			bad("the API log has an unreadable line: " $0); exit
		}
		{
			answers++
			if (answers == 1) first = good = $1
			last = $2
			# From the start of one good request to the end of the next: never less than the real gap.
			if ($3 == "ok") { gap($2); good = $1 } else { failures++; print "failed-at " $1 }
		}
		END {
			gap(last)
			if (!ended) bad("the API was not watched to the end")
			if (answers < min) bad("only " answers + 0 " requests were sent; at least " min " are needed")
			if (answers > 0 && failures == answers) bad("the API never answered")
			if (longest > max_gap) bad("the API was away too long")
			printf "API during the change: %d requests in %d ms, %d failed. ", answers, last - first, failures
			printf "Longest time without an answer: %d ms (limit %d ms), %d ms after the start\n", longest, max_gap, longest_from - first
			exit failed
		}' "$1") || status=$?
	while IFS= read -r line; do
		if [[ "$line" == failed-at\ * ]]; then
			at=${line#failed-at }
			line="  no answer at $(jq -rn --argjson ms "$at" '$ms / 1000 | floor | todate')"
		fi
		printf '%s\n' "$line"
	done <<<"$report"
	return "$status"
}

case "${1:-}" in
watch)
	[[ $# -eq 4 ]] || {
		echo "usage: $0 watch KUBECONFIG LOG STOP" >&2
		exit 2
	}
	watch_api "$2" "$3" "$4"
	;;
verify)
	[[ $# -eq 2 ]] || {
		echo "usage: $0 verify LOG" >&2
		exit 2
	}
	verify_log "$2"
	;;
*)
	echo "usage: $0 watch KUBECONFIG LOG STOP | verify LOG" >&2
	exit 2
	;;
esac
