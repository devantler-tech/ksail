#!/usr/bin/env bash
# Keep calling a LoadBalancer Service while a command replaces the workers behind it (ksail#9604).
#
#   load-balancer-during-resize.sh ksail cluster update ...
#
# It fails when the command fails, when a call ran into its time limit, or when the command did not
# take each of the first workers out of the load balancers. The numbers are printed in every case.
set -euo pipefail

namespace=load-balancer-resize-trial
call_limit=10
work="$(mktemp -d)"
calls="$work/calls"
pid=""

cleanup() {
	[[ -z "$pid" ]] || kill "$pid" 2>/dev/null || true
	# Deleting the Service is what removes the paid load balancer, so wait until it is gone.
	kubectl delete namespace "$namespace" --ignore-not-found --timeout=5m ||
		echo '⚠️ The load balancer trial could not clean up; deleting the cluster removes its load balancer' >&2
}

fail() {
	echo "❌ ERROR: $*" >&2
	exit 1
}

mapfile -t workers < <(kubectl get nodes --selector '!node-role.kubernetes.io/control-plane' \
	--output jsonpath='{range .items[*]}{.metadata.name}{"\n"}{end}')
((${#workers[@]} >= 2)) || fail 'the load balancer trial needs at least two workers'

trap cleanup EXIT

# One copy always stays up: the budget holds a drain back until the other copy is ready. A failed
# call then comes from the load balancer and not from a missing copy.
kubectl create namespace "$namespace"
kubectl apply --namespace "$namespace" --filename - <<EOF
apiVersion: apps/v1
kind: Deployment
metadata:
  name: whoami
spec:
  replicas: 2
  selector:
    matchLabels: {app: whoami}
  template:
    metadata:
      labels: {app: whoami}
    spec:
      affinity:
        podAntiAffinity:
          preferredDuringSchedulingIgnoredDuringExecution:
            - weight: 100
              podAffinityTerm:
                topologyKey: kubernetes.io/hostname
                labelSelector:
                  matchLabels: {app: whoami}
      containers:
        - name: whoami
          image: ${TEST_IMAGE:-traefik/whoami:v1.10}
          ports: [{containerPort: 80}]
          readinessProbe: {httpGet: {path: /health, port: 80}, periodSeconds: 2}
---
apiVersion: policy/v1
kind: PodDisruptionBudget
metadata:
  name: whoami
spec:
  minAvailable: 1
  selector:
    matchLabels: {app: whoami}
---
apiVersion: v1
kind: Service
metadata:
  name: whoami
  annotations:
    load-balancer.hetzner.cloud/location: ${LOAD_BALANCER_LOCATION:-fsn1}
    load-balancer.hetzner.cloud/use-private-ip: "true"
spec:
  type: LoadBalancer
  selector: {app: whoami}
  ports: [{port: 80}]
EOF
kubectl rollout status deployment/whoami --namespace "$namespace" --timeout=5m
kubectl wait service/whoami --namespace "$namespace" --timeout=5m \
	--for=jsonpath='{.status.loadBalancer.ingress[0].ip}'
address="$(kubectl get service whoami --namespace "$namespace" \
	--output jsonpath='{.status.loadBalancer.ingress[0].ip}')"
curl --silent --show-error --fail --noproxy '*' --max-time 5 --retry 30 --retry-delay 5 \
	--retry-all-errors --output /dev/null "http://$address/" || fail "nothing answers at $address"

# Each call writes one line: curl's exit code, the HTTP status and the seconds it took. A slow call
# doesn't hold the next one back.
call() {
	local result status=0
	result="$(curl --silent --noproxy '*' --max-time "$call_limit" --output /dev/null \
		--write-out '%{http_code} %{time_total}' "http://$address/")" || status=$?
	echo "$status $result $(date -u +%T)" >>"$calls"
}
keep_calling() {
	while :; do
		call &
		sleep 0.3
	done
}
: >"$calls"
keep_calling &
pid=$!

status=0
"$@" 2>&1 | tee "$work/command.log" || status=$?

kill "$pid"
pid=""
sleep "$((call_limit + 1))" # Let the last calls end.

total="$(wc -l <"$calls")"
timeouts="$(awk '$1 == 28' "$calls" | wc -l)"
refused="$(awk '$1 != 28 && ($1 != 0 || $2 != 200)' "$calls" | wc -l)"
slowest="$(awk '$3 > max { max = $3 } END { print max + 0 }' "$calls")"
echo "=== Load balancer: $total calls, $timeouts ran into the limit of ${call_limit}s," \
	"$refused failed otherwise, slowest ${slowest}s ==="
awk '$1 != 0 || $2 != 200' "$calls" | head -20

((status == 0)) || fail "the command failed with exit code $status"
((total > 0)) || fail 'no call was made'
for worker in "${workers[@]}"; do
	grep -qF "Taking $worker out of the load balancers" "$work/command.log" ||
		fail "$worker was not taken out of the load balancers"
done
((timeouts == 0)) || fail "$timeouts calls ran into their limit"
echo "✅ ${#workers[@]} workers left the load balancer before they were deleted, and no call ran into its limit"
