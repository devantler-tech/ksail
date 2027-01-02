#!/usr/bin/env bash
set -euo pipefail
umask 077

script_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
scratch=$(mktemp -d -- "${RUNNER_TEMP:-${TMPDIR:-/tmp}}/validation-equivalence-test.XXXXXX")
trap 'rm -r -- "$scratch"' EXIT

platform="$scratch/platform"
mkdir -- "$platform"
printf '{}\n' >"$platform/ksail.prod.yaml"

cat >"$scratch/validator" <<'VALIDATOR'
#!/usr/bin/env bash
set -euo pipefail

[[ $# -eq 4 && $1 == --config && -s $2 && $3 == workload && $4 == validate ]] || exit 2
fixture=${0%/*}
variant=${0##*/}

# Keep both GNU time receipts positive and give the candidate a timing margin.
if [[ "$variant" == baseline ]]; then
	sleep 0.30
	# Keep the marker outside the fresh per-run caches so the replay can use its own fixture.
	if [[ -e "$fixture/baseline-ran" ]]; then
		variant=baseline-replay
	else
		: >"$fixture/baseline-ran"
	fi
else
	sleep 0.03
fi

cat -- "$fixture/$variant.stdout"
VALIDATOR

fail() {
	printf 'FAIL: %s\n' "$*" >&2
	exit 1
}

run_case() {
	local name="$1" expected_status="$2" baseline="$3" replay="$4" candidate="$5"
	shift 5
	local fixture="$scratch/$name" output="$scratch/$name.log" status=0 diagnostic

	mkdir -- "$fixture"
	install -m 755 -- "$scratch/validator" "$fixture/baseline"
	install -m 755 -- "$scratch/validator" "$fixture/candidate"
	printf '%s\n' "$baseline" >"$fixture/baseline.stdout"
	printf '%s\n' "$replay" >"$fixture/baseline-replay.stdout"
	printf '%s\n' "$candidate" >"$fixture/candidate.stdout"

	RUNNER_TEMP="$scratch" bash "$script_dir/compare-workload-validation-output.sh" \
		"$fixture/baseline" "$fixture/candidate" "$platform" >"$output" 2>&1 || status=$?

	if grep -Eq 'private-fixture-|Digest: [a-z0-9]+:[0-9a-f]+' "$output"; then
		fail "$name printed a synthetic workload payload"
	fi
	if [[ "$status" != "$expected_status" ]]; then
		cat -- "$output" >&2
		fail "$name exited with status $status, expected $expected_status"
	fi
	if ! grep -Eq '^Baseline replay peak RSS \(KiB\): [1-9][0-9]*, elapsed \(s\): [0-9]+\.[0-9]+$' "$output"; then
		fail "$name did not report the baseline replay timing"
	fi
	for diagnostic; do
		if ! grep -Fxq -- "$diagnostic" "$output"; then
			cat -- "$output" >&2
			fail "$name did not report '$diagnostic'"
		fi
	done
}

run_case baseline-replay-mismatch 1 private-fixture-original private-fixture-changed private-fixture-changed \
	'Baseline and replay stdout line multisets differ.' \
	'Normalized baseline stdout differs on cold replay.' \
	'First differing normalized stdout record for baseline and baseline replay: 1 (other vs other).'

run_case initial-exact-match-unstable-replay 1 private-fixture-original private-fixture-changed private-fixture-original \
	'Baseline and replay stdout line multisets differ.' \
	'Normalized baseline stdout differs on cold replay.' \
	'Baseline and candidate normalized stdout match, but the baseline is unstable.'

run_case both-comparisons-differ 1 private-fixture-original private-fixture-replayed private-fixture-candidate \
	'Unmatched candidate stdout lines (inspection tasks=0, stage totals=0, other success rows=0, notify-style rows=0, Kustomize-style deprecations=0, OCI pull-style rows=0, other lines=1).' \
	'Normalized baseline stdout differs on cold replay.' \
	'First differing normalized stdout record for baseline and baseline replay: 1 (other vs other).' \
	'Baseline and candidate normalized stdout differ.' \
	'First differing normalized stdout record for baseline and candidate: 1 (other vs other).'

run_case repeatable-exact-match 0 private-fixture-original private-fixture-original private-fixture-original \
	'Original and replay baseline stdout match.' \
	'Workload validation findings match and the candidate met both limits.'

run_case candidate-mismatch 1 private-fixture-original private-fixture-original private-fixture-changed \
	'Original and replay baseline stdout match.' \
	'Baseline and candidate normalized stdout differ.' \
	'First differing normalized stdout record for baseline and candidate: 1 (other vs other).'

progress() {
	printf '%s\n' '🔨 Inspecting kustomization inputs...' "✔ private-fixture-dir/$1 inspected" \
		"✔ private-fixture-dir/$2 inspected" '✔ 2 kustomizations inspected'
}

run_case reordered-progress 0 "$(progress first second)" "$(progress second first)" "$(progress second first)" \
	'Baseline and replay stdout line multisets match.' \
	'Baseline, replay and candidate normalized stdout match.' \
	'Workload validation findings match and the candidate met both limits.'

inspection_heading='🔨 Inspecting kustomization inputs...'
inspection_total='✔ 2 kustomizations inspected'
first_task='✔ private-fixture-dir/first inspected'
second_task='✔ private-fixture-dir/second inspected'
warning='⚠ private-fixture-warning'
detail='  private-fixture-warning-detail'
notice='ℹ private-fixture-notice'

interleaved_baseline=$(printf '%s\n' "$inspection_heading" \
	"$first_task" "$warning" "$detail" "$second_task" "$notice" "$inspection_total")
interleaved_replay=$(printf '%s\n' "$inspection_heading" \
	"$warning" "$second_task" "$detail" "$notice" "$first_task" "$inspection_total")
interleaved_candidate=$(printf '%s\n' "$inspection_heading" \
	"$second_task" "$first_task" "$warning" "$detail" "$notice" "$inspection_total")
run_case reordered-interleaved-progress 0 "$interleaved_baseline" "$interleaved_replay" "$interleaved_candidate" \
	'Baseline and replay stdout line multisets match.' \
	'Baseline, replay and candidate normalized stdout match.' \
	'Workload validation findings match and the candidate met both limits.'

changed_detail=${interleaved_candidate/"$detail"/"  private-fixture-changed-detail"}
run_case changed-interleaved-output 1 "$interleaved_baseline" "$interleaved_replay" "$changed_detail" \
	'Baseline and candidate normalized stdout differ.' \
	'First differing normalized stdout record for baseline and candidate: 5 (other vs other).' \
	'Progress stage at the difference: kustomization input inspection vs kustomization input inspection.'

reordered_messages=$(printf '%s\n' "$inspection_heading" \
	"$notice" "$second_task" "$warning" "$detail" "$first_task" "$inspection_total")
run_case reordered-interleaved-output 1 "$interleaved_baseline" "$reordered_messages" "$interleaved_candidate" \
	'Baseline and replay stdout line multisets match.' \
	'Normalized baseline stdout differs on cold replay.' \
	'First differing normalized stdout record for baseline and baseline replay: 4 (warning vs information).'

wrong_total='✔ 3 kustomizations inspected'
run_case incorrect-interleaved-stage-count 1 "${interleaved_baseline/%"$inspection_total"/"$wrong_total"}" \
	"${interleaved_replay/%"$inspection_total"/"$wrong_total"}" "${interleaved_candidate/%"$inspection_total"/"$wrong_total"}" \
	'Baseline and replay stdout line multisets match.' \
	'Normalized baseline stdout differs on cold replay.' \
	'First differing normalized stdout record for baseline and baseline replay: 2 (completion vs warning).'

run_case missing-interleaved-stage-summary 1 "${interleaved_baseline%$'\n'"$inspection_total"}" \
	"${interleaved_replay%$'\n'"$inspection_total"}" "${interleaved_candidate%$'\n'"$inspection_total"}" \
	'Baseline and replay stdout line multisets match.' \
	'Normalized baseline stdout differs on cold replay.' \
	'First differing normalized stdout record for baseline and baseline replay: 2 (completion vs warning).'

run_case changed-progress-task 1 "$(progress first second)" "$(progress third second)" "$(progress first second)"$'\nprivate-fixture-extra' \
	'Baseline and replay stdout line multisets differ.' \
	'Unmatched baseline stdout lines (inspection tasks=1, stage totals=0, other success rows=0, notify-style rows=0, Kustomize-style deprecations=0, OCI pull-style rows=0, other lines=0).' \
	'Unmatched baseline replay stdout lines (inspection tasks=1, stage totals=0, other success rows=0, notify-style rows=0, Kustomize-style deprecations=0, OCI pull-style rows=0, other lines=0).' \
	'First differing normalized stdout record for baseline and baseline replay: 2 (completion vs completion).' \
	'Progress stage at the difference: kustomization input inspection vs kustomization input inspection.'

replay_with_interleaved_output=$(printf '%s\n' '🔨 Inspecting kustomization inputs...' \
	'✔ private-fixture-dir/second inspected' '✔ private-fixture-dir/first inspected' \
	'private-fixture-interleaved-output' '✔ 2 kustomizations inspected')
run_case interleaved-stdout-line 1 "$(progress first second)" "$replay_with_interleaved_output" "$(progress second first)" \
	'Unmatched baseline stdout lines (inspection tasks=0, stage totals=0, other success rows=0, notify-style rows=0, Kustomize-style deprecations=0, OCI pull-style rows=0, other lines=0).' \
	'Unmatched baseline replay stdout lines (inspection tasks=0, stage totals=0, other success rows=0, notify-style rows=0, Kustomize-style deprecations=0, OCI pull-style rows=0, other lines=1).' \
	'First differing normalized stdout record for baseline and baseline replay: 4 (stage total vs other).'

baseline_with_oci=$(printf '%s\n' '🔨 Inspecting kustomization inputs...' \
	'✔ private-fixture-dir/first inspected' 'Pulled: private-fixture-chart' \
	"Digest: sha256:$(printf '%064d' 1)" '✔ private-fixture-dir/second inspected' '✔ 2 kustomizations inspected')
replay_with_notices=$(printf '%s\n' '🔨 Inspecting kustomization inputs...' \
	'✔ private-fixture-dir/second inspected' '⚠ private-fixture-warning' \
	"# Warning: 'bases' is deprecated. private-fixture-suggestion" \
	'✔ private-fixture-dir/first inspected' '✔ 2 kustomizations inspected')
run_case interleaved-producer-signatures 1 "$baseline_with_oci" "$replay_with_notices" "$replay_with_notices" \
	'Unmatched baseline stdout lines (inspection tasks=0, stage totals=0, other success rows=0, notify-style rows=0, Kustomize-style deprecations=0, OCI pull-style rows=2, other lines=0).' \
	'Unmatched baseline replay stdout lines (inspection tasks=0, stage totals=0, other success rows=0, notify-style rows=1, Kustomize-style deprecations=1, OCI pull-style rows=0, other lines=0).' \
	'Normalized baseline stdout differs on cold replay.'

printf '%s\n' 'PASS: exact matches, cold replay stability, candidate mismatches, reordered progress, malformed stages, and interleaved output diagnostics'
