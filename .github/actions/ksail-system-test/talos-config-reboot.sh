#!/usr/bin/env bash
set -euo pipefail

cluster_name=$(yq -er '.metadata.name' ksail.yaml)
containers=$(docker ps --filter "label=talos.cluster.name=$cluster_name" --format '{{.ID}}')
mapfile -t nodes <<<"$containers"
if [[ ${#nodes[@]} != 2 ]]; then
	echo 'Expected the Talos control plane and one worker for the reboot trial.' >&2
	exit 1
fi

container_start_times() {
	docker inspect --format '{{.State.Running}} {{.State.StartedAt}}' "${nodes[@]}"
}

before=$(container_start_times)
read -r -a update_args <<<"${ARGS:-}"
read -r -a version_args <<<"${K8S_VERSION_FLAG:?missing pinned cluster versions}"
update=(timeout --kill-after=10s 23m ksail cluster update --distribution Talos --provider Docker
	--output json "${update_args[@]}" "${version_args[@]}")
log_dir=${KSAIL_SYSTEM_TEST_LOG_DIR:-/tmp/ksail-system-test-logs}
mkdir -p "$log_dir" talos/cluster
cat >talos/cluster/system-test-disk-quota.yaml <<'EOF'
machine:
  features:
    diskQuotaSupport: false
EOF

"${update[@]}" --dry-run >"$log_dir/talos-config-reboot-plan.json"
jq -e 'any(.rebootRequired[]; .field == "machine.features.diskQuotaSupport") and
  (.wipeRequired | length) == 0 and (.recreateRequired | length) == 0' \
	"$log_dir/talos-config-reboot-plan.json" >/dev/null
[[ $(container_start_times) == "$before" ]]

"${update[@]}" --yes >"$log_dir/talos-config-reboot-apply.json"
mapfile -t previous_starts <<<"$before"
running=$(container_start_times)
mapfile -t current_starts <<<"$running"
for index in "${!nodes[@]}"; do
	if [[ ${current_starts[index]} != 'true '* || ${current_starts[index]} == "${previous_starts[index]}" ]]; then
		echo 'A Talos node did not restart into a running container.' >&2
		exit 1
	fi
done

kubectl get nodes --request-timeout=30s -o json | jq -e '
  (.items | length) == 2 and all(.items[];
    .spec.unschedulable != true and any(.status.conditions[]; .type == "Ready" and .status == "True"))' >/dev/null
"${update[@]}" --dry-run >"$log_dir/talos-config-reboot-converged.json"
jq -e '.totalChanges == 0' "$log_dir/talos-config-reboot-converged.json" >/dev/null
echo 'Both Talos containers restarted, returned Ready and converged on the planned change.'
