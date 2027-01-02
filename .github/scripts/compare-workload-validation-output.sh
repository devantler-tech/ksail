#!/usr/bin/env bash

set -euo pipefail
umask 077

if [[ $# -ne 3 ]]; then
	printf 'Usage: %s BASELINE_BIN CANDIDATE_BIN PLATFORM_DIR\n' "${0##*/}" >&2
	exit 2
fi

baseline=$(realpath -e -- "$1")
candidate=$(realpath -e -- "$2")
platform=$(realpath -e -- "$3")
config="$platform/ksail.prod.yaml"

if [[ ! -f "$baseline" || ! -x "$baseline" || ! -f "$candidate" || ! -x "$candidate" ]]; then
	printf 'The baseline and candidate must be executable files.\n' >&2
	exit 1
fi
if [[ "$baseline" -ef "$candidate" ]]; then
	printf 'The baseline and candidate must be separate binaries.\n' >&2
	exit 1
fi
if [[ ! -f "$config" || ! -s "$config" || ! -r "$config" ]]; then
	printf 'The Platform checkout must contain a readable ksail.prod.yaml.\n' >&2
	exit 1
fi

scratch_base=$(realpath -e -- "${RUNNER_TEMP:-${TMPDIR:-/tmp}}")
scratch=$(mktemp -d -- "$scratch_base/validation-equivalence.XXXXXX")
trap 'rm -r -- "$scratch"' EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

export LC_ALL=C TERM=dumb NO_COLOR=1 CLICOLOR=0 GOMAXPROCS=2
unset CLICOLOR_FORCE FORCE_COLOR GOMEMLIMIT GOGC

# Helm overrides would otherwise let a fresh XDG tree reuse runner state.
unset HELM_CACHE_HOME HELM_CONFIG_HOME HELM_DATA_HOME HELM_REPOSITORY_CACHE \
	HELM_REPOSITORY_CONFIG HELM_REGISTRY_CONFIG HELM_CONTENT_CACHE HELM_PLUGINS

run_validation() {
	local label="$1" binary="$2" run="$scratch/run" status=0

	# Every run starts with fresh state at the same paths, including paths in diagnostics.
	mkdir -- "$run" "$run"/{cache,config,data,state,runtime,tmp} || return 1
	printf '%s\n' 'apiVersion: v1' 'kind: Config' 'clusters: []' 'contexts: []' 'users: []' >"$run/kubeconfig" || return 1

	(
		cd -- "$platform" &&
			XDG_CACHE_HOME="$run/cache" XDG_CONFIG_HOME="$run/config" XDG_DATA_HOME="$run/data" \
				XDG_STATE_HOME="$run/state" XDG_RUNTIME_DIR="$run/runtime" TMPDIR="$run/tmp" \
				KUBECONFIG="$run/kubeconfig" /usr/bin/time -f '%M %e' -o "$scratch/$label.time" \
				timeout --kill-after=10s 15m "$binary" --config "$config" workload validate
	) >"$scratch/$label.stdout" 2>"$scratch/$label.stderr" || status=$?

	if ((status != 0)); then
		printf '%s workload validation exited with status %d.\n' "$label" "$status" >&2
		return 1
	fi
	if [[ ! -s "$scratch/$label.stdout" || ! -f "$scratch/$label.stderr" ]]; then
		printf '%s workload validation did not produce the expected output captures.\n' "$label" >&2
		return 1
	fi
	if [[ ! -s "$scratch/$label.time" ]]; then
		printf '%s workload validation did not produce a timing receipt.\n' "$label" >&2
		return 1
	fi

	rm -r -- "$run"
}

report_comparison() {
	local comparison="$1" left="$2" right="$3" result=0
	cmp -s -- "$left" "$right" || result=$?
	case "$result" in
	0) printf '%s match.\n' "$comparison" ;;
	1) printf '%s differ.\n' "$comparison" ;;
	*) printf '%s could not be compared.\n' "$comparison" ;;
	esac
}

report_unmatched_stdout_lines() {
	local left="$1" right="$2" label="$3" counts

	# Count unmatched rows by their format without printing either capture.
	# Inspection builds with Kustomize and can render Helm charts, so include
	# format hints from both tools.
	counts=$(comm --check-order -23 -- "$left" "$right" 2>/dev/null | awk '
		/^✔ [a-zA-Z0-9_.\/-]+ inspected$/ { inspection++; next }
		/^✔ [0-9]+ (kustomizations|files) (inspected|validated)$/ { totals++; next }
		/^✔ / { other_success++; next }
		/^(⚠ |ℹ |► |✗ )/ { notices++; next }
		/^# Warning: \047[a-zA-Z]+\047 is deprecated([[:space:].]|$)/ { deprecations++; next }
		/^Pulled: [^[:space:]]+$/ || /^Digest: [a-z0-9]+:[0-9a-f]+$/ { oci_pull++; next }
		{ other++ }
		END {
			printf "inspection tasks=%d, stage totals=%d, other success rows=%d, " \
				"notify-style rows=%d, Kustomize-style deprecations=%d, OCI pull-style rows=%d, other lines=%d",
				inspection, totals, other_success, notices, deprecations, oci_pull, other
		}
	' 2>/dev/null) || return 1
	printf 'Unmatched %s stdout lines (%s).\n' "$label" "$counts"
}

report_line_multisets() {
	local stream="$1" peer="$2" description="$3"
	local baseline_lines="$scratch/baseline.lines" peer_lines="$scratch/peer.lines"
	local peer_label="$description"
	if [[ "$peer" == baseline-replay ]]; then
		peer_label='baseline replay'
	fi

	# Preserve duplicate lines and keep both sorted copies and sort spills inside scratch.
	if sort -T "$scratch" -- "$scratch/baseline.$stream" >"$baseline_lines" 2>/dev/null &&
		sort -T "$scratch" -- "$scratch/$peer.$stream" >"$peer_lines" 2>/dev/null; then
		report_comparison "Baseline and $description $stream line multisets" "$baseline_lines" "$peer_lines"
		if [[ "$stream" == stdout ]] &&
			! cmp -s -- "$baseline_lines" "$peer_lines"; then
			if ! report_unmatched_stdout_lines "$baseline_lines" "$peer_lines" baseline ||
				! report_unmatched_stdout_lines "$peer_lines" "$baseline_lines" "$peer_label"; then
				printf 'Could not count unmatched stdout lines for %s.\n' "$peer_label"
			fi
		fi
	else
		printf 'Baseline and %s %s line multisets could not be compared.\n' "$description" "$stream"
	fi
}

normalize_progress() {
	# Both pinned validators use notify.ProgressGroup's non-TTY output without a timer.
	# Concurrent tasks can complete on either side of another message. Within a
	# complete stage, sort successful task rows and keep every other line in order.
	# Preserve the original output order when the stage has no matching total.
	awk '
		function emit(line) {
			print ++sequence "\t" line
		}
		function flush(sortable, i) {
			if (sortable) {
				sequence++
				for (i = 1; i <= count; i++) {
					if (i in tasks) print sequence "\t" lines[i]
				}
			}
			for (i = 1; i <= count; i++) {
				if (!sortable || !(i in tasks)) emit(lines[i])
				delete lines[i]
				delete tasks[i]
			}
			count = task_count = 0
			completed = ""
		}
		$0 == "🔨 Inspecting kustomization inputs..." {
			flush(0)
			label = "kustomizations"
			completed = "inspected"
			emit($0)
			next
		}
		$0 == "✅ Validating kustomizations..." || $0 == "🛡️ Evaluating Kyverno policies..." ||
			$0 == "📄 Validating YAML files..." {
			flush(0)
			label = ($0 == "📄 Validating YAML files..." ? "files" : "kustomizations")
			completed = "validated"
			emit($0)
			next
		}
		completed == "" {
			emit($0)
			next
		}
		/^✔ [0-9]+ (kustomizations|files) (inspected|validated)$/ {
			flush(task_count > 0 && $0 == ("✔ " task_count " " label " " completed))
			emit($0)
			next
		}
		{
			lines[++count] = $0
			if ($0 ~ ("^✔ [a-zA-Z0-9_./-]+ " completed "$")) {
				tasks[count] = 1
				task_count++
			}
		}
		END { flush(0) }
	' "$1" | sort -T "$scratch" -t $'\t' -k1,1n
}

normalize_notifications() {
	# notify.WriteMessage indents finding continuations by two spaces. Pack each complete
	# record using line lengths so sorting cannot detach a continuation or discard a duplicate.
	awk '
		/^(⚠ |ℹ )/ {
			if (record != "") print record
			record = length($0) ":" $0
			next
		}
		record != "" && ($0 == "" || /^  /) {
			record = record length($0) ":" $0
			next
		}
		{ exit 1 }
		END { if (record != "") print record }
	' "$1" | sort -T "$scratch"
}

normalize_capture() {
	local stream="$1" input="$2" last_byte

	# Preserve malformed or unterminated output via exact comparison only.
	if [[ -s "$input" ]]; then
		last_byte=$(tail -c 1 -- "$input" | od -An -tu1) || return 1
		[[ "$last_byte" =~ ^[[:space:]]*10[[:space:]]*$ ]] || return 1
	fi

	if [[ "$stream" == stdout ]]; then
		normalize_progress "$input"
	else
		normalize_notifications "$input"
	fi
}

report_findings_difference() {
	local stream="$1" comparison="$2" description="$3"

	# Report the location and an allow-listed stage name without printing captured output.
	awk -v stream="$stream" -v description="$description" '
		function stage(line, previous) {
			sub(/^[0-9]+\t/, "", line)
			if (line == "🔨 Inspecting kustomization inputs...") return "kustomization input inspection"
			if (line == "✅ Validating kustomizations...") return "kustomization validation"
			if (line == "🛡️ Evaluating Kyverno policies...") return "Kyverno evaluation"
			if (line == "📄 Validating YAML files...") return "YAML file validation"
			return previous
		}
		function kind(line, status) {
			if (status == 0) return "end of capture"
			if (stream == "stderr") {
				if (line ~ /^[0-9]+:⚠ /) return "warning"
				if (line ~ /^[0-9]+:ℹ /) return "information"
				return "other"
			}
			sub(/^[0-9]+\t/, "", line)
			if (line ~ /^(🔨 Inspecting|✅ Validating|🛡️ Evaluating|📄 Validating) /) return "stage heading"
			if (line ~ /^✔ [0-9]+ (kustomizations|files) (inspected|validated)$/) return "stage total"
			if (line ~ /^✔ /) return "completion"
			if (line ~ /^✗ /) return "failure"
			if (line ~ /^⚠ /) return "warning"
			if (line ~ /^ℹ /) return "information"
			return "other"
		}
		BEGIN {
			for (record = 1; ; record++) {
				left_status = (getline left < ARGV[1])
				right_status = (getline right < ARGV[2])
				if (left_status < 0 || right_status < 0) exit 1
				if (left_status == 0 && right_status == 0) exit 0
				left_kind = kind(left, left_status)
				right_kind = kind(right, right_status)
				if (stream == "stdout") {
					if (left_status > 0) left_stage = stage(left, left_stage)
					if (right_status > 0) right_stage = stage(right, right_stage)
				}
				if (left_status != right_status || ("x" left) != ("x" right)) {
					printf "First differing normalized %s record for baseline and %s: %d (%s vs %s).\n",
						stream, description, record, left_kind, right_kind
					if (left_stage != "" || right_stage != "") {
						printf "Progress stage at the difference: %s vs %s.\n",
							(left_stage == "" ? "outside a known stage" : left_stage),
							(right_stage == "" ? "outside a known stage" : right_stage)
					}
					exit 0
				}
				if (left_kind == "stage total") left_stage = ""
				if (right_kind == "stage total") right_stage = ""
			}
		}
	' "$scratch/baseline.findings" "$scratch/$comparison.findings" ||
		printf 'Could not locate the first differing normalized %s record.\n' "$stream"
}

compare_findings() {
	local stream="$1" label status=0

	if cmp -s -- "$scratch/baseline.$stream" "$scratch/baseline-replay.$stream" &&
		cmp -s -- "$scratch/baseline.$stream" "$scratch/candidate.$stream"; then
		return 0
	fi

	for label in baseline baseline-replay candidate; do
		if ! normalize_capture "$stream" "$scratch/$label.$stream" >"$scratch/$label.findings" 2>/dev/null; then
			printf 'Workload validation %s contains output outside the recognized format.\n' "$stream" >&2
			return 1
		fi
	done

	if ! cmp -s -- "$scratch/baseline.findings" "$scratch/baseline-replay.findings"; then
		printf 'Normalized baseline %s differs on cold replay.\n' "$stream" >&2
		report_findings_difference "$stream" baseline-replay 'baseline replay'
		status=1
	fi
	# Report the candidate comparison even when the baseline replay failed. Both
	# comparisons must match before this stream can satisfy the gate.
	if ! cmp -s -- "$scratch/baseline.findings" "$scratch/candidate.findings"; then
		printf 'Baseline and candidate normalized %s differ.\n' "$stream" >&2
		report_findings_difference "$stream" candidate candidate
		return 1
	fi
	if ((status != 0)); then
		printf 'Baseline and candidate normalized %s match, but the baseline is unstable.\n' "$stream"
		return "$status"
	fi

	printf 'Baseline, replay and candidate normalized %s match.\n' "$stream"
}

run_validation baseline "$baseline"
run_validation candidate "$candidate"

status=0
timings=("$scratch/baseline.time" "$scratch/candidate.time")
for stream in stdout stderr; do
	if ! cmp -s -- "$scratch/baseline.$stream" "$scratch/candidate.$stream"; then
		printf 'Workload validation %s differs in the exact byte comparison.\n' "$stream" >&2
		report_line_multisets "$stream" candidate candidate
	fi
done

# One matching candidate run cannot establish that the baseline output is repeatable.
printf 'Replaying baseline workload validation with cold caches.\n'
if run_validation baseline-replay "$baseline"; then
	timings+=("$scratch/baseline-replay.time")
	for stream in stdout stderr; do
		report_comparison "Original and replay baseline $stream" \
			"$scratch/baseline.$stream" "$scratch/baseline-replay.$stream"
		if ! cmp -s -- "$scratch/baseline.$stream" "$scratch/baseline-replay.$stream"; then
			report_line_multisets "$stream" baseline-replay replay
		fi
		compare_findings "$stream" || status=1
	done
else
	status=1
	for stream in stdout stderr; do
		printf 'Original and replay baseline %s could not be compared.\n' "$stream"
	done
fi

awk '
	FNR != 1 || NF != 2 || $1 !~ /^[1-9][0-9]*$/ || length($1) > 10 ||
		$2 !~ /^[0-9]+[.][0-9]+$/ || length($2) > 12 || $2 <= 0 {
		invalid = 1
		next
	}
	{ rss[NR] = $1; elapsed[NR] = $2 }
	END {
		if (NR != ARGC - 1 || invalid) {
			print "Expected one numeric peak RSS and elapsed time receipt per run." > "/dev/stderr"
			exit 1
		}
		printf "Baseline peak RSS (KiB): %s, elapsed (s): %s\n", rss[1], elapsed[1]
		printf "Candidate peak RSS (KiB): %s, elapsed (s): %s\n", rss[2], elapsed[2]
		if (NR == 3) {
			printf "Baseline replay peak RSS (KiB): %s, elapsed (s): %s\n", rss[3], elapsed[3]
		}
		if (rss[2] >= 2097152) {
			print "Candidate must use less than 2097152 KiB peak RSS." > "/dev/stderr"
			failed = 1
		}
		if (elapsed[2] > elapsed[1]) {
			print "Candidate elapsed time exceeded baseline elapsed time." > "/dev/stderr"
			failed = 1
		}
		exit failed
	}
' "${timings[@]}" || status=1

if ((status != 0)); then
	exit "$status"
fi
printf 'Workload validation findings match and the candidate met both limits.\n'
