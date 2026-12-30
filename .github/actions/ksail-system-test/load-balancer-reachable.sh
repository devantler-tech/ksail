#!/usr/bin/env bash
# Call a LoadBalancer Service from the Docker host, the way someone who just made the cluster does.
set -euo pipefail

namespace=load-balancer-trial

fail() {
	echo "Load balancer trial: $*" >&2
	kubectl "${target[@]}" get service,pods --namespace "$namespace" --output wide >&2 || true
	kubectl "${target[@]}" get ipaddresspools.metallb.io,nodes --all-namespaces --output wide >&2 || true
	exit 1
}

cleanup() {
	kubectl "${target[@]}" delete namespace "$namespace" --ignore-not-found --timeout=120s || true
}

cluster_name="$(grep -oP '(?<=--name\s)\S+' <<<"$ARGS")" || {
	echo 'Load balancer trial: an explicit cluster name is required' >&2
	exit 1
}
target=(--context "admin@$cluster_name")
trap cleanup EXIT

kubectl "${target[@]}" create namespace "$namespace"
kubectl "${target[@]}" create deployment whoami --namespace "$namespace" --image "$TEST_IMAGE"
kubectl "${target[@]}" expose deployment whoami --namespace "$namespace" --type LoadBalancer --port 80
kubectl "${target[@]}" rollout status deployment/whoami --namespace "$namespace" --timeout=180s ||
	fail 'the test workload did not become ready'
kubectl "${target[@]}" wait service/whoami --namespace "$namespace" --timeout=120s \
	--for=jsonpath='{.status.loadBalancer.ingress[0].ip}' || fail 'the Service got no address'

address="$(kubectl "${target[@]}" get service whoami --namespace "$namespace" \
	--output jsonpath='{.status.loadBalancer.ingress[0].ip}')"
body="$(curl --silent --show-error --fail --noproxy '*' --max-time 5 --retry 12 --retry-delay 5 \
	--retry-all-errors "http://$address/")" || fail "nothing answers at $address from the Docker host"
grep -q '^Hostname: whoami-' <<<"$body" || fail "something other than the test workload answers at $address"
echo "✅ The LoadBalancer Service answers at $address from the Docker host"
