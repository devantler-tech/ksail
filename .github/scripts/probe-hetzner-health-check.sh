#!/usr/bin/env bash
# Answer one question the provider doesn't document: does a load balancer's HTTP
# health check start with a PROXY header when the service has PROXY protocol on?
#
#   probe-hetzner-health-check.sh run      create one server and one load balancer, read the answer
#   probe-hetzner-health-check.sh cleanup  delete what this run created, and prove it is gone
#   probe-hetzner-health-check.sh user-data  print the server's setup, for the test
#
# Everything carries this run's label. Cleanup deletes nothing without it, and
# works from the label alone, so it also finds what a cancelled run left behind.
set -uo pipefail
umask 077

readonly purpose=lb-health-check-probe
readonly pause="${PROBE_PAUSE_SECONDS:-10}"

if [[ -z "${HCLOUD_TOKEN:-}" || "${HCLOUD_TOKEN}" == *$'\n'* || "${HCLOUD_TOKEN}" == *$'\r'* ||
	! "${PROBE_RUN_ID:-}" =~ ^[0-9]+$ ]]; then
	echo 'PROBE=UNVERIFIED reason=missing-prerequisite'
	exit 2
fi
readonly selector="purpose=${purpose},run=${PROBE_RUN_ID}"
readonly check_path="/check-${PROBE_RUN_ID}"

work_dir="$(mktemp -d)" || exit 2
trap 'rm -rf -- "${work_dir}"' EXIT
readonly response="${work_dir}/response.json"

# Prints the HTTP status, 000 when there was no answer. The response can hold a
# generated root password, so it is never printed.
api() {
	local method="$1" path="$2" body="${3:-}" status
	local args=(--disable --silent --proto '=https' --tlsv1.2 --connect-timeout 10 --max-time 30
		--request "${method}" --header @- --output "${response}" --write-out '%{http_code}')
	: >"${response}"
	if [[ -n "${body}" ]]; then
		printf '%s' "${body}" >"${work_dir}/body.json"
		args+=(--header 'Content-Type: application/json' --data-binary "@${work_dir}/body.json")
	fi
	status="$(printf 'Authorization: Bearer %s\n' "${HCLOUD_TOKEN}" |
		curl "${args[@]}" --url "https://api.hetzner.cloud/v1/${path}" 2>/dev/null)" || status=000
	printf '%s' "${status}"
}

error_code() { jq -r '.error.code // "none"' "${response}" 2>/dev/null || echo unreadable; }

labels() { jq -nc --arg purpose "${purpose}" --arg run "${PROBE_RUN_ID}" '{purpose: $purpose, run: $run}'; }

# The listener answers each kind of check with its own status:
#   200 PROXY version 1, 242 PROXY version 2, 421 no PROXY header, 422 anything else
# It keeps the last check it saw and shows it under /seen. Only a request for
# this run's own path counts as a check, so a stray visitor can't replace it.
user_data() {
	sed "s|CHECK_PATH|${check_path}|" <<'CLOUD_CONFIG'
#cloud-config
ssh_pwauth: false
write_files:
  - path: /usr/local/bin/answer
    permissions: "0755"
    content: |
      #!/bin/bash
      export LC_ALL=C
      code=422 body='' seen=/run/answer/seen
      IFS= read -r -t 5 line
      case "$line" in
      "PROXY TCP4 "* | "PROXY TCP6 "*)
        IFS= read -r -t 5 line
        [[ "$line" != "GET "* ]] || code=200
        ;;
      "GET "*) code=421 ;;
      $'\r')
        for _ in 1 2 3; do IFS= read -r -t 5 line; done
        [[ "$line" != QUIT ]] || code=242
        ;;
      esac
      request="$line"
      while IFS= read -r -t 1 line && [[ -n "${line%$'\r'}" ]]; do request+=$'\n'"$line"; done
      case "$request" in
      "GET CHECK_PATH "*) [[ "$code" != 200 ]] || printf '%s\n' "$request" >"$seen" ;;
      "GET /seen "*) code=200 body="$(cat "$seen" 2>/dev/null)" ;;
      esac
      printf 'HTTP/1.1 %s Probe\r\nContent-Length: %s\r\nConnection: close\r\n\r\n%s' "$code" "${#body}" "$body"
  - path: /etc/systemd/system/answer.socket
    content: |
      [Socket]
      ListenStream=8080
      Accept=yes
      [Install]
      WantedBy=sockets.target
  - path: /etc/systemd/system/answer@.service
    content: |
      [Service]
      ExecStart=-/usr/local/bin/answer
      StandardInput=socket
      StandardError=journal
      User=nobody
      RuntimeMaxSec=30
runcmd:
  - systemctl disable --now ssh.socket ssh.service || true
  - install -d -o nobody /run/answer
  - systemctl daemon-reload
  - systemctl enable --now answer.socket
CLOUD_CONFIG
}

create_server() {
	local type status body
	# Try the second type only when the first is sold out.
	for type in cx23 cax11; do
		body="$(jq -nc --arg name "${purpose}-${PROBE_RUN_ID}" --arg type "${type}" --argjson labels "$(labels)" \
			--arg user_data "$(user_data)" \
			'{name: $name, server_type: $type, image: "debian-13", location: "fsn1", labels: $labels, user_data: $user_data}')"
		status="$(api POST servers "${body}")"
		if [[ "${status}" == 201 ]]; then
			jq -er '.server.id' "${response}"
			return
		fi
		echo "Server type ${type}: status ${status}, $(error_code)" >&2
		[[ "$(error_code)" == resource_unavailable ]] || return 1
	done
	return 1
}

# The same fields the Kubernetes integration sends: no interval, timeout or
# retries, so the provider's defaults apply and can be read back.
add_service() {
	local id="$1" port="$2" proxy="$3" protocol="$4" body status
	body="$(jq -nc --argjson port "${port}" --argjson proxy "${proxy}" --arg protocol "${protocol}" --arg path "${check_path}" '{
    protocol: "tcp", listen_port: $port, destination_port: 8080, proxyprotocol: $proxy,
    health_check: ({protocol: $protocol, port: 8080} +
      if $protocol == "http" then {http: {path: $path, status_codes: ["200"]}} else {} end)}')"
	for _ in {1..12}; do
		status="$(api POST "load_balancers/${id}/actions/add_service" "${body}")"
		[[ "${status}" != 201 ]] || return 0
		# The load balancer is locked while it is still being set up.
		[[ "$(error_code)" == locked ]] || break
		sleep "${pause}"
	done
	echo "Service ${port}: status ${status}, $(error_code)" >&2
	return 1
}

run() {
	local server balancer body status checks='' with without address answer
	server="$(create_server)" && [[ "${server}" =~ ^[0-9]+$ ]] || {
		echo 'PROBE=UNVERIFIED reason=no-server'
		return 2
	}
	body="$(jq -nc --arg name "${purpose}-${PROBE_RUN_ID}" --argjson labels "$(labels)" --argjson server "${server}" '{
    name: $name, load_balancer_type: "lb11", location: "fsn1", labels: $labels,
    targets: [{type: "server", server: {id: $server}, use_private_ip: false}]}')"
	status="$(api POST load_balancers "${body}")"
	if [[ "${status}" != 201 ]] || ! balancer="$(jq -er '.load_balancer.id | numbers' "${response}")"; then
		echo "Load balancer: status ${status}, $(error_code)" >&2
		echo 'PROBE=UNVERIFIED reason=no-load-balancer'
		return 2
	fi
	if ! add_service "${balancer}" 80 true http || ! add_service "${balancer}" 81 false http ||
		! add_service "${balancer}" 82 false tcp; then
		echo 'PROBE=UNVERIFIED reason=no-service'
		return 2
	fi

	# The second service has no PROXY protocol. It must report 421: that proves
	# the listener is up and can tell the two apart. Without it, a server that is
	# still starting would look like a missing header.
	for _ in {1..48}; do
		sleep "${pause}"
		[[ "$(api GET "load_balancers/${balancer}")" == 200 ]] || continue
		checks="$(jq -r '[.load_balancer.targets[0].health_status[]? |
      {(.listen_port | tostring): (if .status == "healthy" then "200" else (.http_status_code // .detail // .status | tostring) end)}] |
      add // {} | "\(.["80"] // "none") \(.["81"] // "none")"' "${response}" 2>/dev/null)" || continue
		read -r with without <<<"${checks}"
		[[ "${without}" == 421 && "${with}" =~ ^(200|242|421|422)$ ]] && break
	done
	echo "With PROXY protocol: ${with:-none}. Without: ${without:-none}."
	echo "Provider defaults: $(jq -c '[.load_balancer.services[]?.health_check | {interval, timeout, retries}] | unique' "${response}" 2>/dev/null)"

	if [[ "${without:-}" == 421 ]] && address="$(jq -er '.load_balancer.public_net.ipv4.ip' "${response}")"; then
		# Every target of the second service is unhealthy now. Does the load
		# balancer still forward? A 421 can only come from the server.
		answer="$(curl --disable --silent --max-time 15 --output /dev/null --write-out '%{http_code}' "http://${address}:81/")" || answer=000
		case "${answer}" in
		421) echo 'ALL-UNHEALTHY=FORWARDS' ;;
		*) echo "ALL-UNHEALTHY=REFUSES status=${answer}" ;;
		esac
		# The third service only checks the port, so it is healthy and can show
		# the request line and headers of the first service's check.
		echo 'The check that arrived, without addresses:'
		curl --disable --silent --max-time 15 "http://${address}:82/seen" | tr -d '\r' |
			sed -E 's/([0-9]{1,3}\.){3}[0-9]{1,3}/<address>/g; s/^/  /'
		echo
	fi

	if [[ "${without:-}" != 421 ]]; then
		echo 'PROBE=UNVERIFIED reason=counter-check-failed'
		return 2
	fi
	case "${with}" in
	200) echo 'PROBE=PROVEN header=v1' ;;
	242) echo 'PROBE=PROVEN header=v2' ;;
	421)
		echo 'PROBE=DISPROVEN header=none'
		return 1
		;;
	*)
		echo 'PROBE=UNVERIFIED reason=unexpected-answer'
		return 2
		;;
	esac
}

# Deletes this run's resources of one kind. Succeeds only when none was listed.
sweep() {
	local kind="$1" ids id status
	status="$(api GET "${kind}?label_selector=${selector}&per_page=50")"
	# Check the label again here: a listing that ignores the filter must not
	# lead to deleting something else.
	if [[ "${status}" != 200 ]] || ! ids="$(jq -er --arg kind "${kind}" --arg purpose "${purpose}" --arg run "${PROBE_RUN_ID}" '
    .[$kind] | if type != "array" then error("no list") else . end |
    if all(.[]; .labels.purpose == $purpose and .labels.run == $run) then "ids", .[].id else error("foreign") end
  ' "${response}" 2>/dev/null)"; then
		echo "Could not list this run's ${kind}: status ${status}." >&2
		return 1
	fi
	ids="${ids#ids}"
	[[ -n "${ids//[$'\n ']/}" ]] || return 0
	for id in ${ids}; do
		status="$(api DELETE "${kind}/${id}")"
		echo "Delete one of ${kind}: status ${status}"
	done
	return 1
}

cleanup() {
	local clean=0
	for _ in {1..24}; do
		if sweep load_balancers && sweep servers; then
			# A create request that was cut off can still finish a moment later.
			clean=$((clean + 1))
			if [[ "${clean}" -eq 3 ]]; then
				echo 'CLEANUP=EMPTY'
				return 0
			fi
		else
			clean=0
		fi
		sleep "${pause}"
	done
	echo 'CLEANUP=INCOMPLETE'
	return 1
}

case "${1:-}" in
run) run ;;
cleanup) cleanup ;;
user-data) user_data ;;
*)
	echo 'PROBE=UNVERIFIED reason=unknown-command'
	exit 2
	;;
esac
