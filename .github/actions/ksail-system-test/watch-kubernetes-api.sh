#!/usr/bin/env bash
# watch-kubernetes-api.sh — measure whether the Kubernetes API answers while something else runs.
#
#   watch  KUBECONFIG LOG STOP   ask /readyz about twice a second until the file STOP exists
#   verify LOG                   fail when the API was away, or when the log does not prove it was not
#
# The log has one line per answer: start and end in milliseconds, then ok or fail. The last line is
# "end", so a watcher that died early is never read as an API that never failed.
set -euo pipefail

# Two failures in a row are an outage. A single one can be the runner's own network, so it is only
# reported.
max_failures_in_a_row=1
min_answers=10
max_gap_ms=10000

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
		if kubectl --kubeconfig "$kubeconfig" get --raw=/readyz --request-timeout=2s >/dev/null 2>&1; then
			result=ok
		fi
		printf '%s %s %s\n' "$start" "$(now_ms)" "$result" >>"$log"
		[[ "$last" == true ]] || sleep 0.5
	done
	echo end >>"$log"
}

verify_log() {
	awk -v max_row="$max_failures_in_a_row" -v min="$min_answers" -v max_gap="$max_gap_ms" '
		function bad(message) { print "❌ ERROR: " message; failed = 1 }
		ended { bad("the API log goes on after its end"); exit }
		$0 == "end" { ended = 1; next }
		NF != 3 || $1 !~ /^[0-9]+$/ || $2 !~ /^[0-9]+$/ || ($3 != "ok" && $3 != "fail") {
			bad("the API log has an unreadable line: " $0); exit
		}
		{
			answers++
			if (answers == 1) first = $1
			else if ($1 - previous > max_gap) bad("nobody asked the API for " ($1 - previous) " ms")
			if ($2 - $1 > max_gap) bad("one request to the API took " ($2 - $1) " ms")
			previous = $2
			if ($3 == "fail") {
				failures++; row++
				if (row == 1) row_start = $1
				if (row > longest) { longest = row; longest_ms = $2 - row_start }
				print "  no answer after " ($1 - first) " ms"
			} else row = 0
		}
		END {
			if (!ended) bad("the API was not watched to the end")
			if (answers < min) bad("only " answers + 0 " requests were sent; at least " min " are needed")
			if (answers > 0 && failures == answers) bad("the API never answered")
			if (longest > max_row) bad("the API was away: " longest " failures in a row over " longest_ms " ms")
			printf "API during the change: %d requests in %d ms, %d failed, at most %d in a row\n", answers, previous - first, failures, longest
			exit failed
		}' "$1"
}

case "${1:-}" in
watch)
	[[ $# -eq 4 ]] || { echo "usage: $0 watch KUBECONFIG LOG STOP" >&2; exit 2; }
	watch_api "$2" "$3" "$4"
	;;
verify)
	[[ $# -eq 2 ]] || { echo "usage: $0 verify LOG" >&2; exit 2; }
	verify_log "$2"
	;;
*)
	echo "usage: $0 watch KUBECONFIG LOG STOP | verify LOG" >&2
	exit 2
	;;
esac
