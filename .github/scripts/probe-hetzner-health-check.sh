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
timings_source='provider defaults'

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
#   200 PROXY version 1, 243 version 1 without addresses, 242 PROXY version 2,
#   421 no PROXY header, 422 anything else
# It keeps the last check of the first service and shows it under /seen. Only a
# request for this run's own path counts, so a stray visitor can't replace it.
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
      code=422 body='' seen=/run/answer/seen all=''
      next() { IFS= read -r -t "$1" line; local ok=$?; all+="$line"$'\n'; return "$ok"; }
      next 5
      case "$line" in
      "PROXY TCP4 "* | "PROXY TCP6 "*)
        next 5
        [[ "$line" != "GET "* ]] || code=200
        ;;
      "PROXY UNKNOWN"*)
        next 5
        [[ "$line" != "GET "* ]] || code=243
        ;;
      "GET "*) code=421 ;;
      $'\r')
        for _ in 1 2 3; do next 5; done
        [[ "$line" != QUIT ]] || code=242
        ;;
      esac
      while next 1 && [[ -n "${line%$'\r'}" ]]; do :; done
      case "$all" in
      "GET /seen "*) code=200 body="$(cat "$seen" 2>/dev/null)" ;;
      *"GET CHECK_PATH-80 "*) printf '%s %s\n' "$code" "$all" >"$seen" ;;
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
			jq -er '.server.id | numbers' "${response}"
			return
		fi
		echo "Server type ${type}: status ${status}, $(error_code)" >&2
		[[ "$(error_code)" =~ ^(resource_unavailable|placement_error)$ ]] || return 1
	done
	return 1
}

# A create answers before the server is ready to be a target.
wait_for_server() {
	for _ in {1..18}; do
		[[ "$(api GET "servers/$1")" != 200 ]] || [[ "$(jq -r '.server.status' "${response}")" != running ]] || return 0
		sleep "${pause}"
	done
	return 1
}

# Sends a change again only when the provider says it was refused because it is
# busy. After any other failure the change may have been made.
send_when_free() {
	local status
	for _ in {1..9}; do
		status="$(api "$@")"
		[[ "${status}" != 201 ]] || return 0
		[[ "$(error_code)" =~ ^(locked|conflict)$ ]] || break
		sleep "${pause}"
	done
	echo "${2%%/*}: status ${status}, $(error_code)" >&2
	return 1
}

# Like the Kubernetes integration, this sends no interval, timeout or retries,
# so the provider's defaults apply and can be read back. The API description
# calls them required, so they are added if the provider insists.
add_service() {
	local id="$1" port="$2" proxy="$3" protocol="$4" body timings
	for timings in '{}' '{"interval":15,"timeout":10,"retries":3}'; do
		body="$(jq -nc --argjson port "${port}" --argjson proxy "${proxy}" --arg protocol "${protocol}" \
			--arg path "${check_path}-${port}" --argjson timings "${timings}" '{
      protocol: "tcp", listen_port: $port, destination_port: 8080, proxyprotocol: $proxy,
      health_check: ({protocol: $protocol, port: 8080} + $timings +
        if $protocol == "http" then {http: {path: $path, status_codes: ["200"]}} else {} end)}')"
		! send_when_free POST "load_balancers/${id}/actions/add_service" "${body}" || return 0
		[[ "$(error_code)" == invalid_input ]] || return 1
		timings_source='sent by us'
	done
	return 1
}

# Asks the load balancer itself, as a visitor would. Prints the status, 000 when
# three attempts got no answer.
visit() {
	local status
	for _ in 1 2 3; do
		status="$(curl --disable --silent --max-time 10 --output "$2" --write-out '%{http_code}' "$1")" || status=000
		[[ "${status}" == 000 ]] || break
	done
	printf '%s' "${status}"
}

run() {
	local server balancer body checks='' previous='' same=0 with='' without='' page='' address answer check=''
	server="$(create_server)" || {
		echo 'PROBE=UNVERIFIED reason=no-server'
		return 2
	}
	wait_for_server "${server}" || {
		echo 'PROBE=UNVERIFIED reason=server-not-running'
		return 2
	}
	body="$(jq -nc --arg name "${purpose}-${PROBE_RUN_ID}" --argjson labels "$(labels)" --argjson server "${server}" '{
    name: $name, load_balancer_type: "lb11", location: "fsn1", labels: $labels,
    targets: [{type: "server", server: {id: $server}, use_private_ip: false}]}')"
	if ! send_when_free POST load_balancers "${body}" ||
		! balancer="$(jq -er '.load_balancer.id | numbers' "${response}")"; then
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
	# still starting would look like a missing header. The third must be healthy,
	# or it can't show the check yet. All must stay the same three times in a row.
	for _ in {1..48}; do
		[[ "${SECONDS}" -lt 520 && "${same}" -lt 3 ]] || break
		sleep "${pause}"
		[[ "$(api GET "load_balancers/${balancer}")" == 200 ]] || continue
		checks="$(jq -r '[.load_balancer.targets[0].health_status[]? |
      {(.listen_port | tostring): (if .status == "healthy" then "200" else (.http_status_code // .detail // .status | tostring) end)}] |
      add // {} | "\(.["80"] // "none") \(.["81"] // "none") \(.["82"] // "none")"' "${response}" 2>/dev/null)" || continue
		read -r with without page <<<"${checks}"
		if [[ "${without}" == 421 && "${page}" == 200 && "${with}" =~ ^(200|242|243|421|422)$ ]]; then
			[[ "${checks}" == "${previous}" ]] || same=0
			same=$((same + 1))
		else
			same=0
		fi
		previous="${checks}"
	done
	echo "With PROXY protocol: ${with:-none}. Without: ${without:-none}. Port only: ${page:-none}."
	echo "Timings (${timings_source}): $(jq -c '[.load_balancer.services[]?.health_check | {interval, timeout, retries}] | unique' "${response}" 2>/dev/null)"
	if [[ "${same}" -lt 3 ]]; then
		echo 'PROBE=UNVERIFIED reason=counter-check-failed'
		return 2
	fi

	if address="$(jq -er '.load_balancer.public_net.ipv4.ip' "${response}")"; then
		# The third service only checks the port, so it stays healthy and can show
		# the check that arrived for the first one.
		if [[ "$(visit "http://${address}:82/seen" "${work_dir}/seen")" == 200 ]]; then
			# Anyone can send a request, so nothing in it may act as a log command.
			check="$(tr -dc '[:print:]\n' <"${work_dir}/seen" |
				sed -E 's/##\[/#_[/g; s/::/:_:/g; s/([0-9]{1,3}\.){3}[0-9]{1,3}/<address>/g; s/[0-9a-fA-F]*:[0-9a-fA-F]*:[0-9a-fA-F:]*/<address>/g')"
			printf 'The check that arrived, after its status and without addresses:\n%s\n' "${check:-none}"
			# Every target of the second service is unhealthy. Does the load balancer
			# still forward? A 421 can only come from the server.
			answer="$(visit "http://${address}:81/" /dev/null)"
			case "${answer}" in
			421) echo 'ALL-UNHEALTHY=FORWARDS' ;;
			*) echo "ALL-UNHEALTHY=REFUSES status=${answer}" ;;
			esac
		else
			echo 'ALL-UNHEALTHY=UNKNOWN reason=load-balancer-unreachable'
		fi
	fi

	# A header counts as proven only when the server kept the same check.
	if [[ "${with}" =~ ^(200|242|243)$ && "${check}" != "${with} "* ]]; then
		echo 'PROBE=UNVERIFIED reason=no-matching-check'
		return 2
	fi
	case "${with}" in
	200) echo 'PROBE=PROVEN header=v1' ;;
	243) echo 'PROBE=PROVEN header=v1-unknown' ;;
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
	local clean=0 swept
	for _ in {1..24}; do
		# One kind that can't be read or deleted must not keep the other alive.
		swept=1
		sweep load_balancers || swept=0
		sweep servers || swept=0
		if [[ "${swept}" -eq 1 ]]; then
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
