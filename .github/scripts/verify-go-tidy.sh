#!/usr/bin/env bash
# Check that go.mod and go.sum are tidy, and retry only a check that gave no answer.
#
# `go mod tidy -diff` needs modules that `go mod download` does not fetch, so a
# download step before it is not enough (#8053). An untidy module prints the diff.
# A lost download fails without one, and only that is tried again. This reads no
# error text, because the wording differs between operating systems.
set -euo pipefail

for attempt in 1 2 3; do
	status=0
	diff=$(go mod tidy -diff) || status=$?

	if [[ "${status}" -eq 0 && -z "${diff}" ]]; then
		exit 0
	fi

	if [[ -n "${diff}" ]]; then
		printf '%s\n' "${diff}"
		printf '::error::go.mod or go.sum is not tidy. Run go mod tidy and commit the result.\n' >&2
		exit 1
	fi

	if [[ "${attempt}" -eq 3 ]]; then
		printf '::error::go mod tidy gave no result after 3 attempts.\n' >&2
		exit "${status}"
	fi

	delay=$((attempt * 5))
	printf '::warning::go mod tidy attempt %s/3 gave no result; retrying in %ss.\n' "${attempt}" "${delay}" >&2
	sleep "${delay}"
done
