#!/usr/bin/env bash
# Shared inputs for the producer and standalone cache restoration.
set -euo pipefail

print_mirror_image_configs() {
	printf '%s\n' \
		"--distribution Vanilla --cni Cilium" \
		"--distribution Vanilla --cni Cilium --csi Enabled --load-balancer Enabled --metrics-server Enabled --policy-engine Kyverno --cert-manager Enabled --gitops-engine Flux" \
		"--distribution Vanilla --cni Calico --policy-engine Gatekeeper --gitops-engine ArgoCD" \
		"--distribution K3s --cni Cilium --gitops-engine Flux" \
		"--distribution K3s --cni Cilium --gitops-engine ArgoCD" \
		"--distribution Talos --cni Cilium --gitops-engine Flux" \
		"--distribution Talos --cni Cilium --gitops-engine ArgoCD" \
		"--distribution Talos --cni Cilium --load-balancer Enabled --gitops-engine Flux" \
		"--distribution VCluster --cni Cilium --gitops-engine Flux" \
		"--distribution VCluster --cni Cilium --gitops-engine ArgoCD"
}

# Node, control plane, and Flux distribution images are pulled outside the
# workload installer. CI workloads and network probes also need mirror copies.
print_additional_mirror_images() {
	local dockerfile
	for dockerfile in \
		pkg/fsutil/configmanager/vcluster/Dockerfile \
		pkg/svc/installer/flux/Dockerfile.distribution \
		pkg/svc/provisioner/cluster/kwok/Dockerfile.controlplane \
		pkg/fsutil/configmanager/k3d/Dockerfile \
		pkg/fsutil/configmanager/kind/Dockerfile \
		pkg/fsutil/configmanager/talos/Dockerfile; do
		grep '^FROM ' "$dockerfile" | sed 's/^FROM //'
	done
	# The nested-cluster tests run this Docker image as a pod.
	sed -n 's|^[[:space:]]*DinDImage = "\(.*\)"$|docker.io/library/\1|p' pkg/svc/provider/kubernetes/dind.go
	# vCluster starts this one by itself. A test in pkg/fsutil/configmanager/vcluster keeps it current.
	printf '%s\n' docker.io/coredns/coredns:1.14.2
	printf '%s\n' docker.io/traefik/whoami:v1.10 docker.io/library/busybox:1.36.1 docker.io/nicolaka/netshoot:v0.16
}

case "${1:-}" in
configs)
	print_mirror_image_configs
	;;
additional-images)
	print_additional_mirror_images
	;;
*)
	printf 'Usage: %s configs|additional-images\n' "$0" >&2
	exit 2
	;;
esac
