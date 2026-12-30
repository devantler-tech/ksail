# This file is the source of truth for container image versions used in Go code.
# Dependabot updates this file, and Go code reads from it via go:embed.
#
# Image mappings:
# - ghcr.io/siderolabs/talos → DefaultTalosImage in this package
# - ghcr.io/siderolabs/kubelet → DefaultKubernetesVersion in this package
#
# Keep the Talos image first: the CI image cache reads only the first line.

FROM ghcr.io/siderolabs/talos:v1.14.9@sha256:bc3380400bdb09415e2b652ec3ccd95bedad49bad7e36baca8df09c315e5f4ad
FROM ghcr.io/siderolabs/kubelet:v1.37.4@sha256:fd044185da778d850533eb5b5c5ce0fde12c5265efea8b3f9857cc3c301cb87a
