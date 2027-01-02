#!/usr/bin/env bash
# Runs server-replacement-trial.sh against stand-ins for Hetzner, KSail, Kubernetes and Helm.
# WORLD says what goes wrong in the run.
set -euo pipefail

script_dir=$(CDPATH='' cd -- "$(dirname -- "$0")" && pwd -P)
root=$(mktemp -d)
trap 'rm -rf "$root"' EXIT
mkdir "$root/bin"

# State: servers (the pool), mark, copies (the node that holds the volume), writer (0 or 1).
cat >"$root/bin/curl" <<'STUB'
#!/usr/bin/env bash
set -euo pipefail
for arg in "$@"; do [[ "$arg" != https://* ]] || url="${arg##*/v1/}"; done
case "$url" in
networks) echo '{"networks":[{"id":51}]}' ;;
servers) jq -c '{servers: (map(. + {private_net: [{network: 51}]}) + [{id: 99, name: "trial-0", private_net: [{network: 52}]}])}' servers ;;
*) exit 22 ;;
esac
STUB

cat >"$root/bin/ksail" <<'STUB'
#!/usr/bin/env bash
set -euo pipefail
echo "ksail $*" >>calls
names() { jq -r 'map(.name) | sort | join(", ")' servers; }
replace() { # the server with ID $1 by one with ID $2
	jq -c --argjson old "$1" --argjson new "$2" 'map(select(.id != $old)) + [{id: $new, name: "trial-\($new)"}]' servers >new
	mv new servers
}
needed() { [[ "$(cat copies)" == trial-12 && "$WORLD" != "$1" ]]; }
holds='server left running: it holds volume copies that do not exist in full on other ready servers; have Longhorn evict the copies from it first'
case "$1 $2" in
"project init") mkdir -p talos/cluster talos/workers; echo '{}' >ksail.yaml ;;
"cluster create") echo '[]' >servers; : >mark ;;
"cluster update")
	encrypted='' marked=$(cat mark)
	[[ ! -e talos/workers/encrypt-ephemeral.yaml ]] || encrypted=1
	if [[ " $* " == *" --dry-run "* ]]; then
		if [[ -n "$encrypted" && ! -e finished ]]; then
			listed=$(names)
			[[ "$WORLD" != plan-misses-one || -z "$marked" ]] || listed=trial-12
			template='[{"field":"autoscalerWorkerTemplate"}]'
			[[ -z "$marked" && "$WORLD" != template-missing ]] || template='[]'
			[[ "$WORLD" != changes-more ]] || template='[{"field":"autoscalerWorkerTemplate"},{"field":"talos.machineConfig"}]'
			reboot='[]'
			[[ -z "$marked" || "$WORLD" == unfinished-missing ]] || reboot='[{"field":"distribution.image"}]'
			[[ -z "$marked" || "$WORLD" != reboots-more ]] || reboot='[{"field":"distribution.image"},{"field":"distribution.version"}]'
			jq -nc --arg servers "$listed" --argjson template "$template" --argjson reboot "$reboot" '{totalChanges: (1 + ($template | length) + ($reboot | length)),
				inPlaceChanges: $template, rebootRequired: $reboot, rollingRecreate: [{field: "autoscaler.servers", oldValue: $servers}]}'
		elif [[ -e finished && "$WORLD" == never-settles ]]; then
			echo '{"totalChanges":1,"rollingRecreate":[]}'
		else
			echo '{"totalChanges":0,"rollingRecreate":[]}'
		fi
		exit
	fi
	if [[ " $* " != *" --yes "* && "$WORLD" != never-asks ]]; then
		[[ ! -t 0 && ! -c /dev/stdin ]] || exit 65
		echo 'no terminal is attached to confirm, so pass --yes to proceed'
		[[ "$WORLD" != deletes-anyway ]] || replace 12 14
		exit 1
	fi
	if [[ -z "$marked" ]]; then
		[[ "$WORLD" == mark-missing ]] || echo 11,12 >mark
		[[ "$WORLD" != mark-everything ]] || echo all >mark
		[[ "$WORLD" == stops-too-early ]] || replace 11 13
		needed ignores-storage || { replace 12 14; exit 0; }
		echo "$holds" >&2
		exit 1
	fi
	if needed ignores-detached || [[ "$(cat writer)" == 1 && "$(cat copies)" == trial-12 ]]; then
		[[ "$WORLD" != closes-server ]] || touch closed
		echo "$holds" >&2
		exit 1
	fi
	echo '    Waiting for storage: volumes miss a copy'
	replace 12 14
	[[ "$WORLD" != replaces-renewed ]] || replace 13 15
	[[ "$WORLD" == mark-stays ]] || : >mark
	touch finished
	;;
*) exit 64 ;;
esac
STUB

cat >"$root/bin/kubectl" <<'STUB'
#!/usr/bin/env bash
set -euo pipefail
echo "kubectl $*" >>calls
case "$*" in
"version -o json") echo '{"serverVersion":{"gitVersion":"v1.36.4"}}' ;;
"create namespace "* | "label namespace "* | "rollout status "*) ;;
"apply -n trial -f -")
	if grep -q pool-load; then echo '[{"id":11,"name":"trial-11"},{"id":12,"name":"trial-12"}]' >servers; else
		echo 1 >writer
		[[ "$WORLD" == copy-elsewhere ]] && echo cp-1 >copies || echo trial-12 >copies
	fi
	;;
"get nodes -l trial=pool "*) jq -c '{items: map({metadata: {name}, status: {conditions: [{type: "Ready", status: "True"}]}})}' servers ;;
"get nodes -l node-role.kubernetes.io/control-plane "*) printf cp-1 ;;
"get nodes.longhorn.io "*) jq -nc '{items: [range(3) | {status: {conditions: [{type: "Ready", status: "True"}],
	diskStatus: {disk: {conditions: [{type: "Schedulable", status: "True"}]}}}}]}' ;;
"get node trial-12 "*) [[ "$WORLD" != node-unreadable ]] || exit 1; [[ ! -e closed ]] || printf true ;;
"get pvc data "*) printf pvc-1 ;;
"get volumes.longhorn.io pvc-1 "*) [[ "$(cat writer)" == 1 ]] && printf attached || printf detached ;;
"get replicas.longhorn.io "*) jq -nc --rawfile node copies '{items: [{spec: {volumeName: "pvc-1", nodeID: ($node | rtrimstr("\n"))}}]}' ;;
"get secret "*) jq -nc --rawfile mark mark '{metadata: {annotations: ($mark | rtrimstr("\n") | if . == "" then {} else {"ksail.io/autoscaler-recycle-pending": .} end)}}' ;;
"patch nodes.longhorn.io trial-12 "*evictionRequested*) echo cp-1 >copies ;;
"patch nodes.longhorn.io "*) ;;
"scale deployment/writer "*) echo "${*##*=}" >writer ;;
"exec "*"dd if="*) ;;
"exec "*sha256sum*) [[ "$WORLD" == data-changed && -e finished ]] && echo "bbb  /data/file" || echo "aaa  /data/file" ;;
*) echo "unexpected: kubectl $*" >&2; exit 1 ;;
esac
STUB
printf '#!/usr/bin/env bash\necho "helm $*" >>calls\n' >"$root/bin/helm"
printf '#!/usr/bin/env bash\necho "yq $*" >>calls\n' >"$root/bin/yq"
chmod +x "$root/bin/"*

trial() {
	mkdir "$root/$1"
	(cd "$root/$1" && WORLD="$1" PATH="$root/bin:$PATH" LOG_DIR="$PWD" HCLOUD_TOKEN=test-token CLUSTER_NAME=st \
		SETTLE_TRIES=2 SETTLE_PAUSE=0 bash "$script_dir/server-replacement-trial.sh" >output 2>&1)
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
grep -Fxq 'The last update waited for the copy to move: yes' "$root/works/output"

refused copy-elsewhere "the volume's copies are on 'cp-1'"
refused ignores-storage 'the update went past the only copy of the volume'
refused stops-too-early 'expected server 12 to stay and 11 to be replaced'
refused mark-missing 'the saved list does not contain server 12'
refused mark-everything 'the saved list does not contain server 12'
refused plan-misses-one 'the plan does not name exactly the servers'
refused template-missing 'the plan does not name exactly the servers'
refused changes-more 'the plan does not name exactly the servers'
grep -Fq '"talos.machineConfig"' "$root/changes-more/output"
refused unfinished-missing 'the plan does not name exactly the servers'
refused reboots-more 'the plan does not name exactly the servers'
refused never-asks 'the update stopped for another reason than: no terminal'
refused deletes-anyway 'the servers changed from'
refused closes-server 'trial-12 still refuses workloads'
refused node-unreadable 'trial-12 could not be read'
refused ignores-detached 'the update did not stop'
refused replaces-renewed 'expected server 13 to stay and 12 to be replaced'
refused mark-stays 'the saved list is still there'
refused data-changed 'the data on the volume changed'
refused never-settles 'another update still finds changes'
echo 'PASS: the server replacement trial accepts a correct replacement and refuses each wrong one'
