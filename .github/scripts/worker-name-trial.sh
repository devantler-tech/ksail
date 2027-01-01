#!/usr/bin/env bash
# worker-name-trial.sh — try on real Hetzner servers that `ksail cluster update` gives a worker it
# adds a name that Longhorn doesn't still hold for a removed server (#9566).
#
# Two workers become one and then two again. Longhorn keeps its record of the removed worker, so the
# new one must be worker 3, and Longhorn must be able to store data on it.
#
# Needs HCLOUD_TOKEN, CLUSTER_NAME, LOG_DIR and an empty working directory. It leaves the cluster
# in place, because the caller deletes it, also after a failure.
set -euo pipefail

: "${HCLOUD_TOKEN:?}" "${CLUSTER_NAME:?}" "${LOG_DIR:?}"
# How often, and how long apart, to look again while something settles.
tries="${SETTLE_TRIES:-90}"
pause="${SETTLE_PAUSE:-10}"
talos_version="${TALOS_VERSION:-v1.13.12}"
longhorn_version="${LONGHORN_VERSION:-1.13.0}"
namespace=trial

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

# The names of the cluster's worker servers at Hetzner, one a line.
workers() {
	curl -fsS --retry 3 -H "Authorization: Bearer ${HCLOUD_TOKEN}" \
		"https://api.hetzner.cloud/v1/servers" --get --data-urlencode 'per_page=50' \
		--data-urlencode "label_selector=ksail.cluster.name=${CLUSTER_NAME}" |
		jq -r --arg prefix "${CLUSTER_NAME}-worker-" '.servers[].name | select(startswith($prefix))' | sort
}

# workers_ready COUNT succeeds when Kubernetes has exactly Hetzner's workers, all Ready.
workers_ready() {
	local servers
	servers=$(workers) || return 1
	kubectl get nodes -l '!node-role.kubernetes.io/control-plane' --request-timeout=10s -o json 2>/dev/null |
		jq -e --arg servers "$servers" --argjson count "$1" '
			[.items[] | select(any(.status.conditions[]?; .type == "Ready" and .status == "True")) | .metadata.name] | sort
				| length == $count and . == ($servers | split("\n"))' >/dev/null
}

# longhorn_uses NODE succeeds when Longhorn can store data on that server.
longhorn_uses() {
	kubectl get nodes.longhorn.io "$1" -n longhorn-system --request-timeout=10s -o json 2>/dev/null | jq -e '
		any(.status.conditions[]?; .type == "Ready" and .status == "True")
			and any(.status.diskStatus[]?; any(.conditions[]?; .type == "Schedulable" and .status == "True"))' >/dev/null
}

longhorn_record() { kubectl get nodes.longhorn.io "$1" -n longhorn-system -o name; }

writer_ready() { kubectl rollout status deployment/writer -n "$namespace" --timeout=10s >/dev/null 2>&1; }

# scale COUNT LOG changes the number of workers and updates the cluster.
scale() {
	COUNT="$1" yq -i '.spec.cluster.workers = (strenv(COUNT) | to_number)' ksail.yaml
	: | ksail cluster update --yes 2>&1 | tee "$LOG_DIR/$2.log" || fail "the update to $1 worker(s) failed"
}

echo "=== Creating the cluster: one control plane and two workers ==="
ksail project init --name "$CLUSTER_NAME" --distribution Talos --provider Hetzner --control-planes 1 --workers 2
TALOS="$talos_version" yq -i '
	.spec.cluster.talos.version = strenv(TALOS)
	| .spec.cluster.talos.drainTimeout = "15m"
	| .spec.cluster.talos.extensions = ["siderolabs/iscsi-tools", "siderolabs/util-linux-tools"]
	| .spec.provider.hetzner.controlPlaneServerType = "cx33"
	| .spec.provider.hetzner.workerServerType = "cx33"' ksail.yaml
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
settle "both workers are Ready" workers_ready 2
first=$(workers)
expected=$(printf '%s\n' "${CLUSTER_NAME}-worker-1" "${CLUSTER_NAME}-worker-2")
[[ "$first" == "$expected" ]] || fail "expected worker 1 and 2, but found: $first"

echo "=== Installing Longhorn ==="
kubectl create namespace longhorn-system
kubectl label namespace longhorn-system pod-security.kubernetes.io/enforce=privileged
helm install longhorn longhorn --repo https://charts.longhorn.io --version "$longhorn_version" \
	--namespace longhorn-system --wait --timeout 15m --set persistence.defaultClass=false --set longhornUI.replicas=0 \
	--set csi.attacherReplicaCount=1 --set csi.provisionerReplicaCount=1 \
	--set csi.resizerReplicaCount=1 --set csi.snapshotterReplicaCount=1
for worker in $first; do
	settle "Longhorn can use $worker" longhorn_uses "$worker"
done

echo "=== From two workers to one ==="
scale 1 fewer
settle "one worker is left" workers_ready 1
removed=$(comm -23 <(printf '%s\n' "$first") <(workers))
echo "Removed: $removed"
longhorn_record "$removed" || fail "Longhorn has no record of $removed any more, so this shows nothing about its name"

echo "=== From one worker to two ==="
scale 2 more
settle "two workers are Ready" workers_ready 2
added=$(comm -13 <(printf '%s\n' "$first") <(workers))
[[ "$added" == "${CLUSTER_NAME}-worker-3" ]] || fail "expected a new worker 3, but the workers are: $(workers | tr '\n' ' ')"
echo "✅ The new worker is $added. Longhorn still holds the name of $removed"

echo "=== Storing data on the new worker only ==="
settle "Longhorn can use $added" longhorn_uses "$added"
kubectl patch nodes.longhorn.io "$added" -n longhorn-system --type merge -p '{"spec":{"tags":["new"]}}'
kubectl create namespace "$namespace"
kubectl apply -n "$namespace" -f - <<'YAML'
apiVersion: storage.k8s.io/v1
kind: StorageClass
metadata:
  name: new-worker
provisioner: driver.longhorn.io
parameters: {numberOfReplicas: "1", nodeSelector: new, staleReplicaTimeout: "30"}
---
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: data
spec:
  accessModes: [ReadWriteOnce]
  storageClassName: new-worker
  resources: {requests: {storage: 1Gi}}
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
settle "a program uses the volume" writer_ready
kubectl exec -n "$namespace" deployment/writer -- sh -c 'echo written >/data/file && sync && grep -qx written /data/file'
holder=$(kubectl get replicas.longhorn.io -n longhorn-system -o json | jq -r '[.items[].spec.nodeID] | unique | join(" ")')
[[ "$holder" == "$added" ]] || fail "the volume's copy is on '$holder', not on $added"
echo "✅ Longhorn stores data on the new worker"
