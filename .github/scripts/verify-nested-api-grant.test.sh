#!/usr/bin/env bash
set -euo pipefail

here="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"
scratch="$(mktemp -d)"
trap 'rm -rf -- "${scratch}"' EXIT
mkdir "${scratch}/bin"

cat >"${scratch}/bin/curl" <<'CURL'
#!/usr/bin/env bash
set -euo pipefail
[[ "$(cat)" == 'Authorization: Bearer fixture-token' ]] || exit 91
[[ "$*" != *fixture-token* ]] || exit 92
output='' url=''
while (($#)); do
	case "$1" in
	--output) output="$2"; shift ;;
	--url) url="$2"; shift ;;
	esac
	shift
done
[[ "${url}" == 'https://api.hetzner.cloud/v1/firewalls?per_page=50' ]] || exit 93
[[ -z "${FIXTURE_CURL_EXIT:-}" ]] || exit "${FIXTURE_CURL_EXIT}"
cp "${FIXTURE_RESPONSE}" "${output}"
CURL
chmod +x "${scratch}/bin/curl"

# firewalls <nested rules> [next page]: a host firewall with the given rules after its own.
firewalls() {
	jq -n --argjson nested "$1" --argjson next "${2:-null}" '
    {firewalls: [{name: "host", rules: ([
      {direction: "in", protocol: "tcp", port: "6443", source_ips: ["192.0.2.0/24", "198.51.100.0/24"], description: "Kubernetes API"},
      {direction: "in", protocol: "icmp", port: null, source_ips: ["0.0.0.0/0"], description: "ICMP"}
    ] + $nested)}], meta: {pagination: {next_page: $next}}}' >"${scratch}/response.json"
}

# grant <namespace> <port> <sources>
grant() {
	jq -cn --arg d "KSail nested API: $1" --arg p "$2" --argjson s "$3" \
		'{direction: "in", protocol: "tcp", port: $p, source_ips: $s, description: $d}'
}

# expect <exit code> <output line> <arguments...>
expect() {
	local want_code="$1" want_line="$2" code=0 line
	shift 2
	line="$(HCLOUD_TOKEN="${TOKEN-fixture-token}" FIXTURE_RESPONSE="${scratch}/response.json" \
		PATH="${scratch}/bin:${PATH}" bash "${here}/verify-nested-api-grant.sh" "$@" 2>&1)" || code=$?
	if [[ "${code}" != "${want_code}" || "${line}" != "${want_line}" ]]; then
		printf 'FAIL: %s\n  want %s %s\n  got  %s %s\n' "$*" "${want_code}" "${want_line}" "${code}" "${line}" >&2
		exit 1
	fi
}

host='["198.51.100.0/24","192.0.2.0/24"]'
url=https://203.0.113.7:31234
mine="$(grant ksail-nested 31234 "${host}")"
other="$(grant k3k-other 32000 "${host}")"

firewalls "[${mine},${other}]"
expect 0 'NESTED-API-GRANT=OK expected=present' present ksail-nested "${url}"
expect 1 'NESTED-API-GRANT=WRONG expected=absent reason=still-present' absent ksail-nested
expect 1 'NESTED-API-GRANT=WRONG expected=present reason=wrong-port' present ksail-nested https://203.0.113.7:31235

firewalls "[${other}]"
expect 0 'NESTED-API-GRANT=OK expected=absent' absent ksail-nested
expect 1 'NESTED-API-GRANT=WRONG expected=present reason=found-0-grants' present ksail-nested "${url}"

firewalls "[${mine},${mine}]"
expect 1 'NESTED-API-GRANT=WRONG expected=present reason=found-2-grants' present ksail-nested "${url}"

for sources in '["0.0.0.0/0"]' '["192.0.2.0/24"]' '[]'; do
	firewalls "[$(grant ksail-nested 31234 "${sources}")]"
	expect 1 'NESTED-API-GRANT=WRONG expected=present reason=wrong-sources' present ksail-nested "${url}"
done

# An answer that may be incomplete proves nothing, for an absent grant least of all.
firewalls '[]' 2
expect 2 'NESTED-API-GRANT=UNVERIFIED reason=invalid-response' absent ksail-nested
jq -n '{firewalls: [], meta: {pagination: {next_page: null}}}' >"${scratch}/response.json"
expect 2 'NESTED-API-GRANT=UNVERIFIED reason=invalid-response' absent ksail-nested
echo '{}' >"${scratch}/response.json"
expect 2 'NESTED-API-GRANT=UNVERIFIED reason=invalid-response' absent ksail-nested
: >"${scratch}/response.json"
expect 2 'NESTED-API-GRANT=UNVERIFIED reason=invalid-response' absent ksail-nested
FIXTURE_CURL_EXIT=22 expect 2 'NESTED-API-GRANT=UNVERIFIED reason=read-failed' absent ksail-nested
TOKEN='' expect 2 'NESTED-API-GRANT=UNVERIFIED reason=missing-token' absent ksail-nested
expect 2 'NESTED-API-GRANT=UNVERIFIED reason=invalid-api-url' present ksail-nested https://203.0.113.7
expect 2 'NESTED-API-GRANT=UNVERIFIED reason=usage' present ksail-nested
expect 2 'NESTED-API-GRANT=UNVERIFIED reason=invalid-namespace' absent 'ksail nested'

echo 'PASS: exact grant, its removal, wider or missing sources, and unreadable or incomplete lists'
