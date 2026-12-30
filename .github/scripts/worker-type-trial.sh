#!/usr/bin/env bash
# worker-type-trial.sh — try on real Hetzner servers how `ksail cluster update` moves the fixed
# workers to another server type (#9532), and how it protects Longhorn storage on them (#9411).
#
# The second of two workers holds the only copy of a volume. So the update replaces the first
# worker, adds the new server for the second one, and then stops by itself. The next updates go
# on from there. At no time may fewer than two workers be Ready.
#
# Needs HCLOUD_TOKEN, CLUSTER_NAME, LOG_DIR and an empty working directory. It leaves the cluster
# in place, because the caller deletes it, also after a failure.
set -euo pipefail

: "${HCLOUD_TOKEN:?}" "${CLUSTER_NAME:?}" "${LOG_DIR:?}"
# How often, and how long apart, to look again while something settles.
tries="${SETTLE_TRIES:-90}"
pause="${SETTLE_PAUSE:-10}"
data_mib="${DATA_MIB:-2048}"
old_type="${OLD_TYPE:-cpx32}"
new_type="${NEW_TYPE:-cpx42}"
talos_version="${TALOS_VERSION:-v1.13.12}"
longhorn_version="${LONGHORN_VERSION:-1.13.1}"
namespace=trial
storage_error='it holds volume copies that do not exist in full on other ready servers'
samples="$LOG_DIR/ready-workers.log"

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

# The cluster's fixed workers as [{id, name, type}], in the order of an update.
workers() {
	curl -fsS --retry 3 -H "Authorization: Bearer ${HCLOUD_TOKEN}" "https://api.hetzner.cloud/v1/servers" \
		--get --data-urlencode 'per_page=50' \
		--data-urlencode "label_selector=ksail.cluster.name=${CLUSTER_NAME},ksail.node.type=worker" |
		jq -ce '[.servers[] | {id, name, type: .server_type.name}] | sort_by(.name)'
}

ready_workers() {
	kubectl get nodes -l '!node-role.kubernetes.io/control-plane' --request-timeout=10s -o json 2>/dev/null |
		jq -ce '[.items[] | select(any(.status.conditions[]?; .type == "Ready" and .status == "True")) | .metadata.name] | sort'
}

# all_ready COUNT: exactly COUNT workers exist and each one is Ready.
all_ready() {
	local servers nodes
	servers=$(workers) && nodes=$(ready_workers) || return 1
	jq -ne --argjson servers "$servers" --argjson nodes "$nodes" --argjson count "$1" \
		'($nodes | length) == $count and $nodes == [$servers[].name]' >/dev/null
}

# Workers with a disk that Longhorn can use.
longhorn_ready() {
	kubectl get nodes.longhorn.io -n longhorn-system --request-timeout=10s -o json 2>/dev/null | jq -e --argjson names "$1" '
		[.items[] | select(any(.status.conditions[]?; .type == "Ready" and .status == "True")
			and any(.status.diskStatus[]?; any(.conditions[]?; .type == "Schedulable" and .status == "True"))) | .metadata.name]
			| . as $usable | all($names[]; . as $name | any($usable[]; . == $name))' >/dev/null
}

writer_ready() { kubectl rollout status deployment/writer -n "$namespace" --timeout=10s >/dev/null 2>&1; }

volume_name() { kubectl get pvc data -n "$namespace" -o jsonpath='{.spec.volumeName}'; }

volume_detached() {
	[[ "$(kubectl get volumes.longhorn.io "$(volume_name)" -n longhorn-system -o jsonpath='{.status.state}')" == detached ]]
}

checksum() { kubectl exec -n "$namespace" deployment/writer -- sha256sum /data/file | cut -d' ' -f1; }

# A pipe is no terminal, and neither is a file. /dev/null would count as one.
# While an update runs, the number of Ready workers is written down again and again.
update() {
	local watcher status=0
	(while :; do
		ready_workers | jq 'length' >>"$samples" || true
		sleep "${SAMPLE_PAUSE:-5}"
	done) &
	watcher=$!
	: | ksail cluster update "$@" 2>&1 || status=$?
	kill "$watcher" 2>/dev/null || true
	wait "$watcher" 2>/dev/null || true
	return "$status"
}

plan() { : | ksail cluster update --dry-run --output json 2>"$LOG_DIR/$1.log" | tee "$LOG_DIR/$1.json"; }

# only_the_type FILE checks that a plan has nothing but the type change and the worker too many.
only_the_type() {
	jq -e --arg type "$new_type" '
		def type_change: .field == "provider.hetzner.workerServerType" and .newValue == $type;
		def too_many: (.field | test("^(cluster[.])?workers$")) and (.oldValue | tostring) == "3" and (.newValue | tostring) == "2";
		.totalChanges > 0
			and all((.recreateRequired, .wipeRequired, .rebootRequired, .unknownBaseline)[]?; false)
			and all(.rollingRecreate[]?; type_change) and all(.inPlaceChanges[]?; too_many)' "$1" >/dev/null ||
		{
			cat "$1"
			fail "the plan has another change than the server type"
		}
}

# refused LOG runs an update that must stop at the storage and leave every server alone.
refused() {
	local log="$LOG_DIR/$1.log" before after
	before=$(workers)
	if update --yes >"$log"; then
		cat "$log"
		fail "the update did not stop"
	fi
	cat "$log"
	grep -Fq "$storage_error" "$log" || fail "the update stopped for another reason than the storage"
	after=$(workers)
	[[ "$after" == "$before" ]] || fail "the servers changed from $before to $after"
	kept_accepts_workloads
}

kept_accepts_workloads() {
	[[ "$(kubectl get node "$kept_name" -o jsonpath='{.spec.unschedulable}')" != true ]] ||
		fail "$kept_name still refuses workloads"
}

longhorn_node() { kubectl patch nodes.longhorn.io "$1" -n longhorn-system --type merge -p "{\"spec\":$2}"; }

echo "=== Creating the cluster: one control plane and two ${old_type} workers ==="
ksail project init --name "$CLUSTER_NAME" --distribution Talos --provider Hetzner --control-planes 1 --workers 2
TALOS="$talos_version" TYPE="$old_type" yq -i '
	.spec.cluster.talos.version = strenv(TALOS)
	| .spec.cluster.talos.drainTimeout = "15m"
	| .spec.cluster.talos.extensions = ["siderolabs/iscsi-tools", "siderolabs/util-linux-tools"]
	| .spec.provider.hetzner.controlPlaneServerType = strenv(TYPE)
	| .spec.provider.hetzner.workerServerType = strenv(TYPE)' ksail.yaml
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
settle "both workers are Ready" all_ready 2
first=$(workers)
replaced_id=$(jq -r '.[0].id' <<<"$first")
replaced_name=$(jq -r '.[0].name' <<<"$first")
kept_id=$(jq -r '.[1].id' <<<"$first")
kept_name=$(jq -r '.[1].name' <<<"$first")

echo "=== Installing Longhorn, with one volume whose only copy is on ${kept_name} ==="
kubectl create namespace "$namespace"
kubectl create namespace longhorn-system
kubectl label namespace longhorn-system pod-security.kubernetes.io/enforce=privileged
# Longhorn never lets the last copy of the first two go, so one copy each would stop every drain.
helm install longhorn longhorn --repo https://charts.longhorn.io --version "$longhorn_version" \
	--namespace longhorn-system --wait --timeout 15m --set persistence.defaultClass=false --set longhornUI.replicas=0 \
	--set csi.attacherReplicaCount=2 --set csi.provisionerReplicaCount=2 \
	--set csi.resizerReplicaCount=2 --set csi.snapshotterReplicaCount=2
settle "Longhorn can use both workers" longhorn_ready "$(jq -c 'map(.name)' <<<"$first")"
longhorn_node "$kept_name" '{"tags":["data"]}'
kubectl apply -n "$namespace" -f - <<'YAML'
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
jq -e '.totalChanges == 0' <<<"$(plan before)" >/dev/null || fail "the plan is not empty before the change"

echo "=== The workers get the type ${new_type} ==="
TYPE="$new_type" yq -i '.spec.provider.hetzner.workerServerType = strenv(TYPE)' ksail.yaml
plan change >/dev/null
only_the_type "$LOG_DIR/change.json"
if update --yes >"$LOG_DIR/first-update.log"; then
	cat "$LOG_DIR/first-update.log"
	fail "the update went past the only copy of the volume"
fi
cat "$LOG_DIR/first-update.log"
grep -Fq "$storage_error" "$LOG_DIR/first-update.log" || fail "the update stopped for another reason than the storage"
settle "three workers are Ready" all_ready 3
second=$(workers)
jq -e --argjson old "$replaced_id" --argjson kept "$kept_id" --arg type "$new_type" \
	'any(.[]; .id == $kept) and all(.[]; .id != $old) and ([.[] | select(.type == $type)] | length) == 2' <<<"$second" >/dev/null ||
	fail "expected server $kept_id and two of the new type without $replaced_id, but found $second"
# Longhorn still has a record of the old disk under that name and would not use the new one.
jq -e --arg name "$replaced_name" 'all(.[]; .name != $name)' <<<"$second" >/dev/null ||
	fail "a new worker took the name $replaced_name, which Longhorn still knows"
kept_accepts_workloads
settle "the volume is still in use" writer_ready
echo "✅ The update replaced the first worker, added the next one and stopped at the only copy"

echo "=== The next plan goes on with it, and the only copy still protects the server ==="
plan unfinished >/dev/null
only_the_type "$LOG_DIR/unfinished.json"
refused only-copy-attached
echo "=== Also while no program uses the volume ==="
kubectl scale deployment/writer -n "$namespace" --replicas=0
settle "the volume is detached" volume_detached
refused only-copy-detached
kubectl scale deployment/writer -n "$namespace" --replicas=1
settle "the volume is in use again" writer_ready

echo "=== Moving the copy to a new worker, and updating while that runs ==="
new_names=$(jq -c --argjson kept "$kept_id" '[.[] | select(.id != $kept) | .name]' <<<"$second")
settle "Longhorn can use the new workers" longhorn_ready "$new_names"
longhorn_node "$(jq -r '.[0]' <<<"$new_names")" '{"tags":["data"]}'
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

echo "=== Checking the result ==="
settle "two workers are Ready" all_ready 2
last=$(workers)
[[ "$(jq -c 'map(.id)' <<<"$last")" == "$(jq -c --argjson kept "$kept_id" 'map(select(.id != $kept) | .id)' <<<"$second")" ]] ||
	fail "expected only $kept_id to leave, but found $last"
settle "the volume is still in use" writer_ready
[[ "$(checksum)" == "$written" ]] || fail "the data on the volume changed"
jq -e '.totalChanges == 0' <<<"$(plan after)" >/dev/null || fail "another update still finds changes"
fewest=$(sort -n "$samples" | head -n 1)
[[ -n "$fewest" ]] || fail "the Ready workers were never counted"
((fewest >= 2)) || fail "only $fewest worker(s) were Ready during an update"
echo "✅ Both workers have the new type, each new one joined first, and the data is unchanged."
echo "Ready workers were counted $(wc -l <"$samples" | tr -d ' ') times, never fewer than $fewest."
