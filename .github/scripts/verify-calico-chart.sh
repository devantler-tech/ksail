#!/usr/bin/env bash
# Checks that both Calico charts KSail installs are published at the version of the calico/node image.
# A version missing from the chart index and a failed download are reported as different problems.
# Both fail the check.
set -euo pipefail

dockerfile="${CALICO_DOCKERFILE:-pkg/svc/installer/cni/calico/Dockerfile}"
retry_delay="${CALICO_RETRY_DELAY_SECONDS:-10}"
repo_url="https://docs.tigera.io/calico/charts"
attempts=3

# retry runs a command up to $attempts times. It prints the output of each failed attempt at once, so
# the error is in the log even if the job is stopped before the last attempt.
retry() {
	local attempt output
	for ((attempt = 1; attempt <= attempts; attempt++)); do
		if output="$("$@" 2>&1)"; then
			return 0
		fi
		echo "Attempt $attempt of $attempts failed: $*"
		printf '%s\n' "$output"
		if ((attempt < attempts)); then
			sleep "$retry_delay"
		fi
	done
	return 1
}

# download_failed reports a problem that says nothing about the pinned version.
download_failed() {
	echo "::error::Could not download $1 after $attempts attempts. This does not mean that the pinned version is wrong. Helm's error is above."
}

# Mirror version.go's chartVersion(): the chart version is the calico/node image tag
# (FROM docker.io/calico/node:<tag>@sha256:…).
version="$(sed -nE 's|.*FROM[[:space:]]+docker\.io/calico/node:([^@[:space:]]+).*|\1|p' "$dockerfile" | head -1)"
if [ -z "$version" ]; then
	echo "::error file=$dockerfile::Could not derive the calico/node tag from $dockerfile — has the FROM line format changed? Update this guard and version.go together."
	exit 1
fi
echo "Derived Calico chart version: $version"

# Adding the repository downloads its index.
if ! retry helm repo add --force-update projectcalico "$repo_url"; then
	download_failed "the chart index from $repo_url"
	exit 1
fi
index="$(helm search repo projectcalico/ --versions --devel --output json)"

# The installer installs BOTH the operator chart and the CRD chart at this version (installer.go
# chartSpec/crdChartSpec); a bump that outpaces either chart leaves the install unresolvable.
status=0
for chart in tigera-operator projectcalico.org.v3; do
	published="$(jq --arg name "projectcalico/$chart" --arg version "$version" \
		'any(.[]; .name == $name and .version == $version)' <<<"$index")"
	if [ "$published" != "true" ]; then
		echo "::error file=$dockerfile::projectcalico/$chart has no published $version chart. The calico/node image tag was bumped ahead of the tigera-operator chart release — pin $dockerfile to a calico/node tag whose matching chart is published at $repo_url (the calico/node tag must equal the chart version)."
		status=1
	elif ! retry helm show chart "projectcalico/$chart" --version "$version"; then
		download_failed "projectcalico/$chart $version (listed in the chart index)"
		status=1
	else
		echo "✅ projectcalico/$chart $version is published"
	fi
done
exit "$status"
