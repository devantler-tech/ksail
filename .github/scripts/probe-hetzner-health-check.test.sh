#!/usr/bin/env bash
# Exercise the probe against a stand-in for the provider. No resource is created.
set -euo pipefail

script_dir="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"
probe="${PROBE_SCRIPT:-${script_dir}/probe-hetzner-health-check.sh}"
workflow="${script_dir}/../workflows/probe-hetzner-health-check.yaml"
test_dir="$(mktemp -d)"
trap 'rm -rf -- "${test_dir:?}"' EXIT
mkdir "${test_dir}/bin"

# The provider: $STATE holds one file per resource, and $MODE picks a fault.
cat >"${test_dir}/bin/curl" <<'FAKE'
#!/usr/bin/env bash
set -euo pipefail
method=GET url='' output=/dev/null body='' code=200 auth=0
while [[ "$#" -gt 0 ]]; do
  case "$1" in
  --request) method="$2"; shift 2 ;;
  --url) url="$2"; shift 2 ;;
  --output) output="$2"; shift 2 ;;
  --data-binary) body="$(cat "${2#@}")"; shift 2 ;;
  --header) [[ "$2" != @- ]] || auth=1; shift 2 ;;
  --proto | --connect-timeout | --max-time | --write-out) shift 2 ;;
  --disable | --silent | --tlsv1.2) shift ;;
  http://*) url="$1"; shift ;;
  *) echo "unexpected argument $1" >&2; exit 99 ;;
  esac
done
case "$url" in
http://192.0.2.1:8*) [[ "$MODE" != unreachable ]] || exit 28 ;;&
http://192.0.2.1:81/) echo 421; exit ;;
http://192.0.2.1:82/seen)
  [[ "$MODE" != slow-page || -f "$STATE/open" ]] || exit 7
  [[ "$MODE" == no-record ]] ||
    printf '%s PROXY TCP4 192.0.2.7 192.0.2.9 1 2\r\nGET /check-42-80 HTTP/1.1\r\nX: 2001:db8::7 fe80::1\r\n##[error]forged\r\n::error::forged\r\n' \
      "$(jq -r '.http_status_code // 200' <<<"$PROXY_RESULT")" >"$output"
  echo 200; exit ;;
https://api.hetzner.cloud/v1/*) path="${url#https://api.hetzner.cloud/v1/}" ;;
*) exit 98 ;;
esac
[[ "$auth" == 1 && "$(cat)" == 'Authorization: Bearer fixture-token' ]] || exit 97
echo "$method $path" >>"$STATE/calls"
reply() { printf '%s' "$1" >"$output"; }
fail() { code="$1"; reply "{\"error\":{\"code\":\"$2\"}}"; }
list() {
  local items='[]' f
  for f in "$STATE/$1".*; do [[ ! -f "$f" ]] || items="$(jq -c --slurpfile i "$f" '. + $i' <<<"$items")"; done
  reply "{\"$1\":$items}"
}
once() { [[ ! -f "$STATE/once-$1" ]] || return 1; : >"$STATE/once-$1"; }
case "$method $path" in
'POST servers')
  type="$(jq -r .server_type <<<"$body")"
  if [[ "$MODE" == sold-out && "$type" == cx23 ]]; then fail 412 resource_unavailable
  elif [[ "$MODE" == no-place && "$type" == cx23 ]]; then fail 422 placement_error
  elif [[ "$MODE" == refused ]]; then fail 403 forbidden
  else
    jq -c '{id: 11, labels}' <<<"$body" >"$STATE/servers.11"
    code=201; reply '{"server":{"id":11},"root_password":"private-password"}'
    [[ "$MODE" != lost-answer ]] || { : >"$output"; code=000; }
  fi ;;
'GET servers/11')
  if once start; then reply '{"server":{"status":"initializing"}}'; else : >"$STATE/running"; reply '{"server":{"status":"running"}}'; fi ;;
'POST load_balancers')
  if [[ ! -f "$STATE/running" ]]; then fail 422 server_not_ready; printf '%s' "$code"; exit; fi
  if once balancer; then fail 409 conflict; printf '%s' "$code"; exit; fi
  jq -e '.targets[0].server.id == 11' <<<"$body" >/dev/null || exit 96
  jq -c '{id: 22, labels}' <<<"$body" >"$STATE/load_balancers.22"
  code=201; reply '{"load_balancer":{"id":22}}' ;;
'POST load_balancers/22/actions/add_service')
  if once lock; then fail 423 locked
  elif [[ "$MODE" == insists ]] && jq -e '.health_check.interval == null' <<<"$body" >/dev/null; then fail 422 invalid_input
  else echo "$body" >>"$STATE/services"; code=201; reply '{}'; fi ;;
'GET load_balancers/22')
  proxy="$PROXY_RESULT" plain="$PLAIN_RESULT"
  page='{"status":"healthy"}'
  echo poll >>"$STATE/polls"
  # The page becomes healthy later than the other two settle.
  if [[ "$MODE" == slow-page ]]; then
    if [[ "$(wc -l <"$STATE/polls")" -lt 6 ]]; then page='{"status":"unhealthy","detail":"layer4_timeout"}'; else : >"$STATE/open"; fi
  fi
  # The first read comes before the server is up.
  ! once boot || { proxy='{"status":"unhealthy","detail":"layer4_no_connection"}'; plain="$proxy"; }
  # One early reading that differs from the settled answer.
  [[ "$MODE" != settling || "$plain" != "$PLAIN_RESULT" ]] || ! once early || proxy='{"status":"unhealthy","detail":"unexpected_http_status","http_status_code":421}'
  reply "{\"load_balancer\":{\"public_net\":{\"ipv4\":{\"ip\":\"192.0.2.1\"}},\"services\":[{\"health_check\":{\"interval\":15,\"timeout\":10,\"retries\":3}}],\"targets\":[{\"health_status\":[$(jq -c '. + {listen_port: 80}' <<<"$proxy"),$(jq -c '. + {listen_port: 81}' <<<"$plain"),$(jq -c '. + {listen_port: 82}' <<<"$page")]}]}}" ;;
'GET servers?label_selector=purpose=lb-health-check-probe,run=42&per_page=50') list servers ;;
'GET load_balancers?label_selector=purpose=lb-health-check-probe,run=42&per_page=50')
  if [[ "$MODE" == unreadable ]] || { [[ "$MODE" == unreadable-once ]] && once list; }; then fail 503 unavailable; else list load_balancers; fi ;;
'DELETE '*)
  kind="${path%%/*}" id="${path##*/}"
  if [[ "$MODE" == stuck ]] || { [[ "$MODE" == locked-once ]] && once delete; }; then fail 423 locked
  else rm -- "${STATE:?}/${kind:?}.${id:?}"; code=204; fi ;;
*) exit 95 ;;
esac
# A create request that was cut off finishes after the first empty listing.
if [[ "$MODE" == late && "$method $path" == 'GET servers'* ]] && once late; then
  echo '{"id":33,"labels":{"purpose":"lb-health-check-probe","run":"42"}}' >"$STATE/servers.33"
fi
printf '%s' "$code"
FAKE
chmod +x "${test_dir}/bin/curl"

ok='{"status":"healthy"}'
status_code() { printf '{"status":"unhealthy","detail":"unexpected_http_status","http_status_code":%s}' "$1"; }
fail() {
	printf 'FAIL %s\n%s\n' "$1" "${output:-}" >&2
	exit 1
}
start() { state="$(mktemp -d "${test_dir}/state.XXXXXX")"; }
call() {
	local command="$1" mode="$2"
	status=0
	output="$(PATH="${test_dir}/bin:${PATH}" HCLOUD_TOKEN=fixture-token PROBE_RUN_ID=42 PROBE_PAUSE_SECONDS=0 \
		STATE="${state}" MODE="${mode}" PROXY_RESULT="${3:-${ok}}" PLAIN_RESULT="${4:-$(status_code 421)}" \
		bash "${probe}" "${command}" 2>&1)" || status=$?
	[[ "${output}" != *private-password* && "${output}" != *fixture-token* && "${output}" != *192.0.2.* && "${output}" != *2001:db8* ]] ||
		fail "${mode}: private data in the log"
}
expect() { [[ "${status}" -eq "$2" && "${output}" == *"$3"* ]] || fail "$1: status ${status}, expected $2 and $3"; }
left() { find "${state}" \( -name 'servers.*' -o -name 'load_balancers.*' \) | wc -l | tr -d ' '; }
emptied() {
	expect "$1" 0 'CLEANUP=EMPTY'
	[[ "$(left)" -eq 0 ]] || fail "$1: something is left"
}

# The answer.
start
call run normal
expect 'version 1' 0 'PROBE=PROVEN header=v1'
[[ "${output}" == *'ALL-UNHEALTHY=FORWARDS'* && "${output}" == *'200 PROXY TCP4 <address> <address> 1 2'*'X: <address>'* && "${output}" == *'"interval":15'* ]] || fail 'details'
[[ "${output}" == *'Timings (provider defaults)'* && "${output}" == *forged* && "${output}" != *'##['* && "${output}" != *'::'* && "${output}" == *'X: <address> <address>'* ]] || fail 'a visitor can write log commands'
[[ "$(jq -sc 'map([.listen_port, .proxyprotocol, .health_check.protocol])' "${state}/services")" == '[[80,true,"http"],[81,false,"http"],[82,false,"tcp"]]' ]] || fail 'services'
[[ "$(jq -sc 'map(.health_check | [.http.path, .interval])' "${state}/services")" == '[["/check-42-80",null],["/check-42-81",null],[null,null]]' ]] || fail 'health checks'
[[ "$(left)" -eq 2 ]] || fail 'the probe did not create exactly two resources'
start
call run normal "$(status_code 242)"
expect 'version 2' 0 'PROBE=PROVEN header=v2'
start
call run normal "$(status_code 243)"
expect 'version 1 without addresses' 0 'PROBE=PROVEN header=v1-unknown'
start
call run settling
expect 'one early reading' 0 'PROBE=PROVEN header=v1'
for code in 421 242; do
	start
	call run slow-page "$(status_code "${code}")"
	[[ "${output}" == *'ALL-UNHEALTHY=FORWARDS'* && "${output}" == *"${code} PROXY"* && "${output}" != *UNVERIFIED* ]] || fail "slow page: ${code}"
done
start
call run insists
expect 'the provider wants timings' 0 'PROBE=PROVEN header=v1'
[[ "$(jq -sc 'map(.health_check.interval)' "${state}/services")" == '[15,15,15]' ]] || fail 'timings'
[[ "${output}" == *'Timings (sent by us)'* ]] || fail 'our own timings look like the defaults'
# Healthy without the check that explains it proves nothing.
start
call run no-record
expect 'no record' 2 'reason=no-matching-check'
start
call run unreachable
expect 'unreachable' 2 'reason=no-matching-check'
[[ "${output}" == *'ALL-UNHEALTHY=UNKNOWN'* && "${output}" != *REFUSES* ]] || fail 'a failed visit was read as a refusal'
start
call run normal "$(status_code 421)"
expect 'no header' 1 'PROBE=DISPROVEN header=none'
start
call run normal "$(status_code 422)"
expect 'unknown request' 2 'PROBE=UNVERIFIED'
# A listener that calls everything healthy, or never starts, proves nothing.
start
call run normal "${ok}" "${ok}"
expect 'blind listener' 2 'reason=counter-check-failed'
start
call run normal '{"status":"unknown"}' '{"status":"unknown"}'
expect 'no listener' 2 'reason=counter-check-failed'
for mode in sold-out no-place; do
	start
	call run "${mode}"
	expect "${mode}" 0 'PROBE=PROVEN'
done
start
call run refused
expect 'refused' 2 'reason=no-server'
[[ "$(grep -c '^POST' "${state}/calls")" -eq 1 ]] || fail 'a refusal was tried again'

# Cleanup, after every way a run can end.
start
call cleanup normal
emptied 'nothing was created'
start
call run normal
call cleanup normal
emptied 'after a full run'
[[ "$(grep '^DELETE' "${state}/calls")" == $'DELETE load_balancers/22\nDELETE servers/11' ]] || fail 'deleted something else'
start
call run lost-answer
expect 'lost answer' 2 'reason=no-server'
call cleanup normal
emptied 'the create answer was lost'
for mode in locked-once unreadable-once; do
	start
	call run normal
	call cleanup "${mode}"
	emptied "${mode}"
done
# The first listing is empty and the server appears right after it.
start
call cleanup late
emptied "a server appeared late"
grep -q "^DELETE servers/33$" "${state}/calls" || fail "the late server was never seen"
for mode in stuck unreadable; do
	start
	call run normal
	call cleanup "${mode}"
	expect "${mode}" 1 'CLEANUP=INCOMPLETE'
	grep -q '^DELETE servers/11$' "${state}/calls" || fail "${mode}: the load balancer kept the server alive"
done
# Resources of another run or another owner survive, even if the filter fails.
for labels in '{}' '{"purpose":"lb-health-check-probe","run":"41"}' '{"purpose":"other","run":"42"}'; do
	start
	echo "{\"id\":99,\"labels\":${labels}}" >"${state}/servers.99"
	call cleanup normal
	expect 'foreign' 1 'CLEANUP=INCOMPLETE'
	! grep -q '^DELETE' "${state}/calls" || fail 'deleted a foreign resource'
done

# The listener itself, as it is written to the server.
output=''
listener="${test_dir}/answer"
seen="${test_dir}/seen"
sed -n '/^      #!\/bin\/bash$/,/^  - path:/p' "${probe}" | sed '$d; s/^      //' |
	sed "s|CHECK_PATH|/check-42|; s|/run/answer/seen|${seen}|" >"${listener}"
answers() {
	local want="$1" got
	got="$(printf '%b' "$2" | bash "${listener}" 2>/dev/null | head -n 1 | tr -d '\r')"
	[[ "${got}" == "HTTP/1.1 ${want} Probe" ]] || fail "listener: expected ${want}, got ${got}"
}
kept() { [[ -s "${seen}" && "$(<"${seen}")" == "$1 "*'GET /check-42-80 HTTP/1.'* ]] || fail "listener: did not keep a check with $1"; }
request='GET /check-42-80 HTTP/1.1\r\nHost: a\r\n\r\n'
answers 421 'GET /check-42-81 HTTP/1.1\r\n\r\n'
[[ ! -e "${seen}" ]] || fail 'the listener kept a check of the second service'
answers 421 "${request}"
kept 421
answers 243 "PROXY UNKNOWN\r\n${request}"
kept 243
answers 242 "\r\n\r\n\0\r\nQUIT\n!\0021\0000\0014AAAABBBBCCDD${request}"
kept 242
answers 422 "PROXY WRONG\r\n${request}"
kept 422
answers 200 'PROXY TCP4 192.0.2.7 192.0.2.9 4242 80\r\nGET /check-42-80 HTTP/1.0\r\n\r\n'
kept 200
answers 422 '\r\nstray\r\n\r\n'
answers 200 'PROXY TCP4 192.0.2.7 192.0.2.9 4242 80\r\nGET /stray HTTP/1.1\r\n\r\n'
kept 200
[[ "$(printf 'GET /seen HTTP/1.1\r\n\r\n' | bash "${listener}")" == *'200 PROXY TCP4 '* ]] || fail 'the listener does not show the check'


# On a disposable Linux machine, start the listener exactly as the server does.
if [[ "${PROBE_TEST_SYSTEMD:-}" == 1 ]]; then
	setup="${test_dir}/setup.yaml"
	HCLOUD_TOKEN=fixture-token PROBE_RUN_ID=42 bash "${probe}" user-data >"${setup}"
	for index in 0 1 2; do
		path="$(yq ".write_files[${index}].path" "${setup}")"
		yq ".write_files[${index}].content" "${setup}" | sudo install -m "$(yq ".write_files[${index}].permissions // \"0644\"" "${setup}")" /dev/stdin "${path}"
	done
	yq ".runcmd[]" "${setup}" | sudo bash -e
	served() { curl --silent --max-time 10 "$@"; }
	[[ "$(served -o /dev/null -w "%{http_code}" http://127.0.0.1:8080/check-42-80)" == 421 ]] || fail "service: a check without the header"
	[[ "$(served --haproxy-protocol -o /dev/null -w "%{http_code}" http://127.0.0.1:8080/check-42-80)" == 200 ]] || fail "service: a check with the header"
	[[ "$(served http://127.0.0.1:8080/seen)" == *"200 PROXY TCP4 "*"GET /check-42-80 HTTP/1.1"*"Host: 127.0.0.1:8080"* ]] || fail "service: the check was not kept"
fi

# The workflow must always clean up, in a job that creates nothing.
cleanup_job="$(sed -n '/^  cleanup:/,$p' "${workflow}")"
[[ "${cleanup_job}" == *"if: always() && github.ref == 'refs/heads/main'"* &&
	"${cleanup_job}" == *'probe-hetzner-health-check.sh cleanup'* && "${cleanup_job}" != *'health-check.sh run'* ]] ||
	fail 'the cleanup job can be skipped or creates resources'
[[ "$(sed -n '/^concurrency:/{n;p;}' "${workflow}")" == '  group: system-test-hetzner' ]] || fail 'the workflow does not share the project lock'
minutes=0
while read -r job_minutes; do minutes=$((minutes + job_minutes)); done < <(sed -n 's/^    timeout-minutes: //p' "${workflow}")
[[ "${minutes}" -gt 0 && "${minutes}" -le 30 ]] || fail "the jobs may run ${minutes} minutes"

echo 'PASS: the probe reads the right answer and leaves nothing behind'
