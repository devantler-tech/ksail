#!/usr/bin/env bash
set -euo pipefail

run_id=${GITHUB_RUN_ID:?missing workflow run ID}
attempt=${GITHUB_RUN_ATTEMPT:-1}
if [[ ! "$run_id" =~ ^[0-9]{1,20}$ || ! "$attempt" =~ ^[0-9]{1,5}$ ]]; then
  echo 'Invalid workflow run identity for the disposable CSI volume.' >&2
  exit 1
fi

namespace="ksail-hetzner-csi-${run_id}-${attempt}"
deployment=deployment/hcloud-csi-controller
claim=pvc/ksail-csi-smoke
volume=''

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
