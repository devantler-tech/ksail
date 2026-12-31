#!/usr/bin/env bash
# Best-effort Docker K3s diagnostics after a failed system-test start (ksail#9165).
# The caller bounds the entire collection and owns the retry and its result.
set -euo pipefail

cluster_name="${1:-}"
if [[ -z "$cluster_name" ]]; then
	# Like lifecycle start, prefer KSail's metadata name over the k3d name.
	# With default init arguments only the generated k3d.yaml may hold the name.
	# Only look in the test project, since the current context may have changed.
	if [[ ! -f ksail.yaml || -L ksail.yaml || -n "${KSAIL_METADATA_NAME:-}" ]] ||
		! cluster_name=$(yq -er 'select(.kind == "Cluster" and .spec.cluster.distribution == "K3s"
		  and (.spec.cluster.provider // "Docker") == "Docker") | .metadata.name // ""' ksail.yaml 2>/dev/null); then
		echo 'K3s server diagnostics skipped: test cluster configuration unavailable'
		exit 0
	fi
	if [[ -z "$cluster_name" && -f k3d.yaml && ! -L k3d.yaml ]] &&
		[[ $(yq -er '.spec.cluster.distributionConfig // "k3d.yaml"' ksail.yaml 2>/dev/null) == k3d.yaml ]]; then
		cluster_name=$(yq -er 'select(.kind == "Simple") | .metadata.name' k3d.yaml 2>/dev/null) || cluster_name=''
	fi
fi

if [[ ! "$cluster_name" =~ ^[a-z]([a-z0-9-]{0,61}[a-z0-9])?$ ]]; then
	echo 'K3s server diagnostics skipped: no verified test cluster name'
	exit 0
fi

# Include stopped containers and narrow by both labels before identifying the server.
if ! server=$(docker ps --all --no-trunc --filter "label=k3d.cluster=$cluster_name" \
	--filter 'label=k3d.role=server' --format '{{.ID}} {{.Names}}' 2>/dev/null); then
	echo 'K3s server diagnostics unavailable: Docker listing failed'
	exit 0
fi
server_format="^([a-f0-9]{64}) (k3d-${cluster_name}-server-[0-9]{1,9})$"
if [[ ! "$server" =~ $server_format ]]; then
	echo 'K3s server diagnostics skipped: expected exactly one matching server container'
	exit 0
fi
server_id="${BASH_REMATCH[1]}"
server_name="${BASH_REMATCH[2]}"

state_format='^(created|running|paused|restarting|removing|exited|dead) (true|false) (true|false) (-?[0-9]{1,10}) ([0-9]{1,10})$'
if state=$(docker inspect --type container \
	--format '{{.State.Status}} {{.State.Running}} {{.State.OOMKilled}} {{.State.ExitCode}} {{.RestartCount}}' "$server_id" 2>/dev/null) &&
	[[ "$state" =~ $state_format ]]; then
	printf 'K3s server %s: state=%s running=%s oom-killed=%s exit-code=%s restarts=%s\n' \
		"$server_name" "${BASH_REMATCH[@]:1}"
else
	printf 'K3s server %s: state unavailable\n' "$server_name"
fi

# Only emit the Docker timestamp and recognized excerpts. Free-form log text may contain
# credentials, even when it contains a recognizable error, so never print the whole message.
if excerpts=$(docker logs --tail 60 --timestamps "$server_id" 2>&1 | LC_ALL=C awk '
  NR <= 60 && $1 ~ /^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}([.][0-9]{1,9})?Z$/ {
    message = tolower($0)
    if (message ~ /failed to reserve sandbox name|is reserved for/) excerpt = "pod sandbox name already reserved"
    else if (message ~ /etcdserver: no leader/) excerpt = "etcdserver: no leader"
    else if (message ~ /failed to test datastore connection/) excerpt = "failed to test datastore connection"
    else if (message ~ /context deadline exceeded/) excerpt = "context deadline exceeded"
    else if (message ~ /connection refused/) excerpt = "connection refused"
    else if (message ~ /no space left on device/) excerpt = "no space left on device"
    else if (message ~ /out of memory/) excerpt = "out of memory"
    else if (message ~ /level=(error|fatal|panic)[[:space:]]|"level":[[:space:]]*"(error|fatal|panic)"/) excerpt = "server error (message omitted)"
    else next
    printf "  %s %s\n", $1, excerpt
  }
'); then
	if [[ -n "$excerpts" ]]; then
		printf 'Recent K3s server log excerpts:\n%s\n' "$excerpts"
	else
		echo 'No recognized diagnostics in the last 60 K3s server log lines'
	fi
else
	echo 'Recent K3s server logs unavailable'
fi
