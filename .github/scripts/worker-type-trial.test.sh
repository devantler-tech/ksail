#!/usr/bin/env bash
# Runs worker-type-trial.sh against stand-ins for Hetzner, KSail, Kubernetes and Helm.
# WORLD says what goes wrong in the run.
set -euo pipefail

script_dir=$(CDPATH='' cd -- "$(dirname -- "$0")" && pwd -P)
root=$(mktemp -d)
trap 'rm -rf "$root"' EXIT
mkdir "$root/bin"

# State: servers (the workers), ready (how many Ready nodes to show), copies, writer (0 or 1).
cat >"$root/bin/curl" <<'STUB'
#!/usr/bin/env bash
jq -c '{servers: map({id, name, server_type: {name: .type}})}' servers
STUB

cat >"$root/bin/ksail" <<'STUB'
#!/usr/bin/env bash
set -euo pipefail
holds='server left running: it holds volume copies that do not exist in full on other ready servers; have Longhorn evict the copies from it first'
change() { jq -c "$1" servers >new && mv new servers; }
case "$1 $2" in
"project init") mkdir -p talos/cluster; echo '{}' >ksail.yaml ;;
"cluster create") echo '[{"id":11,"name":"w-1","type":"cpx32"},{"id":12,"name":"w-2","type":"cpx32"}]' >servers; echo w-2 >copies ;;
"cluster update")
	if [[ " $* " == *" --dry-run "* ]]; then
		type='{"field":"provider.hetzner.workerServerType","oldValue":"cpx32","newValue":"cpx42"}'
		if [[ ! -e typed || ( -e finished && "$WORLD" != never-settles ) ]]; then echo '{"totalChanges":0}'
		elif [[ "$WORLD" == other-change ]]; then echo "{\"totalChanges\":2,\"rollingRecreate\":[$type],\"rebootRequired\":[{\"field\":\"x\"}]}"
		elif [[ "$WORLD" == too-few && -e started ]]; then echo '{"totalChanges":1,"inPlaceChanges":[{"field":"cluster.workers","oldValue":"1","newValue":"2"}]}'
		elif [[ -e started ]]; then echo "{\"totalChanges\":2,\"rollingRecreate\":[$type],\"inPlaceChanges\":[{\"field\":\"cluster.workers\",\"oldValue\":\"3\",\"newValue\":\"2\"}]}"
		else echo "{\"totalChanges\":1,\"rollingRecreate\":[$type]}"; fi
		exit
	fi
	if [[ "$WORLD" == removes-first ]]; then echo 1 >fewer; fi
	sleep 0.3
	if [[ ! -e started ]]; then
		touch started
		change 'map(select(.id != 11)) + [{id: 13, name: "w-3", type: "cpx42"}, {id: 14, name: "w-4", type: "cpx42"}]'
		[[ "$WORLD" != stops-too-early ]] || change '[{id: 11, name: "w-1", type: "cpx32"}] + map(select(.id != 14))'
		[[ "$WORLD" != reuses-name ]] || change 'map(if .id == 14 then .name = "w-1" else . end)'
		if [[ "$WORLD" == ignores-storage ]]; then change 'map(select(.id != 12))'; exit 0; fi
		echo "$holds"; exit 1
	fi
	if [[ "$(cat copies)" == w-2 && ! ( "$WORLD" == ignores-detached && "$(cat writer)" == 0 ) ]]; then
		[[ "$WORLD" != closes-server ]] || touch closed
		[[ "$WORLD" != removes-new ]] || change 'map(select(.id != 14))'
		if [[ "$WORLD" == other-error ]]; then echo 'no route to host'; else echo "$holds"; fi
		exit 1
	fi
	change 'map(select(.id != 12))'
	[[ "$WORLD" != replaces-again ]] || change 'map(select(.id != 13)) + [{id: 15, name: "w-5", type: "cpx42"}]'
	touch finished
	;;
*) exit 64 ;;
esac
STUB

cat >"$root/bin/kubectl" <<'STUB'
#!/usr/bin/env bash
set -euo pipefail
case "$*" in
"version -o json") echo '{"serverVersion":{"gitVersion":"v1.36.4"}}' ;;
"create namespace "* | "label namespace "* | "rollout status "*) ;;
"apply -n trial -f -")
	cat >/dev/null
	echo 1 >writer
	[[ "$WORLD" != copy-elsewhere ]] || echo w-1 >copies
	;;
"get nodes -l !node-role.kubernetes.io/control-plane "*)
	[[ -s servers ]] || exit 1
	keep=99
	if [[ -e fewer ]]; then keep=1; rm fewer; fi
	jq -c --argjson keep "$keep" '{items: map({metadata: {name}, status: {conditions: [{type: "Ready", status: "True"}]}})[:$keep]}' servers ;;
"get nodes.longhorn.io "*) jq -c '{items: map({metadata: {name}, status: {conditions: [{type: "Ready", status: "True"}],
	diskStatus: {disk: {conditions: [{type: "Schedulable", status: "True"}]}}}})}' servers ;;
"get node w-2 "*) [[ ! -e closed ]] || printf true ;;
"get pvc data "*) printf pvc-1 ;;
"get volumes.longhorn.io pvc-1 "*) if [[ "$(cat writer)" == 1 ]]; then printf attached; else printf detached; fi ;;
"get replicas.longhorn.io "*) jq -nc --rawfile node copies '{items: [{spec: {volumeName: "pvc-1", nodeID: ($node | rtrimstr("\n"))}}]}' ;;
"patch nodes.longhorn.io w-2 "*evictionRequested*) echo w-3 >copies ;;
"patch nodes.longhorn.io "*) ;;
"scale deployment/writer "*) last="${!#}"; echo "${last##*=}" >writer ;;
"exec "*"dd if="*) ;;
"exec "*sha256sum*) if [[ "$WORLD" == data-changed && -e finished ]]; then echo "bbb  /data/file"; else echo "aaa  /data/file"; fi ;;
*) echo "unexpected: kubectl $*" >&2; exit 1 ;;
esac
STUB
printf '#!/usr/bin/env bash\n' >"$root/bin/helm"
# shellcheck disable=SC2016 # the stand-in expands TYPE
printf '#!/usr/bin/env bash\n[[ "${TYPE:-}" != cpx42 ]] || touch typed\n' >"$root/bin/yq"
chmod +x "$root/bin/"*

trial() {
	mkdir "$root/$1"
	(cd "$root/$1" && WORLD="$1" PATH="$root/bin:$PATH" LOG_DIR="$PWD" HCLOUD_TOKEN=test-token CLUSTER_NAME=st \
		SETTLE_TRIES=2 SETTLE_PAUSE=0 SAMPLE_PAUSE=0.05 bash "$script_dir/worker-type-trial.sh" >output 2>&1)
}

refused() {
	if trial "$1"; then
		cat "$root/$1/output" >&2
		echo "FAIL: $1 passed" >&2
		exit 1
	fi
	grep -Fq "ERROR: $2" "$root/$1/output" || {
		cat "$root/$1/output" >&2
		echo "FAIL: $1 did not stop with: $2" >&2
		exit 1
	}
}

trial works || {
	cat "$root/works/output" >&2
	echo 'FAIL: a correct replacement was refused' >&2
	exit 1
}
grep -Fq 'never fewer than 2.' "$root/works/output"

refused copy-elsewhere "the volume's copies are on 'w-1'"
refused other-change 'the plan has another change than the server type'
refused ignores-storage 'the update went past the only copy of the volume'
refused stops-too-early 'expected server 12 and two of the new type'
refused reuses-name 'a new worker took the name w-1'
refused too-few 'the plan has another change than the server type'
refused other-error 'the update stopped for another reason than the storage'
refused removes-new 'the servers changed from'
refused closes-server 'w-2 still refuses workloads'
refused ignores-detached 'the update did not stop'
refused replaces-again 'expected only 12 to leave'
refused data-changed 'the data on the volume changed'
refused never-settles 'another update still finds changes'
refused removes-first 'only 1 worker(s) were Ready during an update'
echo 'PASS: the worker type trial accepts a correct replacement and refuses each wrong one'
