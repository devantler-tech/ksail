#!/usr/bin/env bash
# watch-placement-fence.sh — measure whether Pods are refused on a server while KSail removes it.
#
#   watch  KUBECONFIG NODE LOG STOP   ask for a Pod on NODE every second until the file STOP exists
#   verify LOG                        fail when the fence had a hole, or when the log does not prove it
#
# The requests are dry runs and create nothing. The log has one line per answer: the time in seconds,
# from a clock that only counts forward so that setting the system clock cannot hide a gap, and then
# one of:
#   accepted  the Pod was allowed, and the Node still existed afterwards
#   refused   KSail's placement fence refused the Pod
#   gone      the Pod was allowed, but the Node no longer existed
#   unclear   anything else, such as an API that did not answer
# The last line is "end", so a watcher that died early never passes.
set -euo pipefail

min_refused=10
max_unclear_seconds=10

now_s() {
	perl -MTime::HiRes=clock_gettime,CLOCK_MONOTONIC -e 'printf "%d\n", clock_gettime(CLOCK_MONOTONIC)'
}

ask() {
	local kubeconfig="$1" node="$2" overrides answer
	overrides=$(jq -nc --arg node "$node" \
		'{apiVersion: "v1", spec: {nodeName: $node, tolerations: [{operator: "Exists"}]}}')
	if answer=$(kubectl --kubeconfig "$kubeconfig" run fence-probe --namespace default \
		--image=registry.k8s.io/pause:3.10 --restart=Never --dry-run=server \
		--request-timeout=5s --overrides="$overrides" 2>&1); then
		# KSail takes the fence away once the Node is gone. While the Node is there, this is a hole.
		if ! answer=$(kubectl --kubeconfig "$kubeconfig" get node "$node" \
			--ignore-not-found --output name --request-timeout=5s 2>/dev/null); then
			echo unclear
		elif [[ -n "$answer" ]]; then
			echo accepted
		else
			echo gone
		fi
	elif [[ "$answer" == *"ValidatingAdmissionPolicy 'ksail-control-plane-removal-"* ]]; then
		echo refused
	else
		echo unclear
	fi
}

watch_fence() {
	local kubeconfig="$1" node="$2" log="$3" stop="$4" result
	: >"$log"
	while [[ ! -e "$stop" ]]; do
		result=$(ask "$kubeconfig" "$node")
		printf '%s %s\n' "$(now_s)" "$result" >>"$log"
		sleep 1
	done
	echo end >>"$log"
}

verify_log() {
	awk -v min="$min_refused" -v max="$max_unclear_seconds" '
		function bad(message) { print "❌ ERROR: " message; failed = 1 }
		function gap(until) { if (until - refused_at > longest) longest = until - refused_at }
		ended { bad("the placement log goes on after its end"); exit }
		$0 == "end" { ended = 1; next }
		NF != 2 || $1 !~ /^[0-9]+$/ || $2 !~ /^(accepted|refused|gone|unclear)$/ {
			bad("the placement log has an unreadable line: " $0); exit
		}
		NR > 1 && $1 < last { bad("the times in the placement log run backwards: " $0); exit }
		{ last = $1 }
		{ count[$2]++; if (!count["gone"]) known_until = $1 }
		$2 == "refused" && !count["accepted"] && !early {
			early = 1; bad("no Pod was allowed before the fence, so a refusal proves nothing")
		}
		$2 == "accepted" && count["refused"] { holes++ }
		# The fence must hold until the Node is gone, so the time after the last refusal counts too.
		$2 == "refused" {
			if (count["refused"] > 1) gap($1)
			refused_at = $1
		}
		$2 == "gone" && count["gone"] == 1 { known_until = $1 }
		END {
			if (count["refused"]) gap(known_until)
			if (!ended) bad("the placement fence was not watched to the end")
			if (!count["refused"]) bad("the placement fence never refused a Pod")
			else if (count["refused"] < min) bad("the fence refused only " count["refused"] " Pods; at least " min " are needed")
			if (holes) bad("a Pod was allowed on the server " holes " times after the fence was up")
			if (longest > max) bad("nobody knows whether the fence held for " longest " seconds")
			printf "Placement fence: %d allowed before it, %d refused, %d allowed after the Node was gone, %d unclear. ", count["accepted"] - holes, count["refused"], count["gone"], count["unclear"]
			printf "Longest time without a refusal: %d s (limit %d s)\n", longest, max
			exit failed
		}' "$1"
}

case "${1:-}" in
watch)
	[[ $# -eq 5 ]] || {
		echo "usage: $0 watch KUBECONFIG NODE LOG STOP" >&2
		exit 2
	}
	watch_fence "$2" "$3" "$4" "$5"
	;;
verify)
	[[ $# -eq 2 ]] || {
		echo "usage: $0 verify LOG" >&2
		exit 2
	}
	verify_log "$2"
	;;
*)
	echo "usage: $0 watch KUBECONFIG NODE LOG STOP | verify LOG" >&2
	exit 2
	;;
esac
