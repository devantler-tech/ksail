#!/usr/bin/env bash
set -euo pipefail

umask 077
registry_config=$(mktemp -d "$RUNNER_TEMP/anonymous-registry.XXXXXXXX")
printf '%s\n' '{"auths":{}}' > "$registry_config/config.json"
{
  printf 'DOCKER_CONFIG=%s\n' "$registry_config"
  printf 'REGISTRY_AUTH_FILE=%s\n' "$registry_config/config.json"
} >> "$GITHUB_ENV"
