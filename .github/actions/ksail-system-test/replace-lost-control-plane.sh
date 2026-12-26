#!/usr/bin/env bash
# replace-lost-control-plane.sh — lose one of three Talos control planes on Hetzner for good, and
# check that `ksail cluster update` replaces it.
#
# It loses the server that holds the floating API address, which is the hardest one to lose. A
# finished update proves little here: nodes can be Ready while etcd has only two members, so the
# check at the end reads the members themselves.
#
# Needs HCLOUD_TOKEN, CLUSTER_NAME, UPDATE_ARGS and LOG_DIR, and ksail.yaml in the working directory.
set -euo pipefail

: "${HCLOUD_TOKEN:?}" "${CLUSTER_NAME:?}" "${LOG_DIR:?}"
# How often, and how long apart, to look again while something settles.
tries="${SETTLE_TRIES:-60}"
pause="${SETTLE_PAUSE:-10}"
# How many answers in a row, and how long apart, count as steady: a little over three minutes.
steady="${STEADY_CHECKS:-40}"
steady_pause="${STEADY_PAUSE:-5}"
marker=(configmap ksail-system-test-marker --namespace kube-system)

fail() {
	echo "❌ ERROR: $*" >&2
	exit 1
}

hcloud_api() {
	local method="$1" path="$2"
	shift 2
	curl -fsS --retry 3 --request "$method" -H "Authorization: Bearer ${HCLOUD_TOKEN}" \
		"https://api.hetzner.cloud/v1/${path}" "$@"
}

owned() {
	hcloud_api GET "$1" --get --data-urlencode 'per_page=50' \
		--data-urlencode "label_selector=ksail.cluster.name=${CLUSTER_NAME},ksail.owned=true"
}

# The control planes as [{id, name, ip}].
control_planes() {
	owned servers | jq -c '[.servers[] | select(.name | contains("-control-plane-"))
		| {id, name, ip: (.public_net.ipv4.ip // ((.public_net.ipv6.ip // "") | sub("/64$"; "1")))}]'
}

floating_ip() {
	owned floating_ips | jq -r --arg field "$1" '[.floating_ips[]] | first | .[$field] // empty'
}

update() {
	# shellcheck disable=SC2086 # the arguments are a list of words
	ksail cluster update "$@" ${UPDATE_ARGS:-}
}

node_talosctl() {
	local ip="$1"
	shift
	talosctl --talosconfig "$HOME/.talos/config" -e "$ip" -n "$ip" "$@" 2>/dev/null
}

# settle WHAT COMMAND... repeats COMMAND until it succeeds.
settle() {
	local what="$1" try
	shift
	for ((try = 1; try <= tries; try++)); do
		if "$@"; then
			echo "✅ $what"
			return 0
		fi
		((try == tries)) || sleep "$pause"
	done
	fail "not reached in time: $what"
}

api_answers() { [[ "$(kubectl get --raw=/readyz --request-timeout=5s 2>/dev/null)" == ok ]]; }

# A change to the control planes can restart the API servers one after the other, minutes apart, and
# the address is silent for about a minute when its holder's turn comes. One good answer is not enough.
api_is_steady() {
	local check
	for ((check = 1; check <= steady; check++)); do
		api_answers || return 1
		((check == steady)) || sleep "$steady_pause"
	done
}

marker_reads() {
	[[ "$(kubectl get "${marker[@]}" --request-timeout=10s -o jsonpath='{.data.written}' 2>/dev/null)" == before-the-loss ]]
}

# The create may have been stored although its answer was lost, so what counts is what can be read back.
write_marker() {
	kubectl create "${marker[@]}" --request-timeout=10s --from-literal=written=before-the-loss || true
	marker_reads
}

delete_marker() { kubectl delete "${marker[@]}" --request-timeout=10s --ignore-not-found; }

address_moved() {
	local holder
	holder=$(floating_ip server) && [[ -n "$holder" && "$holder" != "$lost_id" ]]
}

server_is_off() { [[ "$(hcloud_api GET "servers/$lost_id" | jq -r '.server.status')" == off ]]; }

server_is_gone() { control_planes | jq -e --argjson id "$lost_id" 'all(.[]; .id != $id)' >/dev/null; }

ready_control_planes() {
	kubectl get nodes -l node-role.kubernetes.io/control-plane --request-timeout=10s -o json 2>/dev/null |
		jq -e --argjson want "$1" '[.items[] | select(any(.status.conditions[]?; .type == "Ready" and .status == "True"))]
			| length == $want' >/dev/null
}

# True when exactly the servers that exist vote in etcd, and all of them follow one leader.
etcd_is_whole() {
	local servers names members ip status=""
	servers=$(control_planes) || return 1
	names=$(jq -r '.[].name' <<<"$servers" | sort)
	[[ "$(grep -c . <<<"$names")" -eq 3 ]] || return 1
	members=$(node_talosctl "$(jq -r '.[0].ip' <<<"$servers")" etcd members) || return 1
	# The last column says whether the member still learns. A learner does not vote yet.
	[[ "$(awk 'NR > 1 { print $3 ($NF == "false" ? "" : " is learning") }' <<<"$members" | sort)" == "$names" ]] || return 1
	# Ask each server itself, because a member that never joined shows only there.
	for ip in $(jq -r '.[].ip' <<<"$servers"); do
		status+=$(node_talosctl "$ip" etcd status | tail -n +2)$'\n' || return 1
	done
	# Behind a member's own ID, only the LEADER column holds one of the members' IDs.
	awk '
		NR == FNR { if (FNR > 1) id[$2] = 1; next }
		NF == 0 { next }
		{
			answers++
			for (i = 3; i <= NF; i++) if ($i in id) { leaders[$i]++; break }
		}
		END { for (l in leaders) if (leaders[l] == 3) whole = 1; exit !(answers == 3 && whole) }
	' <(printf '%s\n' "$members") <(printf '%s' "$status")
}

# The new server takes over the lost one's Node, which must then name the new server.
nodes_name_their_servers() {
	local servers nodes
	servers=$(control_planes) || return 1
	nodes=$(kubectl get nodes -l node-role.kubernetes.io/control-plane --request-timeout=10s -o json 2>/dev/null) || return 1
	jq -e --argjson servers "$servers" '
		([.items[] | {key: .metadata.name, value: .spec.providerID}] | from_entries)
			== ([$servers[] | {key: .name, value: "hcloud://\(.id)"}] | from_entries)' <<<"$nodes" >/dev/null
}

echo "=== Preparing: three control planes behind a floating address ==="
[[ "$(control_planes | jq length)" == 3 ]] || fail "this trial needs exactly three control planes"
yq -i '.spec.provider.hetzner.floatingIPEnabled = true' ksail.yaml
update --force 2>&1 | tee "$LOG_DIR/lost-control-plane-floating-ip.log"
settle "the API answers" api_answers
settle "etcd has three voters and one leader" etcd_is_whole
settle "the marker is written" write_marker

lost_id=$(floating_ip server)
[[ -n "$lost_id" ]] || fail "no server holds the floating address"
lost_name=$(control_planes | jq -r --argjson id "$lost_id" '.[] | select(.id == $id) | .name')
[[ -n "$lost_name" ]] || fail "server $lost_id holds the floating address, but is not a control plane of this cluster"

echo "=== Losing ${lost_name} (server ${lost_id}), which holds the API address ==="
SECONDS=0
hcloud_api POST "servers/$lost_id/actions/poweroff" >/dev/null
settle "the server is off" server_is_off
settle "the floating address moved to another server" address_moved
settle "the API answers again" api_answers
echo "The API was back ${SECONDS} s after the server was switched off"
settle "two control planes are Ready" ready_control_planes 2
hcloud_api DELETE "servers/$lost_id" >/dev/null
settle "the server is deleted" server_is_gone

echo "=== The plan must be to add one control plane, and nothing else ==="
plan=$(update --dry-run --output json 2>"$LOG_DIR/lost-control-plane-plan.log")
printf '%s\n' "$plan" | tee "$LOG_DIR/lost-control-plane-plan.json"
jq -e '.totalChanges == 1 and (.inPlaceChanges | length) == 1
	and (.inPlaceChanges[0] | .field == "cluster.controlPlanes" and .oldValue == "2" and .newValue == "3")' \
	<<<"$plan" >/dev/null || fail "the plan is not exactly cluster.controlPlanes 2 → 3"

echo "=== Replacing it ==="
update --force 2>&1 | tee "$LOG_DIR/lost-control-plane-update.log"

echo "=== Checking the result ==="
settle "etcd has three voters and one leader" etcd_is_whole
settle "three control planes are Ready" ready_control_planes 3
settle "each Node names its own server" nodes_name_their_servers
settle "the API answers without a break" api_is_steady
settle "data from before the loss is still there" marker_reads
settle "the marker is deleted" delete_marker
# Tried once on purpose: a second try could hide that the first one still found changes.
update --force 2>&1 | tee "$LOG_DIR/lost-control-plane-converged.log"
grep -q "No changes detected" "$LOG_DIR/lost-control-plane-converged.log" ||
	fail "the update after the replacement still found changes"
control_planes | jq -r '"Control planes now: " + (map(.name) | join(", "))'
echo "✅ ksail cluster update replaced the lost control plane ${lost_name}"
