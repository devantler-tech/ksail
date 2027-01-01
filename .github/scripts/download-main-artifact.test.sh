#!/usr/bin/env bash
# Exercises artifact admission with synthetic GitHub responses and a real ZIP.
set -euo pipefail

script="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)/download-main-artifact.sh"
work="$(mktemp -d "${TMPDIR:-/tmp}/download-main-artifact-test.XXXXXX")"
trap 'rm -rf "$work"' EXIT

export GITHUB_REPOSITORY=example/ksail RUNNER_TEMP="$work/tmp"
export ARTIFACT_TEST_ROOT="$work" ARTIFACT_TEST_NAME=ksail-linux-amd64
export ARTIFACT_TEST_COMMIT=0123456789abcdef0123456789abcdef01234567
mkdir -p "$work/bin" "$RUNNER_TEMP"
cat >"$work/bin/gh" <<'STUB'
#!/usr/bin/env bash
set -euo pipefail

[[ "$1" == api ]] || exit 3
endpoint=$2
shift 2
repository="repos/$GITHUB_REPOSITORY"
case "$endpoint" in
"$repository/actions/artifacts?name=$ARTIFACT_TEST_NAME&per_page=100")
	response=artifacts.json
	;;
"$repository/actions/runs/918")
	response=run.json
	;;
"$repository/compare/main...$ARTIFACT_TEST_COMMIT")
	response=compare.json
	;;
"$repository/actions/artifacts/27/zip")
	printf '%s\n' "$endpoint" >>"$ARTIFACT_TEST_ROOT/downloads"
	cat "$ARTIFACT_TEST_ROOT/artifact.zip"
	exit 0
	;;
*)
	printf 'Unexpected API endpoint: %s\n' "$endpoint" >&2
	exit 3
	;;
esac
[[ "$#" == 2 && "$1" == --jq ]] || exit 3
jq -r "$2" "$ARTIFACT_TEST_ROOT/$response"
STUB
chmod +x "$work/bin/gh"
export PATH="$work/bin:$PATH"

# ZIP containing only payload.txt with the text "verified artifact fixture".
base64 -d >"$work/artifact.zip" <<'ZIP'
UEsDBBQACAAIAKqxblcAAAAAAAAAAAAAAAALAAAAcGF5bG9hZC50eHQrSy3KTMtMTVFILCrJTEtM
LlFIy6woKS1K5QIAUEsHCH+pAE8cAAAAGgAAAFBLAQIUAxQACAAIAKqxbld/qQBPHAAAABoAAAAL
AAAAAAAAAAAAAACkgQAAAABwYXlsb2FkLnR4dFBLBQYAAAAAAQABADkAAABVAAAAAAA=
ZIP
checksum="$(sha256sum "$work/artifact.zip")"
artifact="$(jq -n --arg name "$ARTIFACT_TEST_NAME" --arg digest "sha256:${checksum%% *}" \
	--arg commit "$ARTIFACT_TEST_COMMIT" \
	'{id: 27, name: $name, digest: $digest, expired: false, created_at: "2026-01-02T00:00:00Z",
		workflow_run: {id: 918, head_sha: $commit, head_branch: "main",
			head_repository_id: 1, repository_id: 1}}')"
download="repos/$GITHUB_REPOSITORY/actions/artifacts/27/zip"

configure() {
	local change="${1:-.}" event="${2:-push}" workflow="${3:-.github/workflows/ci.yaml}" position="${4:-behind}"
	jq "{artifacts: [$change]}" <<<"$artifact" >"$work/artifacts.json"
	jq -n --arg event "$event" --arg path "$workflow" '{event: $event, path: $path}' >"$work/run.json"
	jq -n --arg status "$position" '{status: $status}' >"$work/compare.json"
}

fail() {
	printf 'FAIL: %s\n' "$*" >&2
	cat "$work/output" >&2
	exit 1
}

run() {
	local scenario="$1"
	shift
	: >"$work/downloads"
	bash "$script" "$ARTIFACT_TEST_NAME" "$work/$scenario" "$@" >"$work/output" 2>&1
}

expect_accept() {
	local scenario="$1"
	shift
	run "$scenario" "$@" || fail "$scenario refused the valid artifact"
	[[ "$(<"$work/downloads")" == "$download" ]] || fail "$scenario did not download artifact 27 by ID"
	[[ -f "$work/$scenario/payload.txt" &&
		"$(<"$work/$scenario/payload.txt")" == 'verified artifact fixture' ]] || fail "$scenario did not extract the payload"
}

expect_reject() {
	local scenario="$1" expected_download="${2:-}"
	if run "$scenario" --verified-ci-push; then
		fail "$scenario accepted an ineligible artifact"
	fi
	[[ "$(<"$work/downloads")" == "$expected_download" ]] || fail "$scenario downloaded at the wrong stage"
	[[ ! -e "$work/$scenario/payload.txt" ]] || fail "$scenario extracted an ineligible payload"
}

configure
expect_accept valid-ci-push --verified-ci-push
configure . push .github/workflows/ci.yaml identical
expect_accept current-main-head --verified-ci-push
configure '., (.id = (.id + range(100; 105)) |
	.created_at = "2026-02-01T00:00:00Z" | del(.digest))'
expect_accept older-verified-artifact --verified-ci-push

configure 'del(.digest)'
expect_reject missing-digest
configure '.digest = ("sha256:" + ("A" * 64))'
expect_reject uppercase-digest
configure '.digest = ("sha256:" + ("0" * 64))'
expect_reject mismatched-digest "$download"
configure '.name += "-different"'
expect_reject wrong-name
configure '.expired = true'
expect_reject expired
configure 'del(.expired)'
expect_reject missing-expiry-status

configure '.workflow_run.head_repository_id = 2'
expect_reject fork
configure 'del(.workflow_run.head_repository_id, .workflow_run.repository_id)'
expect_reject missing-repository-ids
configure '.workflow_run.head_branch = "feature"'
expect_reject non-main-branch
configure . push .github/workflows/ci.yaml ahead
expect_reject commit-ahead-of-main
configure . push .github/workflows/cd.yaml
expect_reject wrong-workflow
configure . pull_request
expect_reject pull-request-from-main
configure '.workflow_run.head_branch = "gh-readonly-queue/main/pr-4" | del(.digest)' merge_group
expect_reject merge-group-without-digest
expect_accept default-two-argument-mode
configure '.workflow_run.head_branch = "gh-readonly-queue/main/pr-4"' merge_group
expect_reject merge-group

[[ -z "$(ls -A "$RUNNER_TEMP")" ]] || fail "temporary files were left behind"
printf 'download-main-artifact: all cases passed\n'
