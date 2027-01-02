#!/usr/bin/env bash
set -euo pipefail

run_id=${GITHUB_RUN_ID:?missing workflow run ID}
if [[ ! "$run_id" =~ ^[0-9]{1,20}$ ]]; then
	echo 'Invalid workflow run identity for the disposable CSI volume.' >&2
	exit 1
fi

# A cleanup-only rerun must find the volumes left by every attempt of the same workflow run.
namespace="ksail-hetzner-csi-${run_id}"
deployment=deployment/hcloud-csi-controller
claim_name=ksail-csi-smoke
claim="pvc/$claim_name"
volume=''

list_csi_volumes() {
	local claim_namespace="$1" claim_name_filter="${2:-}"
	local selector="managed-by=csi-driver,pvc-namespace=$claim_namespace"
	if [[ -n "$claim_name_filter" ]]; then
		selector+=",pvc-name=$claim_name_filter"
	fi

	# The CSI provisioner places claim metadata on the cloud volume during creation.
	# Those labels and the immutable volume ID survive loss of the Kubernetes API.
	timeout --kill-after=5s 20s hcloud volume list -o json -l "$selector" 2>/dev/null |
		jq -ces --arg ns "$claim_namespace" --arg claim "$claim_name_filter" '
      if length != 1 then error("invalid volume inventory") else .[0] end |
      if type == "array" and (unique_by(.id) | length) == length and all(.[];
        (.id | type == "number" and floor == . and . > 0 and . <= 9007199254740991) and
        .labels["managed-by"] == "csi-driver" and
        .labels["pvc-namespace"] == $ns and
        (.labels["pvc-name"] | type == "string" and length > 0) and
        ($claim == "" or .labels["pvc-name"] == $claim) and
        .name == .labels["pv-name"] and
        (.name | test("^pvc-[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$")) and
        (has("server") and (.server == null or (.server | type == "number")))
      ) then . else error("unverified volume ownership") end
    ' 2>/dev/null
}

reclaim_trial_volumes() {
	: "${HCLOUD_TOKEN:?Hetzner CI project credential is required}"
	local inventory detached_ids id
	if ! inventory=$(list_csi_volumes "$namespace" "$claim_name"); then
		echo 'Cannot verify the disposable CSI volume inventory.' >&2
		return 1
	fi
	if [[ "$inventory" != '[]' ]]; then
		if ! detached_ids=$(jq -r '.[] | select(.server == null) | .id' <<<"$inventory"); then
			echo 'Cannot read the verified disposable CSI volume IDs.' >&2
			return 1
		fi
		if [[ -z "$detached_ids" ]]; then
			echo 'The remaining disposable CSI volumes are still attached.' >&2
			return 1
		fi
		while IFS= read -r id; do
			if ! timeout --kill-after=5s 20s hcloud volume delete "$id" >/dev/null 2>&1; then
				echo 'Volume deletion was not acknowledged. Checking provider inventory.' >&2
			fi
		done <<<"$detached_ids"
		if ! inventory=$(list_csi_volumes "$namespace" "$claim_name") || [[ "$inventory" != '[]' ]]; then
			echo 'Cannot prove that every disposable CSI volume was reclaimed.' >&2
			return 1
		fi
	fi
	echo 'Hetzner verified that the disposable CSI volumes are absent.'
}

reclaim_nested_namespace() {
	local claim_namespace="$1" attempt inventory detached_ids id
	for attempt in {1..5}; do
		if ! inventory=$(list_csi_volumes "$claim_namespace"); then
			echo "Cannot verify the nested CSI volume inventory for $claim_namespace." >&2
			return 1
		fi
		[[ "$inventory" != '[]' ]] || return 0
		# The final read proves absence independently of the delete response.
		[[ "$attempt" -lt 5 ]] || break
		detached_ids=$(jq -r '.[] | select(.server == null) | .id' <<<"$inventory")
		while IFS= read -r id; do
			[[ -n "$id" ]] || continue
			if ! timeout --kill-after=5s 20s hcloud volume delete "$id" >/dev/null 2>&1; then
				echo 'Nested volume deletion was not acknowledged. Checking provider inventory.' >&2
			fi
		done <<<"$detached_ids"
		sleep 5
	done
	echo "Cannot prove that every nested CSI volume for $claim_namespace was reclaimed." >&2
	return 1
}

reclaim_nested_volumes() {
	: "${HCLOUD_TOKEN:?Hetzner CI project credential is required}"
	local claim_namespace result=0
	# These are the four namespaces created by the scheduled and dispatch nested suites.
	for claim_namespace in "ksail-nested-vanilla-$run_id" "k3k-nested-k3s-$run_id" \
		"vcluster-nested-vcluster-$run_id" "ksail-nested-talos-$run_id"; do
		reclaim_nested_namespace "$claim_namespace" || result=1
	done
	return "$result"
}

case "${1:-verify}" in
cleanup)
	reclaim_trial_volumes
	exit
	;;
cleanup-nested)
	reclaim_nested_volumes
	exit
	;;
verify) ;;
*)
	echo 'Expected verify, cleanup or cleanup-nested.' >&2
	exit 2
	;;
esac

kubectl -n kube-system rollout status "$deployment" --timeout=2m
replicas=$(kubectl -n kube-system get "$deployment" --request-timeout=15s -o jsonpath='{.spec.replicas}/{.status.readyReplicas}')
if [[ "$replicas" != 2/2 ]]; then
	echo "Expected two ready Hetzner CSI controller replicas, observed ${replicas:-none}." >&2
	exit 1
fi

class=$(kubectl get storageclass hcloud-volumes --request-timeout=15s -o jsonpath='{.provisioner}/{.reclaimPolicy}')
if [[ "$class" != csi.hetzner.cloud/Delete ]]; then
	echo 'The disposable claim requires the Hetzner CSI driver and Delete reclaim policy.' >&2
	exit 1
fi

cleanup() {
	local result=$?
	trap - EXIT
	kubectl delete namespace "$namespace" --timeout=2m || result=1
	if [[ -n "$volume" ]]; then
		kubectl wait --for=delete "pv/$volume" --timeout=2m || result=1
	fi
	exit "$result"
}

kubectl create namespace "$namespace" --request-timeout=15s
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
kubectl -n "$namespace" wait --for=create serviceaccount/default --timeout=45s --request-timeout=15s

# The real StorageClass waits for a first consumer before provisioning a volume.
kubectl -n "$namespace" apply --request-timeout=15s -f - <<'YAML'
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: ksail-csi-smoke
spec:
  accessModes: [ReadWriteOnce]
  storageClassName: hcloud-volumes
  resources:
    requests:
      storage: 10Gi
---
apiVersion: v1
kind: Pod
metadata:
  name: ksail-csi-consumer
spec:
  automountServiceAccountToken: false
  tolerations:
    - key: node-role.kubernetes.io/control-plane
      operator: Exists
      effect: NoSchedule
  containers:
    - name: consumer
      image: registry.k8s.io/pause:3.10
      volumeMounts:
        - name: smoke
          mountPath: /data
  volumes:
    - name: smoke
      persistentVolumeClaim:
        claimName: ksail-csi-smoke
YAML

kubectl -n "$namespace" wait --for=jsonpath='{.status.phase}'=Bound "$claim" --timeout=4m
volume=$(kubectl -n "$namespace" get "$claim" --request-timeout=15s -o jsonpath='{.spec.volumeName}')
if [[ -z "$volume" ]]; then
	echo 'The bound claim did not name its persistent volume.' >&2
	exit 1
fi
echo 'Hetzner CSI verified: both controller replicas are ready and the disposable claim bound.'
