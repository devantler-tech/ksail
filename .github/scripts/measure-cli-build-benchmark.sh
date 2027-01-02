#!/usr/bin/env bash
# Measure the GoReleaser build phase of an already-published KSail release.
set -euo pipefail

if [[ $# != 3 ]]; then
	echo 'Usage: measure-cli-build-benchmark.sh <serial|parallel> <target-or-empty> <receipt.json>' >&2
	exit 2
fi

strategy=$1
target=$2
receipt=$3
: "${BENCHMARK_SOURCE:?Missing source commit}" "${BENCHMARK_TAG:?Missing release tag}"
: "${BENCHMARK_RUNNER:?Missing runner class}" "${BENCHMARK_GORELEASER:?Missing GoReleaser version}"

case "$strategy:$target" in
serial:) expected=5 ;;
parallel:darwin_arm64_v8.0 | parallel:linux_amd64_v1 | parallel:linux_arm64_v8.0 | \
	parallel:windows_amd64_v1 | parallel:windows_arm64_v8.0) expected=1 ;;
*)
	echo 'Invalid benchmark strategy and target.' >&2
	exit 2
	;;
esac

checkout_source=$(git rev-parse HEAD)
tag_source=$(git rev-parse "refs/tags/$BENCHMARK_TAG^{commit}")
if [[ $checkout_source != "$BENCHMARK_SOURCE" || $tag_source != "$BENCHMARK_SOURCE" ]]; then
	echo 'The build checkout does not match the admitted release.' >&2
	exit 1
fi

work=$(mktemp -d)
trap 'rm -r -- "$work"' EXIT
export LC_ALL=C NO_COLOR=1
unset KSAIL_PREBUILT_DIR TARGET
args=(build --clean --parallelism 1)
if [[ $strategy == parallel ]]; then
	export TARGET=$target
	args+=(--single-target)
fi

started=$(date +%s)
# Timestamp the output at receipt so a hook whose log format changes can be reported as unknown.
exec 3>&1
goreleaser "${args[@]}" 2>&1 | while IFS= read -r line || [[ -n $line ]]; do
	printf '%s\n' "$line" >&3
	printf '%s\t%s\n' "$EPOCHREALTIME" "$line"
done >"$work/build.log"
exec 3>&-
finished=$(date +%s)

jq -e --arg source "$BENCHMARK_SOURCE" --arg tag "$BENCHMARK_TAG" \
	'.commit == $source and .tag == $tag' dist/metadata.json >/dev/null
jq -er --argjson count "$expected" --arg target "$target" '
  map(select(.type == "Binary"))
  | select(length == $count and all(.[]; .name == "ksail" or .name == "ksail.exe"))
  | select($target == "" or all(.[]; .target == $target))
  | .[] | [.goos + "-" + .goarch, .path] | @tsv
' dist/artifacts.json >"$work/binaries.tsv"

while IFS=$'\t' read -r platform binary; do
	if [[ $binary != dist/ksail_*/* || ! -f $binary || -L $binary || ! -s $binary ]]; then
		printf 'Missing or invalid binary for %s.\n' "$platform" >&2
		exit 1
	fi
	digest=$(sha256sum -- "$binary")
	bytes=$(wc -c <"$binary")
	jq -cn --arg platform "$platform" --arg digest "${digest%% *}" --argjson bytes "$bytes" \
		'{key:$platform, value:{sha256:$digest, bytes:$bytes}}'
done <"$work/binaries.tsv" >"$work/artifacts.jsonl"

# The fixed GoReleaser version emits phase boundaries around its release hooks.
hooks=$(awk -F '\t' -v targets="$expected" '
  { gsub(/\033\[[0-9;]*m/, "") }
  /running before hooks/ { global_start=$1; global_starts++ }
  /ensuring distribution directory/ && global_start {
    global_total=$1-global_start; global_start=0; global_ends++
  }
  /running hook/ && /hook=go tool bundler / { pre=$1; pre_starts++ }
  /building / && /target=/ && pre { target_total+=$1-pre; pre=0; pre_ends++ }
  /running hook/ && /hook=bash \.github\/scripts\/generate-completions\.sh / { post=$1; post_starts++ }
  /took:/ && post { target_total+=$1-post; post=0; post_ends++ }
  END {
    if (global_starts != 1 || global_ends != 1 || pre_starts != targets || pre_ends != targets ||
        post_starts != targets || post_ends != targets || global_total < 0 || target_total < 0) {
      print "null"
    } else {
      printf "{\"globalSeconds\":%.3f,\"targetSeconds\":%.3f}\n", global_total, target_total
    }
  }
' "$work/build.log")

jq -n --arg strategy "$strategy" --arg source "$BENCHMARK_SOURCE" --arg tag "$BENCHMARK_TAG" \
	--arg runner "$BENCHMARK_RUNNER" --arg goreleaser "$BENCHMARK_GORELEASER" \
	--argjson started "$started" --argjson finished "$finished" --argjson hooks "$hooks" \
	--slurpfile binaries "$work/artifacts.jsonl" \
	'{$strategy,$source,$tag,$runner,$goreleaser,$started,$finished,$hooks,artifacts:($binaries|from_entries)}' \
	>"$receipt"
