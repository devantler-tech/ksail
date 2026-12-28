#!/usr/bin/env bash
# cleanup-hetzner.sh — delete every Hetzner Cloud resource matching LABEL_SELECTOR (#7435).
#
# Each resource kind is cleaned even when an earlier kind failed, so one bad call never strands
# the rest. A failed list call is a failure, never "nothing to delete": the script finishes the
# remaining kinds, then exits 1 so the leak is visible on the run.

set -uo pipefail

: "${LABEL_SELECTOR:?LABEL_SELECTOR must be set}"

# A Talos snapshot, and the temporary server and SSH key that build it, carry another cluster label.
cluster_name="${LABEL_SELECTOR#ksail.cluster.name=}"
if [[ "${cluster_name}" == "${LABEL_SELECTOR}" || ! "${cluster_name}" =~ ^[A-Za-z0-9._-]+$ ]]; then
	echo "❌ LABEL_SELECTOR must be ksail.cluster.name=<cluster>" >&2
	exit 1
fi
snapshot_selector="ksail.io/cluster=${cluster_name}"

failed=0

# list_ids KIND — print matching IDs. Floating IPs also require explicit KSail ownership because
# user-managed addresses may carry the same cluster label. A failed list call reports on stderr
# and returns 1; the caller records the failure.
list_ids() {
	local kind="$1" ids err_file selector="${LABEL_SELECTOR}"
	if [[ "${kind}" == floating-ip ]]; then
		selector="ksail.owned=true,${selector}"
	fi
	err_file=$(mktemp)
	if ! ids=$(hcloud "${kind}" list -o noheader -o columns=id -l "${selector}" 2>"${err_file}"); then
		echo "❌ Failed to list ${kind} resources: $(<"${err_file}")" >&2
		rm -f "${err_file}"
		return 1
	fi
	rm -f "${err_file}"
	printf '%s' "${ids}"
}

# list_pool_servers — print the IDs of the servers that the cluster autoscaler created for this
# cluster. They carry only the autoscaler's own label, so the cluster's network tells whose they are.
list_pool_servers() {
	local networks servers err_file
	networks=$(list_ids network) || return 1
	[[ -n "${networks}" ]] || return 0
	err_file=$(mktemp)
	if ! servers=$(hcloud server list -o json -l hcloud/node-group 2>"${err_file}"); then
		echo "❌ Failed to list autoscaler servers: $(<"${err_file}")" >&2
		rm -f "${err_file}"
		return 1
	fi
	rm -f "${err_file}"
	jq -r --arg networks "${networks}" '($networks | split("\n") | map(tonumber)) as $own
		| .[] | select(any(.private_net[]?; .network as $id | any($own[]; . == $id))) | .id' <<<"${servers}"
}

# delete_kind KIND LABEL — delete every KIND resource matching LABEL_SELECTOR once.
delete_kind() {
	local kind="$1" label="$2" ids id
	echo "🗑️  Deleting ${label}..."
	ids=$(list_ids "${kind}") || {
		failed=1
		return 0
	}
	if [[ -z "${ids}" ]]; then
		echo "  No ${label} found"
		return 0
	fi
	for id in ${ids}; do
		echo "  Deleting ${kind} ID: ${id}"
		if ! hcloud "${kind}" delete "${id}"; then
			echo "❌ Failed to delete ${kind} ${id}"
			failed=1
		fi
	done
}

echo "🧹 Starting Hetzner Cloud cleanup for KSail-owned resources..."

# Validate token access using the environment token. Probe Locations:
# Hetzner removed the Datacenters endpoints on 2026-10-01 (HTTP 410).
if ! probe_error=$(hcloud location list -o noheader 2>&1 >/dev/null); then
	echo "❌ Failed to access Hetzner Cloud: ${probe_error}"
	exit 1
fi

echo "🔍 Finding KSail-owned resources with label: ${LABEL_SELECTOR}"

delete_kind server servers

# Small delay to let server deletions propagate
sleep 5

# With the control plane gone, the autoscaler cannot create them again.
echo "🗑️  Deleting autoscaler servers..."
if ! POOL_IDS=$(list_pool_servers); then
	failed=1
elif [[ -z "${POOL_IDS}" ]]; then
	echo "  No autoscaler servers found"
else
	for POOL_ID in ${POOL_IDS}; do
		echo "  Deleting autoscaler server ID: ${POOL_ID}"
		if ! hcloud server delete "${POOL_ID}"; then
			echo "❌ Failed to delete autoscaler server ${POOL_ID}"
			failed=1
		fi
	done
fi

# A floating IP still assigned to a server cannot be deleted, so unassign it and retry once.
echo "🗑️  Deleting floating IPs..."
if ! FIP_IDS=$(list_ids floating-ip); then
	failed=1
else
	if [[ -z "${FIP_IDS}" ]]; then
		echo "  No floating IPs found"
	fi
	for FIP_ID in ${FIP_IDS}; do
		echo "  Deleting floating-ip ID: ${FIP_ID}"
		if ! hcloud floating-ip delete "${FIP_ID}"; then
			echo "  Unassigning floating-ip ${FIP_ID} before retrying"
			if ! { hcloud floating-ip unassign "${FIP_ID}" && hcloud floating-ip delete "${FIP_ID}"; }; then
				echo "❌ Failed to delete floating-ip ${FIP_ID}"
				failed=1
			fi
		fi
	done
fi

delete_kind placement-group "placement groups"

# Hetzner can report a firewall in use for minutes after its servers are gone, so wait up to ten
# minutes for it.
echo "🗑️  Deleting firewalls..."
for ATTEMPT in {1..61}; do
	FW_IDS=$(list_ids firewall) || {
		failed=1
		break
	}
	if [[ -z "${FW_IDS}" ]]; then
		[[ ${ATTEMPT} -eq 1 ]] && echo "  No firewalls found"
		break
	fi

	if [[ ${ATTEMPT} -eq 61 ]]; then
		echo "❌ Firewalls still present after 60 attempts: ${FW_IDS//$'\n'/ }"
		failed=1
		break
	fi

	for FW_ID in ${FW_IDS}; do
		echo "  Deleting firewall ID: ${FW_ID} (attempt ${ATTEMPT}/60)"
		if hcloud firewall delete "${FW_ID}"; then
			echo "  ✓ Deleted firewall ${FW_ID}"
		else
			echo "  ⚠️  Failed to delete firewall ${FW_ID}, may be still attached"
		fi
	done

	echo "  Waiting 10s before re-checking..."
	sleep 10
done

# no_servers_left — true when both kinds of servers could be listed and none is left. Deleting takes
# effect a moment later, so look again a few times.
no_servers_left() {
	local attempt own pool
	for attempt in {1..4}; do
		own=$(list_ids server) && pool=$(list_pool_servers) || return 1
		[[ -n "${own}${pool}" ]] || return 0
		[[ ${attempt} -eq 4 ]] || sleep 5
	done
	echo "❌ Servers are left: ${own//$'\n'/ } ${pool//$'\n'/ }" >&2
	return 1
}

# Without the network, nobody could tell anymore that an autoscaler server is ours. One can still
# appear while a control plane is left.
if no_servers_left; then
	delete_kind network networks
else
	echo "❌ Keeping the network, so that the next cleanup still finds autoscaler servers" >&2
	failed=1
fi

# A protected snapshot cannot be deleted; it stays and fails the cleanup, so that somebody looks.
LABEL_SELECTOR="${snapshot_selector}" delete_kind server "snapshot build servers"
LABEL_SELECTOR="${snapshot_selector}" delete_kind image "Talos snapshots"
LABEL_SELECTOR="${snapshot_selector}" delete_kind ssh-key "snapshot build SSH keys"

# Read the provider again after all delete calls. Acknowledged deletion is not
# evidence that a resource is absent, and a failed verification list must never
# be mistaken for an empty result. Inspect every kind even if an earlier one
# failed, using the same ownership selector as deletion.
verify_absent() {
	local kind="$1" remaining_ids
	if ! remaining_ids=$(list_ids "${kind}"); then
		failed=1
	elif [[ -n "${remaining_ids}" ]]; then
		echo "❌ ${kind} resources still present after cleanup: ${remaining_ids//$'\n'/ }" >&2
		failed=1
	fi
}

for kind in server floating-ip placement-group firewall network; do
	verify_absent "${kind}"
done
for kind in server image ssh-key; do
	LABEL_SELECTOR="${snapshot_selector}" verify_absent "${kind}"
done

if [[ ${failed} -ne 0 ]]; then
	echo "❌ Hetzner Cloud cleanup incomplete for ${LABEL_SELECTOR}: see the errors above"
	exit 1
fi

echo "✅ Hetzner Cloud cleanup complete!"
