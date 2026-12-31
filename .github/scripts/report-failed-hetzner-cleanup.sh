#!/usr/bin/env bash
# Report a failed clean-up of the scheduled Hetzner test on its own, apart from failed tests:
# servers that stay keep costing money. The first failure opens an issue. Later ones add a
# comment to it, for as long as it is open.
#
# usage: report-failed-hetzner-cleanup.sh <file with the output of verify-hetzner-absence.sh>
set -euo pipefail

inventory="$1"
result="${CLEANUP_RESULT:?}"
marker='<!-- hetzner-cleanup-failed -->'
run="${GITHUB_SERVER_URL:?}/${GITHUB_REPOSITORY:?}/actions/runs/${GITHUB_RUN_ID:?}"

if [[ "${result}" == success ]]; then
	echo 'The clean-up succeeded, so there is nothing to report.'
	exit 0
fi

# Only the kinds are named. The repository is public, so no name, address or ID goes into an issue.
kinds="$(sed -nE 's/^FAMILY ([a-z-]+) NONEMPTY count=[0-9]+$/- \1/p' "${inventory}")"
if grep -q '^HETZNER-INVENTORY=EMPTY ' "${inventory}"; then
	left='Nothing is left in the test project, so nothing keeps costing money.'
elif grep -q '^HETZNER-INVENTORY=NONEMPTY ' "${inventory}"; then
	left=$'These kinds of resources are left in the test project:\n\n'"${kinds}"
else
	left='What is left could not be read in full, so assume that servers are still running.'
	[[ -z "${kinds}" ]] || left+=$' These kinds were seen:\n\n'"${kinds}"
fi

body="$(
	cat <<BODY
The clean-up after the weekly Hetzner test ended with \`${result}\`. [See the run](${run}).

${left}

**What to do**

1. Open the run, find the job *Cleanup Hetzner Resources* and choose *Re-run job* beside it. That repeats the clean-up, not the tests.
2. Run *Verify Hetzner Resource Absence* on \`main\`. When it says \`EMPTY\`, close this issue.
BODY
)"

# The marker finds the open report. Only the workflow's own issues count, because anybody can
# write the marker into theirs.
open="$(gh api --paginate \
	"repos/${GITHUB_REPOSITORY}/issues?state=open&per_page=100&creator=github-actions%5Bbot%5D" \
	--jq ".[] | select(.pull_request | not) | select((.body // \"\") | contains(\"${marker}\")) | .number")"
open="${open%%$'\n'*}"

if [[ -n "${open}" ]]; then
	gh issue comment "${open}" --repo "${GITHUB_REPOSITORY}" --body "It happened again. ${body}"
else
	gh issue create --repo "${GITHUB_REPOSITORY}" \
		--title 'The clean-up after the weekly Hetzner test failed' --body "${body}"$'\n\n'"${marker}"
fi
