#!/usr/bin/env bash
set -euo pipefail

action_dir=$(CDPATH='' cd -- "$(dirname -- "$0")" && pwd -P)
fixture=$(mktemp -d)
trap 'rm -rf "$fixture"' EXIT
(
	cd "$action_dir/../../.."
	cp --parents \
		pkg/fsutil/configmanager/{k3d,kind,talos,vcluster}/Dockerfile \
		pkg/svc/installer/flux/Dockerfile.distribution \
		pkg/svc/provisioner/cluster/kwok/Dockerfile.controlplane \
		pkg/svc/provider/kubernetes/dind.go "$fixture"
)
cd "$fixture"
mkdir -p .github/workflows
workflow=.github/workflows/ci.yaml

inventory() {
	GITHUB_REPOSITORY="$1" bash "$action_dir/image-inventory.sh" additional-images
}

fail() {
	printf 'FAIL: %s\n%s\n' "$1" "$output" >&2
	exit 1
}

output=$(inventory example/consumer) || fail 'standalone caller could not list images without a CI workflow'
[[ $output == *docker.io/library/busybox:1.36.1* ]] || fail 'standalone image list lost its existing entries'
base=$output

cat >"$workflow" <<'YAML'
jobs:
  system-test-docker:
    strategy:
      matrix:
        include:
          - distribution: Vanilla
            provider: Docker
            kubernetes-upgrade-from: v1.80.0
            kubernetes-upgrade-to: v1.81.0
          - distribution: Talos
            provider: Docker
            args: ""
            kubernetes-upgrade-to: 'v1.92.4'
            kubernetes-upgrade-from: v1.91.3 # starting version
          - distribution: Talos
            provider: Docker
            args: "--name with-no-upgrade"
          - distribution: Talos
            provider: Hetzner
            kubernetes-upgrade-from: v1.82.0
            kubernetes-upgrade-to: v1.83.0
YAML

want=$(printf '%s\n' "$base" registry.k8s.io/kube-apiserver:v1.91.3 registry.k8s.io/kube-apiserver:v1.92.4 | sort)
output=$(inventory devantler-tech/ksail) || fail 'could not read the pins'
[[ $(sort <<<"$output") == "$want" ]] || fail 'wrong Talos Docker images'

output=$(inventory example/consumer) || fail 'standalone caller could not list images'
[[ $output == "$base" ]] || fail 'standalone caller included the upgrade pins'

printf '%s\n' 'module github.com/devantler-tech/ksail/v7' >go.mod
output=$(inventory '') || fail 'local KSail checkout could not list images'
[[ $(sort <<<"$output") == "$want" ]] || fail 'local KSail checkout missed the upgrade pins'

cat >>"$workflow" <<'YAML'
          # A second upgrade uses the first upgrade target as its starting version.
          - distribution: Talos
            provider: Docker
            kubernetes-upgrade-from: v1.92.4
            kubernetes-upgrade-to: v1.93.5
YAML
want=$(printf '%s\n' "$want" registry.k8s.io/kube-apiserver:v1.92.4 registry.k8s.io/kube-apiserver:v1.93.5 | sort)
output=$(inventory '') || fail 'rejected two upgrade rows'
[[ $(sort <<<"$output") == "$want" ]] || fail 'missed pins from a second upgrade row'

sed -i 's/kubernetes-upgrade-to: v1\.93\.5/kubernetes-upgrade-to: v1.92.4/' "$workflow"
if output=$(inventory example/ksail 2>&1); then fail 'accepted identical pins in a second row'; fi
[[ $output == *'two distinct stable versions'* ]] || fail 'identical pins were not reported'
sed -i '/# A second upgrade/,$d' "$workflow"

sed -i 's/v1\.92\.4/latest/' "$workflow"
if output=$(inventory devantler-tech/ksail 2>&1); then fail 'accepted an unrecognized pin'; fi
[[ $output == *'two distinct stable versions'* ]] || fail 'unrecognized pin was not reported'

sed -i '/kubernetes-upgrade-to: .*latest/d' "$workflow"
if output=$(inventory devantler-tech/ksail 2>&1); then fail 'accepted a missing pin'; fi
[[ $output == *'Talos Docker Kubernetes upgrade pin'* ]] || fail 'missing pin was not reported'

sed -i '/kubernetes-upgrade-from: v1\.91\.3/d' "$workflow"
if output=$(inventory devantler-tech/ksail 2>&1); then fail 'accepted a missing upgrade pair'; fi
[[ $output == *'Expected Talos Docker Kubernetes upgrade pins'* ]] || fail 'missing upgrade pair was not reported'

rm "$workflow"
if output=$(inventory '' 2>&1); then fail 'accepted a missing KSail workflow'; fi
[[ $output == *'Expected Talos Docker Kubernetes upgrade pins'* ]] || fail 'missing KSail workflow was not reported'

echo 'PASS: image-inventory'
