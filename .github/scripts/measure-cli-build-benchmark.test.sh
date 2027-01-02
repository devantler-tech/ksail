#!/usr/bin/env bash
set -euo pipefail

collector=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)/measure-cli-build-benchmark.sh
work=$(mktemp -d)
trap 'rm -r -- "$work"' EXIT
cd "$work"
mkdir bin source
export PATH="$work/bin:$PATH"
export BENCHMARK_SOURCE=1111111111111111111111111111111111111111
export BENCHMARK_TAG=v8.0.2 BENCHMARK_RUNNER=ubuntu-latest BENCHMARK_GORELEASER=v2.20.7

cat >bin/git <<'EOF'
#!/usr/bin/env bash
set -euo pipefail
[[ $1 == rev-parse ]]
case "$2" in
HEAD) printf '%s\n' "$BENCHMARK_SOURCE" ;;
"refs/tags/$BENCHMARK_TAG^{commit}") printf '%s\n' "${FIXTURE_TAG_SOURCE:-$BENCHMARK_SOURCE}" ;;
*) exit 1 ;;
esac
EOF

cat >bin/goreleaser <<'EOF'
#!/usr/bin/env bash
set -euo pipefail
[[ ${KSAIL_PREBUILT_DIR-unset} == unset ]]
case "$*" in
'build --clean --parallelism 1')
	[[ ${TARGET-unset} == unset ]]
	targets=(darwin_arm64_v8.0 linux_amd64_v1 linux_arm64_v8.0 windows_amd64_v1 windows_arm64_v8.0)
	;;
'build --clean --parallelism 1 --single-target') targets=("$TARGET") ;;
*) exit 1 ;;
esac

mkdir -p dist
printf '\033[1m  • running before hooks\033[m\n'
printf '  • ensuring distribution directory\n'
for target in "${targets[@]}"; do
	IFS=_ read -r os arch variant <<<"$target"
	binary=ksail
	if [[ $os == windows ]]; then
		binary=ksail.exe
	fi
	path="dist/ksail_${os}_${arch}_${variant}/$binary"
	mkdir -p "$(dirname -- "$path")"
	printf '%s\n' "$target" >"$path"
	if [[ ${FIXTURE_MISSING_HOOK:-} != 1 ]]; then
		printf '    • running hook  \033[1;94mhook\033[m=go tool bundler --platform %s/%s\n' "$os" "$arch"
	fi
	printf '    • building  target=%s\n' "$target"
	printf '    • running hook  hook=bash .github/scripts/generate-completions.sh "%s"\n' "$path"
	printf '      • took: 1s\n'
	jq -cn --arg os "$os" --arg arch "$arch" --arg target "$target" --arg name "$binary" \
		--arg path "$path" '{type:"Binary",goos:$os,goarch:$arch,target:$target,name:$name,path:$path}' >&3
done 3>dist/artifacts.jsonl
jq -s . dist/artifacts.jsonl >dist/artifacts.json
jq -n --arg commit "${FIXTURE_METADATA_SOURCE:-$BENCHMARK_SOURCE}" --arg tag "$BENCHMARK_TAG" \
	'{commit:$commit,tag:$tag}' >dist/metadata.json
EOF

chmod +x bin/git bin/goreleaser
export KSAIL_PREBUILT_DIR=/path/to/unrelated/binaries TARGET=unrelated
cd source

bash "$collector" serial '' "$work/serial.json" >/dev/null
jq -e '.strategy == "serial" and .hooks != null and (.artifacts | keys ==
	["darwin-arm64","linux-amd64","linux-arm64","windows-amd64","windows-arm64"])' "$work/serial.json" >/dev/null
bash "$collector" parallel windows_arm64_v8.0 "$work/parallel.json" >/dev/null
digest=$(sha256sum dist/ksail_windows_arm64_v8.0/ksail.exe)
size=$(wc -c <dist/ksail_windows_arm64_v8.0/ksail.exe)
jq -e --arg digest "${digest%% *}" --argjson size "$size" '
	.strategy == "parallel" and .hooks != null and
	.artifacts == {"windows-arm64":{sha256:$digest,bytes:$size}}
' "$work/parallel.json" >/dev/null

FIXTURE_MISSING_HOOK=1 bash "$collector" parallel linux_amd64_v1 "$work/unknown.json" >/dev/null
jq -e 'has("hooks") and .hooks == null' "$work/unknown.json" >/dev/null
if FIXTURE_TAG_SOURCE=wrong bash "$collector" serial '' "$work/wrong-tag.json" >/dev/null 2>&1 ||
	FIXTURE_METADATA_SOURCE=wrong bash "$collector" serial '' "$work/wrong-metadata.json" >/dev/null 2>&1; then
	echo 'The collector accepted mismatched source evidence.' >&2
	exit 1
fi
[[ ! -e $work/wrong-tag.json && ! -e $work/wrong-metadata.json ]]
echo 'measure-cli-build-benchmark: all checks passed'
