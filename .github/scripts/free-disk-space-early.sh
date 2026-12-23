#!/usr/bin/env bash
# Frees disk space without making the job wait for it. Runners start with about 86 GB free, and
# removing the unused tools took a median of two minutes in every job. With at least 64 GB free,
# the removal continues in the background. Below that, or when the space is unknown, the job waits.
set -euo pipefail

cleanup="$(cd "$(dirname "${BASH_SOURCE[0]}")/../actions/free-disk-space" && pwd)/free-disk-space.sh"
free_gb="$(df --output=avail -BG / | tail -1 | tr -dc '0-9')" || free_gb=''

if [[ -z "$free_gb" ]] || ((free_gb < 64)); then
	exec bash "$cleanup"
fi

# Later steps start containers, so this part must be done first.
if [[ "${DOCKER_PRUNE:-false}" == true ]]; then
	docker system prune -af --volumes || true
fi

# The runner waits for a step's streams to close, so the background process must not hold them.
DOCKER_PRUNE=false nohup bash "$cleanup" </dev/null >/dev/null 2>&1 &
echo "Free disk space on /: ${free_gb}G. Removing unused tools in the background."
