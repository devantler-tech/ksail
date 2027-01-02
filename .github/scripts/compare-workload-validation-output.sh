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

report_line_multisets() {
	local stream="$1" baseline_lines="$scratch/baseline.lines" candidate_lines="$scratch/candidate.lines"

	# Preserve duplicate lines and keep both sorted copies and sort spills inside scratch.
	if sort -T "$scratch" -- "$scratch/baseline.$stream" >"$baseline_lines" 2>/dev/null &&
		sort -T "$scratch" -- "$scratch/candidate.$stream" >"$candidate_lines" 2>/dev/null; then
		report_comparison "Baseline and candidate $stream line multisets" "$baseline_lines" "$candidate_lines"
	else
		printf 'Baseline and candidate %s line multisets could not be compared.\n' "$stream"
	fi
}

run_validation baseline "$baseline"
run_validation candidate "$candidate"

status=0
for stream in stdout stderr; do
	if ! cmp -s -- "$scratch/baseline.$stream" "$scratch/candidate.$stream"; then
		printf 'Workload validation %s differs in the exact byte comparison.\n' "$stream" >&2
		status=1
	fi
done

if ((status != 0)); then
	for stream in stdout stderr; do
		report_line_multisets "$stream"
	done

	printf 'Replaying baseline workload validation with cold caches.\n'
	if run_validation baseline-replay "$baseline"; then
		for stream in stdout stderr; do
			report_comparison "Original and replay baseline $stream" \
				"$scratch/baseline.$stream" "$scratch/baseline-replay.$stream"
		done
	else
		for stream in stdout stderr; do
			printf 'Original and replay baseline %s could not be compared.\n' "$stream"
		done
	fi
fi

awk '
	FNR != 1 || NF != 2 || $1 !~ /^[1-9][0-9]*$/ || length($1) > 10 ||
		$2 !~ /^[0-9]+[.][0-9]+$/ || length($2) > 12 || $2 <= 0 {
		invalid = 1
		next
	}
	{ rss[NR] = $1; elapsed[NR] = $2 }
	END {
		if (NR != 2 || invalid) {
			print "Expected one numeric peak RSS and elapsed time receipt per run." > "/dev/stderr"
			exit 1
		}
		printf "Baseline peak RSS (KiB): %s, elapsed (s): %s\n", rss[1], elapsed[1]
		printf "Candidate peak RSS (KiB): %s, elapsed (s): %s\n", rss[2], elapsed[2]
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
' "$scratch/baseline.time" "$scratch/candidate.time" || status=1

if ((status != 0)); then
	exit "$status"
fi
printf 'Workload validation matched stdout and stderr byte for byte and met both limits.\n'
