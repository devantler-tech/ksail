#!/usr/bin/env bash
# Check one nested cluster's API grant on its Hetzner host firewall (ksail#8411).
#
# A nested API that answers only proves that some rule lets the runner in. This reads the rules
# themselves, so a trial also shows that the grant is exact and that deletion removes it.
#
#   verify-nested-api-grant.sh present <nested-namespace> <advertised-api-url>
#   verify-nested-api-grant.sh absent  <nested-namespace>
#
# Exit 0: the grant is as expected. 1: it is not. 2: the firewalls could not be read.
# It only reads, and it never prints an address, a rule or a provider response.
set -euo pipefail
umask 077

unverified() {
	echo "NESTED-API-GRANT=UNVERIFIED reason=$1"
	exit 2
}

mode="${1:-}"
namespace="${2:-}"
port=''
[[ "${namespace}" =~ ^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$ ]] || unverified invalid-namespace
case "${mode}:$#" in
present:3)
	[[ "$3" =~ ^https://[^/]+:([0-9]{1,5})/?$ ]] || unverified invalid-api-url
	port="${BASH_REMATCH[1]}"
	;;
absent:2) ;;
*) unverified usage ;;
esac
[[ -n "${HCLOUD_TOKEN:-}" && "${HCLOUD_TOKEN}" != *[$'\r\n']* ]] || unverified missing-token

scratch="$(mktemp -d)" || unverified no-scratch
trap 'rm -rf -- "${scratch}"' EXIT

# Keep the credential out of argv and ignore any ambient curl configuration.
printf 'Authorization: Bearer %s\n' "${HCLOUD_TOKEN}" |
	curl --disable --fail --silent --proto '=https' --tlsv1.2 \
		--connect-timeout 10 --max-time 20 --retry 3 --retry-all-errors --retry-max-time 60 --header @- \
		--url 'https://api.hetzner.cloud/v1/firewalls?per_page=50' \
		--output "${scratch}/firewalls.json" 2>/dev/null || unverified read-failed

# One page holds every firewall of the trial project. More pages mean the list is incomplete.
# Without the host's own API rule this is the wrong project, and an absent grant proves nothing.
result="$(jq -er --arg mode "${mode}" --arg port "${port}" \
	--arg description "KSail nested API: ${namespace}" '
  if (.firewalls | type) != "array" or (.meta.pagination | type) != "object" or
    .meta.pagination.next_page != null then error("incomplete list") else . end |
  if any(.firewalls[].rules[]; .direction == "in" and .protocol == "tcp" and .port == "6443")
  then . else error("no host firewall") end |
  [.firewalls[] |
    ([.rules[] | select(.direction == "in" and .protocol == "tcp" and .port == "6443") |
      .source_ips[]] | unique) as $host |
    .rules[] | select(.description == $description) |
    {direction, protocol, port, sources: (.source_ips | unique), host: $host}
  ] as $grants |
  if $mode == "absent" then
    if ($grants | length) == 0 then "OK" else "still-present" end
  elif ($grants | length) != 1 then "found-\($grants | length)-grants"
  elif $grants[0].direction != "in" or $grants[0].protocol != "tcp" or $grants[0].port != $port
  then "wrong-port"
  elif ($grants[0].sources | length) == 0 or $grants[0].sources != $grants[0].host
  then "wrong-sources"
  else "OK" end
' "${scratch}/firewalls.json" 2>/dev/null)" || unverified invalid-response

if [[ "${result}" != OK ]]; then
	echo "NESTED-API-GRANT=WRONG expected=${mode} reason=${result}"
	exit 1
fi
echo "NESTED-API-GRANT=OK expected=${mode}"
