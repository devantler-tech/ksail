#!/usr/bin/env bash
set -euo pipefail

script_dir="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"
summarize="$script_dir/summarize-cli-build-benchmark.sh"
work=$(mktemp -d)
trap 'rm -r -- "$work"' EXIT

measurements="$work/measurements"
mkdir -- "$measurements"
targets=(darwin-arm64 linux-amd64 linux-arm64 windows-amd64 windows-arm64)
source_sha=0123456789abcdef0123456789abcdef01234567
printf -v digest '%064x' 1
printf -v different_digest '%064x' 2

record() {
	local strategy=$1 started=$2 finished=$3 global=$4 target_hooks=$5
	shift 5
	jq -cn --arg strategy "$strategy" --arg source "$source_sha" --arg sha256 "$digest" \
		--argjson started "$started" --argjson finished "$finished" \
		--argjson globalSeconds "$global" --argjson targetSeconds "$target_hooks" '
		{strategy: $strategy, source: $source, tag: "v7.219.2", runner: "ubuntu-latest",
		 goreleaser: "2.16.0", started: $started, finished: $finished,
		 artifacts: ([$ARGS.positional[] | {(.): {sha256: $sha256, bytes: 42}}] | add),
		 hooks: {$globalSeconds, $targetSeconds}}
	' --args "$@"
}

serial="$measurements/serial.json"
record serial 100 180 3.75 10.5 "${targets[@]}" >"$serial"
for index in "${!targets[@]}"; do
	record parallel "$((200 + index))" "$((220 + 2 * index))" 1.5 2.25 "${targets[$index]}" \
		>"$measurements/${targets[$index]}.json"
done

fail() {
	printf 'FAIL: %s\n' "$*" >&2
	exit 1
}

assert_output() {
	grep -Fxq -- "$1" "$work/out" || fail "report is missing $1"
}

expect_failure() {
	local diagnostic=$1 status=0
	bash "$summarize" "$measurements" >"$work/out" 2>"$work/err" || status=$?
	[[ $status == 1 && ! -s $work/out ]] || fail "expected an evidence failure for $diagnostic"
	grep -Fq -- "$diagnostic" "$work/err" || fail "missing diagnostic for $diagnostic"
}

bash "$summarize" "$measurements" >"$work/out"
assert_output "    Source $source_sha"
assert_output '| Serial | 80 | 80 | 3.75 | 10.5 |'
assert_output '| Parallel | 28 | 110 | 7.5 | 11.25 |'
for target in "${targets[@]}"; do
	assert_output "| $target | 42 | 42 | match | $digest | $digest | match |"
done

modified="$measurements/linux-arm64.json"
mv -- "$modified" "$work/original"
expect_failure 'Expected six benchmark measurement files'

cp -- "$measurements/linux-amd64.json" "$modified"
expect_failure 'expected one parallel measurement for each CLI target'

cat "$work/original" "$work/original" >"$modified"
expect_failure 'expected one JSON record per file'

for field in source tag runner goreleaser; do
	wrong=other
	if [[ $field == source ]]; then
		wrong=abcdef0123456789abcdef0123456789abcdef01
	fi
	jq --arg field "$field" --arg wrong "$wrong" '.[$field] = $wrong' "$work/original" >"$modified"
	expect_failure 'measurements disagree on source, tag, runner, or GoReleaser version'
done

jq '.finished = .started - 1' "$work/original" >"$modified"
expect_failure 'invalid build timestamps'

jq '.artifacts["linux-arm64"].sha256 = "truncated"' "$work/original" >"$modified"
expect_failure 'invalid artifact digest or size'

jq '.artifacts["linux-arm64"].bytes = 0' "$work/original" >"$modified"
expect_failure 'invalid artifact digest or size'

jq --arg sha256 "$different_digest" '
	.hooks = null | .artifacts["linux-arm64"] = {sha256: $sha256, bytes: 44}
' "$work/original" >"$modified"
bash "$summarize" "$measurements" >"$work/out"
assert_output '| Parallel | 28 | 110 | unknown | unknown |'
assert_output "| linux-arm64 | 42 | 44 | different | $digest | $different_digest | different |"

mv -- "$serial" "$work/serial"
jq 'del(.artifacts["darwin-arm64"])' "$work/serial" >"$serial"
expect_failure 'serial CLI targets differ from the release matrix'

sed 's/"artifacts":{/"artifacts":{"darwin-arm64":{},/' "$work/serial" >"$serial"
expect_failure 'duplicate JSON field'

echo 'summarize-cli-build-benchmark: all checks passed'
