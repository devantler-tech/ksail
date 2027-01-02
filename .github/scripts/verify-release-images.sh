#!/usr/bin/env bash
# Verify the registry publication using the same source identity as release replay.
set -euo pipefail

scripts=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)
bash "$scripts/validate-release-ref.sh"
source_sha=${GITHUB_SHA-}
if [[ ! $source_sha =~ ^[0-9a-f]{40}$ ]]; then
	printf 'Invalid release source commit.\n' >&2
	exit 1
fi

tag=${GITHUB_REF#refs/tags/}
identity="https://github.com/devantler-tech/ksail/.github/workflows/cd.yaml@$GITHUB_REF"
for image in ghcr.io/devantler-tech/ksail ghcr.io/devantler-tech/ksail-steer; do
	if ! digest=$(docker buildx imagetools inspect --format '{{.Manifest.Digest}}' "$image:$tag"); then
		printf 'Could not resolve the published digest for %s.\n' "$image:$tag" >&2
		exit 1
	fi
	if [[ ! $digest =~ ^sha256:[0-9a-f]{64}$ ]]; then
		printf 'Invalid published digest for %s.\n' "$image:$tag" >&2
		exit 1
	fi
	if ! cosign verify --certificate-identity "$identity" \
		--certificate-oidc-issuer https://token.actions.githubusercontent.com \
		--certificate-github-workflow-sha "$source_sha" "$image@$digest" >/dev/null; then
		printf 'Could not verify the published signature for %s.\n' "$image@$digest" >&2
		exit 1
	fi
	printf 'Verified published signature for %s.\n' "$image@$digest"
done
