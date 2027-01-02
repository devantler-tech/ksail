#!/usr/bin/env bash
# Run on a dedicated Linux Docker runner with a candidate KSail binary.
set -euo pipefail

fail() {
  printf 'ERROR: %s\n' "$*" >&2
  exit 1
}

[[ $# == 2 ]] || fail "Usage: bash $0 /path/to/ksail /path/to/checksum-verified-talosctl"
ksail=$(realpath -- "$1")
talosctl=$(realpath -- "$2")
[[ -f "$ksail" && -x "$ksail" ]] || fail "KSail binary is missing or not executable: $ksail"
[[ -f "$talosctl" && -x "$talosctl" ]] || fail 'The verified talosctl binary is missing or not executable'
for tool in docker kubectl jq timeout yq; do
  command -v "$tool" >/dev/null || fail "Required command is missing: $tool"
done

workspace=$(mktemp -d "${RUNNER_TEMP:-${TMPDIR:-/tmp}}/ksail-recovery.XXXXXXXX")
suffix=${workspace##*.}
cluster_name="recovery-${suffix,,}"
context="admin@$cluster_name"
config="$workspace/ksail.yaml"
talosconfig="$workspace/talosconfig"
export KUBECONFIG="$workspace/kubeconfig"
cd "$workspace"

ks=("$ksail" --config "$config")
kube=(kubectl --kubeconfig "$KUBECONFIG" --context "$context")
owner_filters=(--filter label=talos.owned=true --filter "label=talos.cluster.name=$cluster_name")
cleanup_needed=0
checking_recovery=0
original_etcd_peer_member=''
stage='checking Docker'

cleanup() {
  local status=$? remaining
  trap - EXIT
  if (( status != 0 )); then
    printf 'Recovery trial failed while %s for %s.\n' "$stage" "$cluster_name" >&2
    if (( checking_recovery )); then
      diagnose_replacement || true
    fi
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

# Inventory only the fields needed from the labeled control planes.
control_planes() {
  local ids format
  local -a containers
  ids=$(timeout --kill-after=2s 8s docker container ls --all --no-trunc --quiet "${owner_filters[@]}" \
    --filter label=talos.type=controlplane) || return
  if [[ -z "$ids" ]]; then
    printf '[]\n'
    return
  fi
  mapfile -t containers <<< "$ids"
  format=$(cat <<'DOCKER_FORMAT'
  {
    "id":{{json .Id}},"name":{{json .Config.Hostname}},
    "ip":{{with index .NetworkSettings.Networks "RECOVERY_NETWORK"}}{{json .IPAddress}}{{else}}null{{end}},
    "running":{{json .State.Running}},"started":{{json .State.StartedAt}},
    "ports":[{{range $port, $bindings := .NetworkSettings.Ports}}{{if eq $port "6443/tcp"}}
      {{range $i, $binding := $bindings}}{{if $i}},{{end}}{"HostPort":{{json $binding.HostPort}}}{{end}}
    {{end}}{{end}}],
    "volumes":[{{$separator := ""}}{{range .Mounts}}{{if eq .Type "volume"}}
      {{$separator}}{{json .Name}}{{$separator = ","}}
    {{end}}{{end}}]
  }
DOCKER_FORMAT
  )
  format=${format/RECOVERY_NETWORK/$cluster_name}
  timeout --kill-after=2s 8s docker container inspect --format "$format" "${containers[@]}" \
    | jq -cs 'sort_by(.id)'
}

node_state() {
  jq -c 'map({id, name, ip, running, started}) | sort_by(.id)'
}

replacement_candidates() {
  jq -ce --argjson survivors "$survivors" '
    ($survivors | map(.id)) as $ids
    | map(select(.id as $id | ($ids | index($id)) == null))
  '
}

# Talos prints a tabwriter table. Empty hostname or client URLs can shift the peer field.
etcd_peer_member() {
  local survivor=$1 peer_ip=$2
  [[ -s "$talosconfig" && -r "$talosconfig" ]] || return 1
  timeout --kill-after=2s 8s "$talosctl" --talosconfig "$talosconfig" \
    --nodes "$survivor" --endpoints "$survivor" etcd members 2>/dev/null \
    | awk -v peer="$peer_ip:2380" '
      NF == 0 { next }
      !header {
        header = 1
        $1 = $1
        if ($0 != "NODE ID HOSTNAME PEER URLS CLIENT URLS LEARNER") bad = 1
        next
      }
      {
        if (NF < 4 || $2 !~ /^[[:xdigit:]]+$/ || $2 ~ /^0+$/ || $NF !~ /^(true|false)$/) {
          bad = 1
          next
        }
        has_peer = matches = 0
        for (field = 3; field < NF; field++) {
          count = split($field, urls, ",")
          for (i = 1; i <= count; i++) {
            sub(/^https?:\/\//, "", urls[i])
            if (urls[i] ~ /^[[:alnum:].-]+:2380$/) has_peer = 1
            if (urls[i] == peer) matches = 1
          }
        }
        if (!has_peer) bad = 1
        rows++
        if (matches) {
          if (member != "") bad = 1
          member = tolower($2)
        }
      }
      END {
        if (bad || !rows) exit 1
        if (member != "") print "member:" member
        else print "absent"
      }
    ' 2>/dev/null
}

etcd_peer_state() {
  if [[ "$1" == absent ]]; then
    printf 'peer absent'
  elif [[ "$1" != member:* || -z "$original_etcd_peer_member" ]]; then
    printf 'unavailable'
  elif [[ "$1" == "$original_etcd_peer_member" ]]; then
    printf 'original peer member'
  else
    printf 'different peer member'
  fi
}

# Only a matching baseline proves which member previously owned the peer address.
report_etcd_membership() {
  local phase=$1 first second
  first=$(etcd_peer_member "${survivor_ips[0]}" "$target_ip") || first=unavailable
  second=$(etcd_peer_member "${survivor_ips[1]}" "$target_ip") || second=unavailable
  if [[ "$phase" == 'before removal' && "$first" == member:* && "$first" == "$second" ]]; then
    original_etcd_peer_member=$first
  fi
  printf 'Etcd membership %s. Survivor 1 %s. Survivor 2 %s.\n' \
    "$phase" "$(etcd_peer_state "$first")" "$(etcd_peer_state "$second")" >&2
}

# Read only the replacement's Talos API. Print categories instead of resources.
diagnose_replacement_talos() {
  local ip=$1 observed
  local static_pod=unavailable container_status=unavailable etcd_status=unavailable
  local -a probe=(timeout --kill-after=2s 8s "$talosctl" \
    --talosconfig "$talosconfig" --nodes "$ip" --endpoints "$ip")

  if [[ -s "$talosconfig" && -r "$talosconfig" ]]; then
    if observed=$("${probe[@]}" get StaticPods.kubernetes.talos.dev --namespace k8s -o json 2>/dev/null \
      | jq -ers 'if any(.[]; .metadata.id == "kube-apiserver") then "present" else "absent" end' 2>/dev/null); then
      static_pod=$observed
    fi
    if observed=$("${probe[@]}" get podstatus --namespace k8s -o json 2>/dev/null \
      | jq -ers '
        [ .[] | .spec | .. | objects
          | .containerStatuses[]? | select(.name == "kube-apiserver") ] as $containers
        | if any($containers[]; .state.running != null and .ready == true) then "running and ready"
          elif any($containers[]; .state.running != null) then "running, not ready"
          elif ($containers | length) > 0 then "not running"
          else "container not reported" end
      ' 2>/dev/null); then
      container_status=$observed
    fi
    if "${probe[@]}" etcd status >/dev/null 2>&1; then
      etcd_status=responding
    fi
  fi

  printf 'Replacement Talos diagnostics. Kube-apiserver StaticPod %s. Container %s. Etcd status %s.\n' \
    "$static_pod" "$container_status" "$etcd_status" >&2
}

# These probes report status only and run before the failed trial is cleaned up.
diagnose_replacement() {
  local candidates count name='' ip='' registration ready
  local container_state=unknown survivor_api=unavailable registered=unknown replacement_api='not checked'
  if candidates=$(control_planes 2>/dev/null | replacement_candidates 2>/dev/null); then
    count=$(jq -r 'length' <<< "$candidates")
    case "$count" in
      0) container_state=absent ;;
      1)
        container_state=stopped
        if jq -e '.[0].running == true' <<< "$candidates" >/dev/null; then
          container_state=running
        fi
        name=$(jq -r '.[0].name // empty' <<< "$candidates")
        ip=$(jq -r '.[0].ip // empty' <<< "$candidates")
        ;;
      *) container_state=ambiguous ;;
    esac
  fi
  if timeout --kill-after=2s 8s "${survivor_kube[@]}" --request-timeout=5s get --raw=/version >/dev/null 2>&1; then
    survivor_api=responding
    if [[ -n "$name" ]] && registration=$(timeout --kill-after=2s 8s "${survivor_kube[@]}" --request-timeout=5s \
      get --ignore-not-found -o name "node/$name" 2>/dev/null); then
      if [[ "$registration" == "node/$name" ]]; then
        registered=yes
      elif [[ -z "$registration" ]]; then
        registered=no
      fi
    fi
  fi
  if [[ "$container_state" == running && -n "$ip" ]]; then
    replacement_api='not ready'
    if ready=$(timeout --kill-after=2s 8s "${verification_kube[@]}" --server "https://$ip:6443" \
      --request-timeout=5s get --raw=/readyz 2>/dev/null) && [[ "$ready" == ok ]]; then
      replacement_api=ready
    fi
  fi
  printf 'Recovery diagnostics. Replacement container %s. Survivor API %s. Replacement node registered %s. Replacement API %s.\n' \
    "$container_state" "$survivor_api" "$registered" "$replacement_api" >&2
  if [[ "$container_state" == running && -n "$ip" ]]; then
    diagnose_replacement_talos "$ip"
  fi
  report_etcd_membership 'after replacement failure'
}

existing=$(docker container ls --all --quiet "${owner_filters[@]}")
[[ -z "$existing" ]] || fail "The generated cluster name already has Docker containers: $cluster_name"

stage='creating a three-control-plane Talos Docker cluster'
"$ksail" project init --distribution Talos --provider Docker --name "$cluster_name" \
  --context "$context" --kubeconfig "$KUBECONFIG" --control-planes 3 --workers 0 \
  --csi Disabled --load-balancer Disabled --metrics-server Disabled --no-devcontainer
KSAIL_TRIAL_TALOSCONFIG_PATH="$talosconfig" \
  yq -i '.spec.cluster.talos.config = strenv(KSAIL_TRIAL_TALOSCONFIG_PATH)' "$config"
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
target_ip=$(jq -r '.ip' <<< "$target")
survivors=$(jq -c --arg id "$target_id" 'map(select(.id != $id))' <<< "$initial")
expected_survivors=$(node_state <<< "$survivors")
survivor_addresses=$(jq -r '.[].ip' <<< "$survivors")
mapfile -t survivor_ips <<< "$survivor_addresses"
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
verification_kube=(kubectl --kubeconfig "$workspace/verification.kubeconfig" --context "$context" --tls-server-name 127.0.0.1)
survivor_kube=("${verification_kube[@]}" --server "https://${survivor_ips[0]}:6443")

stage='removing only the API-publishing control plane and its volumes'
report_etcd_membership 'before removal'
printf 'Removing %s, which publishes Kubernetes API port %s.\n' "$target_name" "$host_port"
docker container stop "$target_id"
docker container rm --volumes "$target_id"
report_etcd_membership 'after removal'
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
printf 'Recovery dry run confirmed the in-place control-plane increase from 2 to 3.\n'

stage='applying the pinned recovery update'
checking_recovery=1
"${update[@]}" --yes

stage='verifying the replacement control plane'
restored=$(control_planes)
jq -e 'length == 3 and all(.[]; .running == true)' <<< "$restored" >/dev/null \
  || fail "Expected three running control planes"
replacement=$(replacement_candidates <<< "$restored" | jq -cer '
  if length == 1 then .[0] else error("Expected one replacement and two original survivors") end
')
replacement_name=$(jq -er '.name' <<< "$replacement")
replacement_ip=$(jq -er '.ip | select(length > 0)' <<< "$replacement")
"${survivor_kube[@]}" wait --for=create --timeout=120s "node/$replacement_name"
"${survivor_kube[@]}" wait --for=condition=Ready --timeout=180s "node/$replacement_name" "${survivor_nodes[@]}"
replacement_kube=("${verification_kube[@]}" --server "https://$replacement_ip:6443" --request-timeout=5s)
ready=
for _ in {1..12}; do
  if ready=$("${replacement_kube[@]}" get --raw=/readyz 2>/dev/null) && [[ "$ready" == ok ]]; then
    break
  fi
  sleep 5
done
[[ "$ready" == ok ]] || fail "The replacement Kubernetes API did not become ready"
checking_recovery=0

stage='checking the pinned dry run after recovery'
"${update[@]}" --dry-run --output json | tee "$workspace/converged-plan.json"
jq -es '
  length == 1 and (.[0] | .totalChanges == 0 and (.unknownBaseline | length) == 0 and (.notices | length) == 0)
' \
  "$workspace/converged-plan.json" >/dev/null \
  || fail "Expected no changes or unreadable components after recovery"
printf 'Recovered %s as %s and confirmed the pinned dry run reports no changes.\n' "$target_name" "$replacement_name"
