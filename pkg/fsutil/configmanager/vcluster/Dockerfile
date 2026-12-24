# This file is the source of truth for container image versions used in Go code.
# Dependabot is configured to update this file, but ghcr.io multi-arch images
# may not be tracked (see dependabot-core#13383). Update manually if needed.
# Go code reads from it via go:embed.
#
# Image mappings:
# - ghcr.io/loft-sh/vcluster-pro → ChartVersion() in images.go
# - ghcr.io/loft-sh/kubernetes → KubernetesVersion() in images.go

FROM ghcr.io/loft-sh/vcluster-pro:0.38.1@sha256:1cb5ebe3edeb4f1fbace85ca82e88662d2379591f299d4fc98473c9071ae9525
FROM ghcr.io/loft-sh/kubernetes:v1.37.4@sha256:20cbcf293a152412efc59de51250202dfd848b948a19accaab924db1e6550d29
