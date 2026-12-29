#!/usr/bin/env bash
# Tries the report with a fake gh. It reaches no real server and opens no real issue.
set -euo pipefail

script_dir="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"
tmp_dir="$(mktemp -d)"
trap 'rm -rf -- "${tmp_dir}"' EXIT
mkdir "${tmp_dir}/bin"

# Fake gh. It answers a search with the issues in issues.json, through the real jq, and notes
# every write.
cat >"${tmp_dir}/bin/gh" <<'FAKE'
#!/usr/bin/env bash
set -euo pipefail
if [[ "$1" == api ]]; then
	[[ "$*" == *'state=open'*'creator=github-actions%5Bbot%5D'* && "$4" == --jq ]] || exit 9
	[[ -z "${FAIL_SEARCH:-}" ]] || exit 1
	jq -r "$5" "${FAKE_DIR}/issues.json"
	exit
fi
printf '%s\n' "$*" >>"${FAKE_DIR}/writes"
FAKE
chmod +x "${tmp_dir}/bin/gh"

fail() {
	printf 'FAIL: %s\n--- written ---\n' "$1" >&2
	cat "${tmp_dir}/writes" >&2
	exit 1
}

# report RESULT INVENTORY ISSUES: runs the reporter and leaves what it wrote in writes.
report() {
	: >"${tmp_dir}/writes"
	printf '%s\n' "$2" >"${tmp_dir}/inventory"
	printf '%s\n' "$3" >"${tmp_dir}/issues.json"
	CLEANUP_RESULT="$1" FAKE_DIR="${tmp_dir}" PATH="${tmp_dir}/bin:${PATH}" \
		GITHUB_SERVER_URL=https://github.com GITHUB_REPOSITORY=o/r GITHUB_RUN_ID=42 \
		bash "${script_dir}/report-failed-hetzner-cleanup.sh" "${tmp_dir}/inventory" >"${tmp_dir}/output"
}

has() { grep -Fq -- "$1" "${tmp_dir}/writes" || fail "missing: $1"; }
hasnt() { ! grep -Fq -- "$1" "${tmp_dir}/writes" || fail "must not be there: $1"; }

readonly left=$'FAMILY server NONEMPTY count=2\nFAMILY primary-ip NONEMPTY count=1\nFAMILY volume EMPTY count=0\nHETZNER-INVENTORY=NONEMPTY families=10'
readonly unread=$'FAMILY server UNVERIFIED reason=http-500\nFAMILY volume NONEMPTY count=1\nHETZNER-INVENTORY=UNVERIFIED families=10'
readonly none='[]'
readonly reported='[
  {"number": 6, "body": null},
  {"number": 7, "body": "<!-- hetzner-cleanup-failed -->", "pull_request": {}},
  {"number": 8, "body": "something else"},
  {"number": 9, "body": "earlier report\n\n<!-- hetzner-cleanup-failed -->"}
]'

# A good clean-up is no news, also when the tests failed.
report success "${left}" "${none}"
[[ ! -s "${tmp_dir}/writes" ]] || fail 'a good clean-up was reported'

for result in failure cancelled; do
	report "${result}" "${left}" "${none}"
	has 'issue create --repo o/r --title The clean-up after the weekly Hetzner test failed'
	has "ended with \`${result}\`. [See the run](https://github.com/o/r/actions/runs/42)"
	has '*Re-run job*'
	has '<!-- hetzner-cleanup-failed -->'
	has '- server'
	has '- primary-ip'
	hasnt '- volume'
	hasnt 'count='
	hasnt 'issue comment'
done

# A second failure goes to the open report.
report failure "${left}" "${reported}"
has 'issue comment 9 --repo o/r --body It happened again.'
hasnt 'issue create'

report failure "${unread}" "${none}"
has 'could not be read in full, so assume that servers are still running.'
has '- volume'
hasnt '- server'

report cancelled '' "${none}"
has 'could not be read in full'

report failure 'HETZNER-INVENTORY=EMPTY families=10' "${none}"
has 'Nothing is left in the test project'

# Without an answer about the open reports, the job fails instead of opening a second one.
if (export FAIL_SEARCH=1 && report failure "${left}" "${none}"); then
	fail 'a failed search was taken for no open report'
fi
[[ ! -s "${tmp_dir}/writes" ]] || fail 'something was written after a failed search'

echo 'The report of a failed Hetzner clean-up: all cases passed.'
