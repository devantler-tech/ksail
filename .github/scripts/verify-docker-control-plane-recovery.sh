#!/usr/bin/env bash
# Run on a dedicated Linux Docker runner with a candidate KSail binary.
set -euo pipefail

fail() {
  printf 'ERROR: %s\n' "$*" >&2
  exit 1
}

[[ $# == 1 ]] || fail "Usage: bash $0 /path/to/ksail"
ksail=$(realpath -- "$1")
[[ -f "$ksail" && -x "$ksail" ]] || fail "KSail binary is missing or not executable: $ksail"
for tool in docker kubectl jq; do
  command -v "$tool" >/dev/null || fail "Required command is missing: $tool"
done

workspace=$(mktemp -d "${RUNNER_TEMP:-${TMPDIR:-/tmp}}/ksail-recovery.XXXXXXXX")
suffix=${workspace##*.}
cluster_name="recovery-${suffix,,}"
context="admin@$cluster_name"
config="$workspace/ksail.yaml"
export KUBECONFIG="$workspace/kubeconfig"
# KSail also writes its Talos credentials under HOME.
export DOCKER_CONFIG="${DOCKER_CONFIG:-$HOME/.docker}"
export HOME="$workspace/home"
mkdir "$HOME"
cd "$workspace"

ks=("$ksail" --config "$config")
kube=(kubectl --kubeconfig "$KUBECONFIG" --context "$context")
owner_filters=(--filter label=talos.owned=true --filter "label=talos.cluster.name=$cluster_name")
cleanup_needed=0
stage='checking Docker'

cleanup() {
  local status=$? remaining
  trap - EXIT
  if (( status != 0 )); then
    printf 'Recovery trial failed while %s for %s.\n' "$stage" "$cluster_name" >&2
  fi
  if (( cleanup_needed )); then
    if ! "${ks[@]}" cluster delete --name "$cluster_name" --provider Docker \
      --kubeconfig "$KUBECONFIG" --force --delete-storage; then
      printf 'ERROR: KSail cleanup failed for %s.\n' "$cluster_name" >&2
      status=1
    fi
    if ! remaining=$(docker container ls --all --quiet "${owner_filters[@]}") || [[ -n "$remaining" ]]; then
      printf 'ERROR: Could not confirm removal of all Docker nodes for %s.\n' "$cluster_name" >&2
      status=1
    fi
  fi
  exit "$status"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

# Inventory only labeled control planes. Avoid logging Docker's container environment.
control_planes() {
  local ids
  local -a containers
  ids=$(docker container ls --all --no-trunc --quiet "${owner_filters[@]}" \
    --filter label=talos.type=controlplane) || return
  if [[ -z "$ids" ]]; then
    printf '[]\n'
    return
  fi
  mapfile -t containers <<< "$ids"
  docker container inspect "${containers[@]}" | jq -c --arg network "$cluster_name" '
    map({
      id: .Id,
      name: .Config.Hostname,
      ip: .NetworkSettings.Networks[$network].IPAddress,
      running: .State.Running,
      started: .State.StartedAt,
      ports: (.NetworkSettings.Ports["6443/tcp"] // []),
      volumes: [.Mounts[] | select(.Type == "volume") | .Name]
    }) | sort_by(.id)
  '
}

node_state() {
  jq -c 'map({id, name, ip, running, started}) | sort_by(.id)'
}

existing=$(docker container ls --all --quiet "${owner_filters[@]}")
[[ -z "$existing" ]] || fail "The generated cluster name already has Docker containers: $cluster_name"

stage='creating a three-control-plane Talos Docker cluster'
"$ksail" project init --distribution Talos --provider Docker --name "$cluster_name" \
  --context "$context" --kubeconfig "$KUBECONFIG" --control-planes 3 --workers 0 \
  --csi Disabled --load-balancer Disabled --metrics-server Disabled --no-devcontainer
cleanup_needed=1
"${ks[@]}" cluster create

stage='identifying the published API container and pinning running versions'
initial=$(control_planes)
jq -e 'length == 3 and all(.[]; .running and (.ip | length > 0))' <<< "$initial" >/dev/null \
  || fail "Expected three running control-plane containers on the test network: $initial"
server=$("${kube[@]}" config view --minify -o json | jq -er '.clusters[0].cluster.server')
[[ "$server" =~ ^https://127[.]0[.]0[.]1:([0-9]+)$ ]] \
  || fail "Expected a published loopback API endpoint, got $server"
host_port=${BASH_REMATCH[1]}
target=$(jq -ce --arg port "$host_port" '
  [.[] | select(any(.ports[]; .HostPort == $port))]
  | if length == 1 then .[0] else error("Expected one matching API publisher") end
' <<< "$initial")
target_id=$(jq -r '.id' <<< "$target")
target_name=$(jq -r '.name' <<< "$target")
survivors=$(jq -c --arg id "$target_id" 'map(select(.id != $id))' <<< "$initial")
expected_survivors=$(node_state <<< "$survivors")
survivor_ip=$(jq -r '.[0].ip' <<< "$survivors")
survivor_names=$(jq -r '.[] | "node/" + .name' <<< "$survivors")
mapfile -t survivor_nodes <<< "$survivor_names"

"${kube[@]}" wait --for=condition=Ready --timeout=120s "node/$target_name" "${survivor_nodes[@]}"
kubernetes_version=$("${kube[@]}" version --request-timeout=30s -o json \
  | jq -er '.serverVersion.gitVersion | select(test("^v[0-9]+\\.[0-9]+\\.[0-9]+$"))')
talos_version=$("${kube[@]}" get nodes --request-timeout=30s -o json | jq -er '
  [.items[].status.nodeInfo.osImage] | unique
  | if length == 1 then
      .[0] | capture("^Talos \\((?<version>v[0-9]+\\.[0-9]+\\.[0-9]+)\\)$").version
    else error("Expected one running Talos version") end
')
update=("${ks[@]}" cluster update --kubernetes-version "$kubernetes_version" \
  --distribution-version "$talos_version")
printf 'Testing %s with Kubernetes %s and Talos %s.\n' "$cluster_name" "$kubernetes_version" "$talos_version"

# Keep the endpoint KSail saved intact. Only kubectl's verification calls use
# the survivor's address, with the original API certificate name.
cp "$KUBECONFIG" "$workspace/verification.kubeconfig"
survivor_kube=(kubectl --kubeconfig "$workspace/verification.kubeconfig" --context "$context" \
  --server "https://$survivor_ip:6443" --tls-server-name 127.0.0.1)

stage='removing only the API-publishing control plane and its volumes'
printf 'Removing %s, which publishes Kubernetes API port %s.\n' "$target_name" "$host_port"
docker container stop "$target_id"
docker container rm --volumes "$target_id"
after_removal=$(control_planes)
[[ $(node_state <<< "$after_removal") == "$expected_survivors" ]] \
  || fail "Expected the same two running control planes after removing $target_name"
remaining_volumes=$(docker volume ls --quiet)
jq -e --arg remaining "$remaining_volumes" '
  ($remaining | split("\n")) as $names
  | all(.volumes[]; . as $volume | ($names | index($volume)) == null)
' <<< "$target" >/dev/null || fail "Docker retained a volume from $target_name"
"${survivor_kube[@]}" wait --for=condition=Ready --timeout=90s "${survivor_nodes[@]}"

stage='checking the pinned dry-run recovery plan'
"${update[@]}" --dry-run --output json | tee "$workspace/recovery-plan.json"
jq -es '
  length == 1 and (.[0] |
    any(.inPlaceChanges[]?; .field == "cluster.controlPlanes" and .oldValue == "2" and .newValue == "3")
    and ((.recreateRequired | length) == 0)
    and ((.rollingRecreate | length) == 0)
    and ((.rebootRequired | length) == 0)
    and ((.wipeRequired | length) == 0))
' "$workspace/recovery-plan.json" >/dev/null \
  || fail "Expected an in-place cluster.controlPlanes change from 2 to 3 with no disruptive changes"
after_dry_run=$(control_planes)
[[ $(node_state <<< "$after_dry_run") == "$expected_survivors" ]] || fail "The dry run changed the Docker control planes"
cmp -s "$KUBECONFIG" "$workspace/verification.kubeconfig" || fail "The dry run changed the kubeconfig"

stage='applying the pinned recovery update'
"${update[@]}" --yes

stage='verifying the replacement control plane'
restored=$(control_planes)
replacement=$(jq -cer --argjson survivors "$survivors" '
  ($survivors | map(.id)) as $ids
  | if length != 3 or any(.[]; .running != true) then error("Expected three running control planes") else . end
  | [.[] | .id as $id | select(($ids | index($id)) == null)]
  | if length == 1 then .[0] else error("Expected one replacement and two original survivors") end
' <<< "$restored")
replacement_name=$(jq -er '.name' <<< "$replacement")
replacement_ip=$(jq -er '.ip | select(length > 0)' <<< "$replacement")
"${survivor_kube[@]}" wait --for=create --timeout=120s "node/$replacement_name"
"${survivor_kube[@]}" wait --for=condition=Ready --timeout=180s "node/$replacement_name" "${survivor_nodes[@]}"
replacement_kube=(kubectl --kubeconfig "$workspace/verification.kubeconfig" --context "$context" \
  --server "https://$replacement_ip:6443" --tls-server-name 127.0.0.1 --request-timeout=5s)
ready=
for _ in {1..12}; do
  if ready=$("${replacement_kube[@]}" get --raw=/readyz 2>/dev/null) && [[ "$ready" == ok ]]; then
    break
  fi
  sleep 5
done
[[ "$ready" == ok ]] || fail "The replacement Kubernetes API did not become ready"

stage='checking the pinned dry run after recovery'
"${update[@]}" --dry-run --output json | tee "$workspace/converged-plan.json"
jq -es '
  length == 1 and (.[0] | .totalChanges == 0 and (.unknownBaseline | length) == 0 and (.notices | length) == 0)
' \
  "$workspace/converged-plan.json" >/dev/null \
  || fail "Expected no changes or unreadable components after recovery"
printf 'Recovered %s as %s and confirmed the pinned dry run reports no changes.\n' "$target_name" "$replacement_name"
