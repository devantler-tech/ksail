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

# A nested cluster's storage is a volume that the CSI driver creates, without the cluster label. It
# carries the namespace of its claim, and the nested clusters of a run have the run number in theirs.
# A cluster name without a run number has no such volumes.
nested_namespaces=()
if [[ "${cluster_name}" =~ -([0-9]+)$ ]]; then
	run_id="${BASH_REMATCH[1]}"
	nested_namespaces=("ksail-nested-vanilla-${run_id}" "k3k-nested-k3s-${run_id}"
		"vcluster-nested-vcluster-${run_id}" "ksail-nested-talos-${run_id}")
fi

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

# delete_until_gone KIND LABEL — delete every KIND resource matching LABEL_SELECTOR, at most 4 times.
delete_until_gone() {
	local kind="$1" label="$2" attempt ids id
	echo "🗑️  Deleting: ${label}..."
	for attempt in {1..5}; do
		ids=$(list_ids "${kind}") || {
			failed=1
			return 0
		}
		if [[ -z "${ids}" ]]; then
			[[ ${attempt} -ne 1 ]] || echo "  None found"
			return 0
		fi
		if [[ ${attempt} -eq 5 ]]; then
			echo "❌ ${label} still present after 4 attempts: ${ids//$'\n'/ }"
			failed=1
			return 0
		fi
		for id in ${ids}; do
			echo "  Deleting ${kind} ID: ${id} (attempt ${attempt}/4)"
			hcloud "${kind}" delete "${id}" ||
				echo "  ⚠️  Failed to delete ${kind} ${id}, may be still attached"
		done
		echo "  Waiting 2s before re-checking..."
		sleep 2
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

# A firewall or volume can stay attached for a moment after its server is gone, so retry these.
delete_until_gone firewall Firewalls

for namespace in "${nested_namespaces[@]}"; do
	LABEL_SELECTOR="managed-by=csi-driver,pvc-namespace=${namespace}" \
		delete_until_gone volume "Volumes of ${namespace}"
done

delete_kind network networks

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
