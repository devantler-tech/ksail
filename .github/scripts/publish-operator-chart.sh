#!/usr/bin/env bash
# Publish and verify the immutable chart manifest before release publication can succeed.
set -euo pipefail
export LC_ALL=C

root_dir=$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)
bash "$root_dir/.github/scripts/validate-release-ref.sh"
version=${GITHUB_REF#refs/tags/v}
repository=ghcr.io/devantler-tech/charts/ksail-operator

helm package "$root_dir/charts/ksail-operator" --version "$version" --app-version "$version"
# Helm's receipt names the pushed artifact and its manifest digest. Do not sign a
# mutable tag or silently accept a missing, ambiguous or mismatched receipt.
# GHCR can answer "not found" for the manifest it just stored when the push tags it (#8673).
# Only that answer is retried: the package is already built, so each push sends the same bytes.
readonly max_attempts=3 tag_not_found='^Error: failed to perform "Tag" on destination: sha256:[0-9a-f]{64}: not found$'
for ((attempt = 1; ; attempt++)); do
	if receipt=$(helm push "ksail-operator-${version}.tgz" oci://ghcr.io/devantler-tech/charts 2>&1); then
		break
	fi
	printf '%s\n' "$receipt" >&2
	if ((attempt == max_attempts)) || ! grep -Eq "$tag_not_found" <<<"$receipt"; then
		exit 1
	fi
	printf 'The registry does not show the pushed chart yet; retrying (%d of %d).\n' "$((attempt + 1))" "$max_attempts" >&2
	sleep $((attempt * 10))
done
printf '%s\n' "$receipt"
pushed=$(sed -n 's/^Pushed: //p' <<<"$receipt")
digest=$(sed -n 's/^Digest: //p' <<<"$receipt")
if [[ $pushed != "$repository:$version" || ! $digest =~ ^sha256:[0-9a-f]{64}$ ]]; then
	printf 'Invalid chart push receipt: expected the release chart and one SHA-256 manifest digest.\n' >&2
	exit 1
fi

artifact="$repository@$digest"
cosign sign --yes "$artifact"
cosign verify \
	--certificate-oidc-issuer https://token.actions.githubusercontent.com \
	--certificate-identity "https://github.com/devantler-tech/ksail/.github/workflows/cd.yaml@$GITHUB_REF" \
	"$artifact"
