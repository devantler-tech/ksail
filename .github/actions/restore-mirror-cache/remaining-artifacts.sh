#!/usr/bin/env bash
# Print the mirror artifact IDs that still have to be downloaded, separated by commas.
#
# One connection sometimes gets stuck while the others finish within a minute. The next try then
# needs a new connection for that file only. Everything kept here is still checked by
# mirror-artifact.sh before it is used.
set -euo pipefail

directory=${1:?archive directory is required}
key=${2:?validated cache key is required}
IFS=, read -r -a ids <<<"${3:?the four producer artifact IDs are required}"

# The files in each artifact, in the order of the IDs that ci.yaml publishes.
artifacts=(
	"docker.io.tar"
	"ghcr.io.tar"
	"quay.io.tar"
	"registry.k8s.io.tar ecr-public.aws.com.tar cache-key SHA256SUMS"
)

checksum=(sha256sum)
if ! command -v sha256sum >/dev/null 2>&1; then
	checksum=(shasum -a 256)
fi

arrived() {
	local path="$directory/$1"
	[[ -f "$path" && ! -L "$path" && -s "$path" ]] || return 1

	if [[ "$1" == SHA256SUMS ]]; then
		return 0
	elif [[ -s "$directory/SHA256SUMS" ]]; then
		local expected actual
		expected=$(awk -v name="$1" '$2 == name { print $1 }' "$directory/SHA256SUMS")
		actual=$("${checksum[@]}" <"$path")
		[[ "$expected" == "${actual%% *}" ]]
	else
		# The checksums have not arrived yet. A file that was cut off is not a readable archive.
		tar -tf "$path" >/dev/null 2>&1
	fi
}

# Files of another producer are never kept.
if [[ -f "$directory/cache-key" && "$(cat "$directory/cache-key")" != "$key" ]]; then
	echo "$3"
	exit 0
fi

remaining=()
for number in "${!ids[@]}"; do
	for file in ${artifacts[$number]}; do
		if ! arrived "$file"; then
			remaining+=("${ids[$number]}")
			break
		fi
	done
done

(
	IFS=,
	echo "${remaining[*]-}"
)
