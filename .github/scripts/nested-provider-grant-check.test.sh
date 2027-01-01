#!/usr/bin/env bash
# Runs the nested-provider action with fake tools to exercise its Hetzner firewall grant checks.
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
action="${root}/.github/actions/ksail-test-kubernetes-provider/action.yaml"
scratch="$(mktemp -d)"
trap 'rm -rf -- "${scratch}"' EXIT
mkdir -p "${scratch}/bin" "${scratch}/workspace/.github/scripts"

yq -er '.runs.steps[0].run' "${action}" |
	sed "s#/tmp/ksail-system-test-logs#${scratch}/logs#" >"${scratch}/action.sh"
cp "${root}/.github/scripts/verify-nested-api-grant.sh" "${scratch}/workspace/.github/scripts/"

cat >"${scratch}/bin/ksail" <<'FAKE'
#!/usr/bin/env bash
set -euo pipefail
touch "${FIXTURE}/ksail-called"
name=nested-vcluster
if [[ "${HOST_PROVIDER}" == Hetzner ]]; then name+=-42; fi
[[ "$1" == cluster && "$*" == *" --name ${name} "* ]] || exit 99
case "$2" in
create) touch "${FIXTURE}/grant" ;;
info) ;;
delete) rm -f -- "${FIXTURE}/grant" ;;
*) exit 99 ;;
esac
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
'config current-context') echo host ;;
*'get --raw=/readyz '*) echo ok ;;
*'config view '*) echo https://203.0.113.7:31234 ;;
'config use-context host'|*'rollout status deployment/coredns '*|*'get namespace '*) ;;
*) exit 99 ;;
esac
FAKE

cat >"${scratch}/bin/curl" <<'FAKE'
#!/usr/bin/env bash
set -euo pipefail
[[ "${HOST_PROVIDER}" == Hetzner && "$(cat)" == 'Authorization: Bearer fixture-token' ]] || exit 91
out=''
while [[ "$#" -gt 0 ]]; do
	if [[ "$1" == --output ]]; then out="$2"; fi
	shift
done
rules='{"direction":"in","protocol":"tcp","port":"6443","source_ips":["192.0.2.0/24"],"description":"api"}'
if [[ -e "${FIXTURE}/grant" ]]; then
	rules+=',{"direction":"in","protocol":"tcp","port":"31234","source_ips":["192.0.2.0/24"],"description":"KSail nested API: vcluster-nested-vcluster-42"}'
fi
printf '{"firewalls":[{"rules":[%s]}],"meta":{"pagination":{"next_page":null}}}' "${rules}" >"${out}"
FAKE
chmod +x "${scratch}/bin/"*

# expect NAME STATUS HOST_PROVIDER RUN_ID TOKEN TEXT...
expect() {
	local name="$1" expected_status="$2" provider="$3" run_id="$4" token="$5"
	local output status=0 expected_text
	shift 5
	rm -f -- "${scratch}/grant" "${scratch}/ksail-called"
	output="$(PATH="${scratch}/bin:${PATH}" FIXTURE="${scratch}" GITHUB_RUN_ID="${run_id}" \
		GITHUB_WORKSPACE="${scratch}/workspace" DISTRIBUTIONS=VCluster TIMEOUT=5 CNI='' \
		DOCKERHUB_USERNAME='' DOCKERHUB_TOKEN='' GHCR_USERNAME='' GHCR_TOKEN='' \
		ASSERT_K3K_SERVER_CREATOR=false HOST_PROVIDER="${provider}" HCLOUD_TOKEN="${token}" \
		bash "${scratch}/action.sh" 2>&1)" || status=$?
	if [[ "${status}" -ne "${expected_status}" ]]; then
		printf 'FAIL: %s: wanted exit %s, got exit %s\n%s\n' "${name}" "${expected_status}" "${status}" "${output}" >&2
		exit 1
	fi
	for expected_text in "$@"; do
		if [[ "${output}" != *"${expected_text}"* ]]; then
			printf 'FAIL: %s: wanted %q\n%s\n' "${name}" "${expected_text}" "${output}" >&2
			exit 1
		fi
	done
}

expect 'Hetzner, grants checked' 0 Hetzner 42 fixture-token \
	'NESTED-API-GRANT=OK expected=present' 'NESTED-API-GRANT=OK expected=absent'
expect 'Hetzner, no token' 1 Hetzner 42 '' \
	'NESTED-API-GRANT=UNVERIFIED reason=missing-token' 'API grant check FAILED' 'API grant removal FAILED'
for run_id in '' 'invalid-42'; do
	expect "Hetzner, invalid run ID '${run_id}'" 64 Hetzner "${run_id}" fixture-token \
		'Hetzner nested tests require a numeric GITHUB_RUN_ID'
	if [[ -e "${scratch}/ksail-called" ]]; then
		echo 'FAIL: invalid run ID reached KSail' >&2
		exit 1
	fi
done
expect 'Docker, no token' 0 Docker '' '' 'Passed: 1 / 1'
expect 'Docker, ambient token' 0 Docker '' fixture-token 'Passed: 1 / 1'

EXPECTED_INPUT="\${{ inputs.provider }}" yq -e '
	.runs.steps[] | select(.uses == "*ksail-test-kubernetes-provider") |
	.with."host-provider" == strenv(EXPECTED_INPUT)' \
	"${root}/.github/actions/ksail-system-test/action.yaml" >/dev/null ||
	{
		echo 'FAIL: the system test does not pass its provider to the nested-provider test' >&2
		exit 1
	}
EXPECTED_INPUT="\${{ inputs.host-provider }}" yq -e '
	.runs.steps[0].env.HOST_PROVIDER == strenv(EXPECTED_INPUT)' "${action}" >/dev/null ||
	{
		echo 'FAIL: the nested-provider test does not expose its host provider to the script' >&2
		exit 1
	}

echo 'PASS: nested-provider grant check cases'
