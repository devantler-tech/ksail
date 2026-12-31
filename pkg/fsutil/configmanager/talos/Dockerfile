# This file is the source of truth for container image versions used in Go code.
# Dependabot updates this file, and Go code reads from it via go:embed.
#
# Image mappings:
# - ghcr.io/siderolabs/talos → DefaultTalosImage in this package
# - ghcr.io/siderolabs/kubelet → DefaultKubernetesVersion in this package
#
# Keep the Talos image first: the CI image cache reads only the first line.

FROM ghcr.io/siderolabs/talos:v1.15.0@sha256:07e884678628418eb209d0345b7163bc71613cfc174ee3efd0fa36ba3608373d
FROM ghcr.io/siderolabs/kubelet:v1.38.0@sha256:8f59d39b1cf6a52109053571ddb2de5927bbeb8850b71c7852c8f73c46922e2e
