#!/usr/bin/env bash
# Prove the Docker Hub fixture is served by the Kind mirror with its upstream stopped.
set -euo pipefail

fail() {
	printf '%s\n' "$1" >&2
	exit 1
}

[[ ${GITHUB_ACTIONS:-} == true && ${RUNNER_ENVIRONMENT:-} == github-hosted ]] ||
	fail 'The offline Docker Hub fixture only runs on a GitHub-hosted CI runner.'

[[ $# == 3 && ( $1 == deny || $1 == restore ) ]] ||
	fail 'Usage: offline-docker-hub.sh deny|restore UPSTREAM_URL CONTAINER_NAME'

operation=$1
upstream=$2
container=$3
ipv4='([0-9]{1,3}\.){3}[0-9]{1,3}'
[[ $upstream =~ ^http://$ipv4:5505$ ]] || fail 'Expected an HTTP URL on the Docker bridge at port 5505.'
[[ ${GITHUB_RUN_ID:-} =~ ^[0-9]+$ && ${GITHUB_RUN_ATTEMPT:-} =~ ^[0-9]+$ &&
	$container == "ksail-docker-hub-offline-$GITHUB_RUN_ID-$GITHUB_RUN_ATTEMPT" ]] ||
	fail 'Expected the offline Docker Hub fixture container for this run attempt.'

curl_options=(--disable --noproxy '*' --silent --show-error --connect-timeout 2 --max-time 5
	--output /dev/null --write-out '%{http_code}')

if [[ $operation == restore ]]; then
	docker start "$container" >/dev/null || fail "Could not restart $container."
	for ((attempt = 0; attempt < 10; attempt++)); do
		if status=$(curl "${curl_options[@]}" "$upstream/v2/" 2>/dev/null) && [[ $status == 200 ]]; then
			echo "Restored the Docker Hub fixture upstream at $upstream."
			exit 0
		fi
		sleep 1
	done
	fail "The Docker Hub fixture upstream did not become ready at $upstream after restart."
fi

cluster=warm-mirror-export
node="$cluster-control-plane"
node_labels=$(docker inspect --type container --format \
	'{{index .Config.Labels "io.x-k8s.kind.cluster"}} {{index .Config.Labels "io.x-k8s.kind.role"}}' "$node")
[[ $node_labels == "$cluster control-plane" ]] || fail "$node is not the fixture control plane."

certs_dir=/etc/containerd/certs.d
if ! docker exec "$node" containerd config dump | awk -v expected="$certs_dir" '
	/^[[:space:]]*\[/ {
		registry = ($0 ~ /io[.]containerd[.]cri[.]v1[.]images.*[.]registry\]$/ ||
		            $0 ~ /io[.]containerd[.]grpc[.]v1[.]cri.*[.]registry\]$/)
	}
	registry && /^[[:space:]]*config_path[[:space:]]*=/ {
		value = $0
		sub(/^[^=]*=[[:space:]]*/, "", value)
		if (value == "\"" expected "\"" || value == "\047" expected "\047") found = 1
	}
	END { exit !found }
'; then
	fail 'The Kind CRI registry does not use the fixture hosts directory.'
fi

hosts=$(docker exec "$node" cat "$certs_dir/docker.io/hosts.toml")
mapfile -t routing < <(sed '/^[[:space:]]*$/d' <<<"$hosts")
[[ ${routing[0]:-} == "server = \"$upstream\"" ]] ||
	fail 'The Docker Hub fallback in Kind hosts.toml must match the synthetic upstream.'

# Kind generates one mirror table with pull and resolve capabilities.
mirror_table='^\[host\."(http://[^"]+)"\]$'
[[ ${#routing[@]} == 3 && ${routing[2]} == '  capabilities = ["pull", "resolve"]' &&
	${routing[1]} =~ $mirror_table ]] || fail 'Expected one Docker Hub mirror table in Kind hosts.toml.'
mirror=${BASH_REMATCH[1]}
mirror_container="$cluster-docker.io"
[[ $mirror == "http://$mirror_container:5000" ]] || fail 'Kind hosts.toml points at an unexpected Docker Hub mirror.'

# The mirror has no published port. Reach its Kind-network address from the Linux runner.
mirror_ip=$(docker inspect --type container --format \
	'{{with index .NetworkSettings.Networks "kind"}}{{.IPAddress}}{{end}}' "$mirror_container")
[[ $mirror_ip =~ ^$ipv4$ ]] || fail 'The Docker Hub mirror has no IPv4 address on the Kind network.'

published=$(docker port "$container" 5000/tcp)
[[ $published == "${upstream#http://}" ]] || fail 'The Docker Hub fixture container does not publish the configured upstream.'
docker stop "$container" >/dev/null || fail "Could not stop $container."

manifest=/v2/traefik/whoami/manifests/v1.10
accept='Accept: application/vnd.oci.image.index.v1+json, application/vnd.oci.image.manifest.v1+json, application/vnd.docker.distribution.manifest.list.v2+json, application/vnd.docker.distribution.manifest.v2+json'
upstream_result=0
curl "${curl_options[@]}" --header "$accept" "$upstream$manifest" >/dev/null 2>&1 || upstream_result=$?
[[ $upstream_result == 7 ]] || fail "Expected the stopped upstream to refuse $manifest (curl status $upstream_result)."

status=$(curl "${curl_options[@]}" --header "$accept" \
	--resolve "$mirror_container:5000:$mirror_ip" "$mirror$manifest") ||
	fail 'Could not reach the Kind Docker Hub mirror.'
[[ $status == 200 ]] || fail "The Kind Docker Hub mirror returned HTTP $status for $manifest."

echo "Docker Hub fallback $upstream refused $manifest; Kind mirror $mirror served it with HTTP $status."
