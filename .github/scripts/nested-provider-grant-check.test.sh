#!/usr/bin/env bash
# Runs the nested-provider action's own script with fake tools. On a Hetzner host the test must
# fail when a firewall grant could not be checked, for example because the token is missing.
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
scratch="$(mktemp -d)"
trap 'rm -rf -- "${scratch}"' EXIT
mkdir -p "${scratch}/bin" "${scratch}/workspace/.github/scripts"

yq -er '.runs.steps[0].run' "${root}/.github/actions/ksail-test-kubernetes-provider/action.yaml" |
	sed "s#/tmp/ksail-system-test-logs#${scratch}/logs#" >"${scratch}/action.sh"
cp "${root}/.github/scripts/verify-nested-api-grant.sh" "${scratch}/workspace/.github/scripts/"

cat >"${scratch}/bin/ksail" <<'FAKE'
#!/usr/bin/env bash
exit 0
FAKE
cat >"${scratch}/bin/timeout" <<'FAKE'
#!/usr/bin/env bash
while [[ "$1" == --* ]]; do shift; done
shift
exec "$@"
FAKE
cat >"${scratch}/bin/kubectl" <<'FAKE'
#!/usr/bin/env bash
case "$*" in
*current-context) echo host ;;
*--raw=/readyz*) echo ok ;;
*'config view'*) echo https://203.0.113.7:31234 ;;
esac
FAKE
# The first read of each nested cluster shows its grant, the second one shows it removed.
cat >"${scratch}/bin/curl" <<'FAKE'
#!/usr/bin/env bash
cat >/dev/null
while [[ "$#" -gt 0 ]]; do
	[[ "$1" != --output ]] || out="$2"
	shift
done
host='{"direction":"in","protocol":"tcp","port":"6443","source_ips":["0.0.0.0/0"],"description":"api"}'
grant='{"direction":"in","protocol":"tcp","port":"31234","source_ips":["0.0.0.0/0"],"description":"KSail nested API: vcluster-nested-vcluster-42"}'
if [[ -e "${READS}" ]]; then rules="${host}"; else rules="${host},${grant}"; fi
touch "${READS}"
printf '{"firewalls":[{"rules":[%s]}],"meta":{"pagination":{"next_page":null}}}' "${rules}" >"${out}"
FAKE
chmod +x "${scratch}/bin/"*

# expect NAME STATUS TEXT HOST_PROVIDER TOKEN
expect() {
	local output status=0
	rm -f "${scratch}/reads"
	output="$(PATH="${scratch}/bin:${PATH}" READS="${scratch}/reads" GITHUB_RUN_ID=42 \
		GITHUB_WORKSPACE="${scratch}/workspace" DISTRIBUTIONS=VCluster TIMEOUT=5 CNI='' \
		ASSERT_K3K_SERVER_CREATOR=false HOST_PROVIDER="$4" HCLOUD_TOKEN="$5" \
		bash "${scratch}/action.sh" 2>&1)" || status=$?
	if [[ "${status}" -ne "$2" || "${output}" != *"$3"* ]]; then
		printf 'FAIL: %s: wanted exit %s with %q, got exit %s\n%s\n' "$1" "$2" "$3" "${status}" "${output}" >&2
		exit 1
	fi
}

expect 'Hetzner, grants checked' 0 'NESTED-API-GRANT=OK expected=absent' Hetzner fixture-token
expect 'Hetzner, no token' 1 'NESTED-API-GRANT=UNVERIFIED reason=missing-token' Hetzner ''
expect 'Docker, no grant to check' 0 'Passed: 1 / 1' Docker ''

# The caller must say which provider hosts the nested clusters, or no grant is checked at all.
yq -e '.runs.steps[] | select(.uses == "*ksail-test-kubernetes-provider") |
	.with."host-provider" == "${{ inputs.provider }}"' \
	"${root}/.github/actions/ksail-system-test/action.yaml" >/dev/null ||
	{ echo 'FAIL: the system test does not pass its provider to the nested-provider test' >&2; exit 1; }

echo 'PASS: nested-provider grant check cases'
