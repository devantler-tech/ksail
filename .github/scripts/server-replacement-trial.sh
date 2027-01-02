#!/usr/bin/env bash
# server-replacement-trial.sh — try on real Hetzner servers how `ksail cluster update` replaces
# autoscaler servers when an earlier update stopped halfway (#9323), and how it protects Longhorn
# storage on them (#9204).
#
# The second of two autoscaler servers holds the only copy of a volume. So an update that needs new
# servers replaces the first one and then stops by itself. Everything else starts from there.
#
# The cluster has no permanent workers: disk encryption is set for workers only, and a permanent
# worker would have to be wiped for it.
#
# Needs HCLOUD_TOKEN, CLUSTER_NAME, LOG_DIR and an empty working directory. It leaves the cluster
# in place, because the caller deletes it, also after a failure.
set -euo pipefail

: "${HCLOUD_TOKEN:?}" "${CLUSTER_NAME:?}" "${LOG_DIR:?}"
# How often, and how long apart, to look again while something settles.
tries="${SETTLE_TRIES:-90}"
pause="${SETTLE_PAUSE:-10}"
data_mib="${DATA_MIB:-2048}"
talos_version="${TALOS_VERSION:-v1.13.12}"
longhorn_version="${LONGHORN_VERSION:-1.13.0}"
namespace=trial
storage_error='it holds volume copies that do not exist in full on other ready servers'

fail() {
	echo "❌ ERROR: $*" >&2
	exit 1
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

hcloud_get() {
	curl -fsS --retry 3 -H "Authorization: Bearer ${HCLOUD_TOKEN}" \
		"https://api.hetzner.cloud/v1/$1" --get --data-urlencode 'per_page=50' --data-urlencode "label_selector=$2"
}

# The autoscaler's servers in this cluster's network as [{id, name}], in the order of an update.
pool_servers() {
	local network
	network=$(hcloud_get networks "ksail.cluster.name=${CLUSTER_NAME}" | jq -er '.networks | first | .id') || return 1
	hcloud_get servers hcloud/node-group | jq -ce --argjson network "$network" \
		'[.servers[] | select(any(.private_net[]?; .network == $network)) | {id, name}] | sort_by(.name)'
}

pool_nodes_ready() {
	local servers
	servers=$(pool_servers) || return 1
	kubectl get nodes -l trial=pool --request-timeout=10s -o json 2>/dev/null | jq -e --argjson servers "$servers" '
		[.items[] | select(any(.status.conditions[]?; .type == "Ready" and .status == "True")) | .metadata.name] | sort
			| length == 2 and . == [$servers[].name]' >/dev/null
}

# Pool nodes, plus the control plane, with a disk that Longhorn can use.
longhorn_ready() {
	kubectl get nodes.longhorn.io -n longhorn-system --request-timeout=10s -o json 2>/dev/null | jq -e '
		[.items[] | select(any(.status.conditions[]?; .type == "Ready" and .status == "True")
			and any(.status.diskStatus[]?; any(.conditions[]?; .type == "Schedulable" and .status == "True")))]
			| length >= 3' >/dev/null
}

writer_ready() { kubectl rollout status deployment/writer -n "$namespace" --timeout=10s >/dev/null 2>&1; }

volume_name() { kubectl get pvc data -n "$namespace" -o jsonpath='{.spec.volumeName}'; }

volume_detached() {
	[[ "$(kubectl get volumes.longhorn.io "$(volume_name)" -n longhorn-system -o jsonpath='{.status.state}')" == detached ]]
}

checksum() { kubectl exec -n "$namespace" deployment/writer -- sha256sum /data/file | cut -d' ' -f1; }

replacement_mark() {
	kubectl get secret cluster-autoscaler-config -n kube-system -o json |
		jq -r '.metadata.annotations["ksail.io/autoscaler-recycle-pending"] // ""'
}

# A pipe is no terminal, and neither is a file. /dev/null would count as one.
update() { : | ksail cluster update "$@" 2>&1; }

plan() { : | ksail cluster update --dry-run --output json 2>"$LOG_DIR/$1.log" | tee "$LOG_DIR/$1.json"; }

# plan_names FILE SERVERS FIELD REBOOT checks that a plan replaces exactly these servers, changes
# nothing else in place than FIELD and lists nothing else that needs a reboot than REBOOT.
plan_names() {
	jq -e --argjson servers "$2" --arg field "$3" --arg reboot "$4" '
		[.inPlaceChanges[]?.field] == ([$field] - [""])
		and [.rebootRequired[]?.field] == ([$reboot] - [""])
		and .totalChanges == 1 + (.inPlaceChanges // [] | length) + (.rebootRequired // [] | length)
		and (.rollingRecreate | length) == 1
		and .rollingRecreate[0].field == "autoscaler.servers"
		and (.rollingRecreate[0].oldValue | split(", ") | sort) == [$servers[].name]' "$1" >/dev/null || {
		cat "$1"
		fail "the plan does not name exactly the servers $(jq -r 'map(.name) | join(", ")' <<<"$2")"
	}
}

# refused LOG TEXT ARGS... runs an update that must stop with TEXT and leave every server alone.
refused() {
	local log="$LOG_DIR/$1.log" text="$2" before after
	shift 2
	before=$(pool_servers)
	if update "$@" >"$log"; then
		cat "$log"
		fail "the update did not stop"
	fi
	cat "$log"
	grep -Fq "$text" "$log" || fail "the update stopped for another reason than: $text"
	after=$(pool_servers)
	[[ "$after" == "$before" ]] || fail "the servers changed from $before to $after"
	kept_accepts_workloads
}

kept_accepts_workloads() {
	local unschedulable
	unschedulable=$(kubectl get node "$kept_name" -o jsonpath='{.spec.unschedulable}') ||
		fail "$kept_name could not be read"
	[[ "$unschedulable" != true ]] ||
		fail "$kept_name still refuses workloads"
}

longhorn_node() { kubectl patch nodes.longhorn.io "$1" -n longhorn-system --type merge -p "{\"spec\":$2}"; }

echo "=== Creating the cluster: one control plane, no permanent workers, an autoscaler pool of two ==="
ksail project init --name "$CLUSTER_NAME" --distribution Talos --provider Hetzner --control-planes 1 --workers 0
TALOS="$talos_version" yq -i '
	.spec.cluster.talos.version = strenv(TALOS)
	| .spec.cluster.talos.drainTimeout = "15m"
	| .spec.cluster.talos.extensions = ["siderolabs/iscsi-tools", "siderolabs/util-linux-tools"]
	| .spec.provider.hetzner.controlPlaneServerType = "cx33"
	| .spec.cluster.autoscaler.node.enabled = "Enabled"
	| .spec.cluster.autoscaler.node.pools = [{"name": "trial", "serverType": "cx33", "location": "fsn1",
		"min": 0, "max": 2, "labels": {"trial": "pool"}}]' ksail.yaml
cat >talos/cluster/longhorn.yaml <<'YAML'
machine:
  kubelet:
    extraMounts:
      - destination: /var/lib/longhorn
        type: bind
        source: /var/lib/longhorn
        options: [bind, rshared, rw]
YAML
ksail cluster create
version=$(kubectl version -o json | jq -er '.serverVersion.gitVersion')
KUBERNETES="$version" yq -i '.spec.cluster.kubernetesVersion = strenv(KUBERNETES)' ksail.yaml

echo "=== Starting two autoscaler servers ==="
kubectl create namespace "$namespace"
kubectl apply -n "$namespace" -f - <<'YAML'
apiVersion: apps/v1
kind: Deployment
metadata:
  name: pool-load
spec:
  replicas: 2
  selector: {matchLabels: {app: pool-load}}
  template:
    metadata: {labels: {app: pool-load}}
    spec:
      nodeSelector: {trial: pool}
      affinity:
        podAntiAffinity:
          requiredDuringSchedulingIgnoredDuringExecution:
            - labelSelector: {matchLabels: {app: pool-load}}
              topologyKey: kubernetes.io/hostname
      containers:
        - name: pause
          image: registry.k8s.io/pause:3.10
YAML
settle "both autoscaler servers are Ready" pool_nodes_ready
first=$(pool_servers)
replaced_id=$(jq -r '.[0].id' <<<"$first")
kept_id=$(jq -r '.[1].id' <<<"$first")
kept_name=$(jq -r '.[1].name' <<<"$first")
control_plane=$(kubectl get nodes -l node-role.kubernetes.io/control-plane -o jsonpath='{.items[0].metadata.name}')

echo "=== Installing Longhorn, with one volume whose only copy is on ${kept_name} ==="
kubectl create namespace longhorn-system
kubectl label namespace longhorn-system pod-security.kubernetes.io/enforce=privileged
# Longhorn protects the attacher and the provisioner against eviction. With one copy of each, the server
# that runs them can never be drained, so the trial runs two, as production does.
helm install longhorn longhorn --repo https://charts.longhorn.io --version "$longhorn_version" \
	--namespace longhorn-system --wait --timeout 15m --set persistence.defaultClass=false --set longhornUI.replicas=0 \
	--set csi.attacherReplicaCount=2 --set csi.provisionerReplicaCount=2 \
	--set csi.resizerReplicaCount=1 --set csi.snapshotterReplicaCount=1
settle "Longhorn can use all three servers" longhorn_ready
longhorn_node "$kept_name" '{"tags":["data"]}'
kubectl apply -n "$namespace" -f - <<YAML
apiVersion: storage.k8s.io/v1
kind: StorageClass
metadata:
  name: one-copy
provisioner: driver.longhorn.io
parameters: {numberOfReplicas: "1", nodeSelector: data, staleReplicaTimeout: "30"}
---
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: data
spec:
  accessModes: [ReadWriteOnce]
  storageClassName: one-copy
  resources: {requests: {storage: 5Gi}}
---
apiVersion: apps/v1
kind: Deployment
metadata:
  name: writer
spec:
  strategy: {type: Recreate}
  selector: {matchLabels: {app: writer}}
  template:
    metadata: {labels: {app: writer}}
    spec:
      terminationGracePeriodSeconds: 5
      nodeSelector: {kubernetes.io/hostname: ${control_plane}}
      containers:
        - name: writer
          image: public.ecr.aws/docker/library/busybox:1.37
          command: [sh, -c, "sleep 2147483647"]
          volumeMounts: [{name: data, mountPath: /data}]
      volumes: [{name: data, persistentVolumeClaim: {claimName: data}}]
YAML
settle "the volume is in use" writer_ready
kubectl exec -n "$namespace" deployment/writer -- \
	sh -c "dd if=/dev/urandom of=/data/file bs=1M count=${data_mib} 2>/dev/null && sync"
written=$(checksum)
[[ -n "$written" ]] || fail "no data was written"
holder=$(kubectl get replicas.longhorn.io -n longhorn-system -o json |
	jq -r --arg volume "$(volume_name)" '[.items[] | select(.spec.volumeName == $volume) | .spec.nodeID] | join(" ")')
[[ "$holder" == "$kept_name" ]] || fail "the volume's copies are on '$holder', not only on $kept_name"

echo "=== Before the change, an update finds nothing to do ==="
jq -e '.totalChanges == 0' <<<"$(plan before)" >/dev/null || fail "the plan is not empty before the change"

echo "=== A change that only new servers can take over ==="
cat >talos/workers/encrypt-ephemeral.yaml <<'YAML'
machine:
  systemDiskEncryption:
    ephemeral:
      provider: luks2
      keys:
        - slot: 0
          nodeID: {}
YAML
plan change >/dev/null
# The settings that new servers start with change as well. The next update finds them saved.
plan_names "$LOG_DIR/change.json" "$first" autoscalerWorkerTemplate ""
if update --yes >"$LOG_DIR/first-update.log"; then
	cat "$LOG_DIR/first-update.log"
	fail "the update went past the only copy of the volume"
fi
cat "$LOG_DIR/first-update.log"
grep -Fq "$storage_error" "$LOG_DIR/first-update.log" || fail "the update stopped for another reason than the storage"
settle "two autoscaler servers are Ready again" pool_nodes_ready
second=$(pool_servers)
jq -e --argjson old "$replaced_id" --argjson kept "$kept_id" \
	'any(.[]; .id == $kept) and all(.[]; .id != $old)' <<<"$second" >/dev/null ||
	fail "expected server $kept_id to stay and $replaced_id to be replaced, but found $second"
renewed_id=$(jq -r --argjson kept "$kept_id" '.[] | select(.id != $kept) | .id' <<<"$second")
kept_accepts_workloads
mark=$(replacement_mark)
echo "Servers still to replace, as saved in the cluster: $mark"
[[ "$mark" =~ (^|[^0-9])"$kept_id"($|[^0-9]) ]] || fail "the saved list does not contain server $kept_id"
[[ ! "$mark" =~ (^|[^0-9])"$renewed_id"($|[^0-9]) && "$mark" != all ]] || fail "the saved list contains the new server $renewed_id"
echo "✅ The update replaced the first server and stopped at the second"

echo "=== The next plan names the servers it may delete ==="
plan unfinished >/dev/null
# KSail lists an update that did not finish under this name as well.
plan_names "$LOG_DIR/unfinished.json" "$second" "" distribution.image

echo "=== Without a terminal the update asks for --yes ==="
refused no-terminal 'no terminal is attached to confirm, so pass --yes to proceed'
echo "=== With --yes the only copy still protects the server ==="
refused only-copy-attached "$storage_error" --yes
echo "=== Also while no program uses the volume ==="
kubectl scale deployment/writer -n "$namespace" --replicas=0
settle "the volume is detached" volume_detached
refused only-copy-detached "$storage_error" --yes
kubectl scale deployment/writer -n "$namespace" --replicas=1
settle "the volume is in use again" writer_ready

echo "=== Moving the copy away, and updating while that runs ==="
longhorn_node "$control_plane" '{"tags":["data"]}'
longhorn_node "$kept_name" '{"allowScheduling":false,"evictionRequested":true}'
if ! update --yes >"$LOG_DIR/last-update.log"; then
	cat "$LOG_DIR/last-update.log"
	# Longhorn may need a moment before it shows that it is moving the copy.
	grep -Fq "$storage_error" "$LOG_DIR/last-update.log" || fail "the last update failed"
	sleep "$pause"
	update --yes >"$LOG_DIR/last-update.log" || {
		cat "$LOG_DIR/last-update.log"
		fail "the last update failed"
	}
fi
cat "$LOG_DIR/last-update.log"
waited=no
! grep -Fq 'Waiting for storage' "$LOG_DIR/last-update.log" || waited=yes

echo "=== Checking the result ==="
settle "two autoscaler servers are Ready" pool_nodes_ready
last=$(pool_servers)
jq -e --argjson renewed "$renewed_id" --argjson kept "$kept_id" \
	'any(.[]; .id == $renewed) and all(.[]; .id != $kept)' <<<"$last" >/dev/null ||
	fail "expected server $renewed_id to stay and $kept_id to be replaced, but found $last"
[[ -z "$(replacement_mark)" ]] || fail "the saved list is still there: $(replacement_mark)"
settle "the volume is still in use" writer_ready
[[ "$(checksum)" == "$written" ]] || fail "the data on the volume changed"
jq -e '.totalChanges == 0' <<<"$(plan after)" >/dev/null || fail "another update still finds changes"
echo "✅ The next update replaced only the server that was left. The data is unchanged."
echo "The last update waited for the copy to move: $waited"
