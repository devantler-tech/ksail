#!/usr/bin/env bash
# Runs replace-lost-control-plane.sh against stand-ins for Hetzner, KSail, Kubernetes and Talos.
# WORLD says what goes wrong in the run.
set -euo pipefail

action_dir=$(CDPATH='' cd -- "$(dirname -- "$0")" && pwd -P)
root=$(mktemp -d)
trap 'rm -rf "$root"' EXIT
mkdir "$root/bin"

cat >"$root/bin/curl" <<'STUB'
#!/usr/bin/env bash
set -euo pipefail
method='' url=''
while (($#)); do
	case "$1" in
	--request) method="$2"; shift ;;
	-H | --data-urlencode | --retry) shift ;;
	https://*) url="${1#https://api.hetzner.cloud/v1/}" ;;
	esac
	shift
done
echo "$method $url" >>calls
case "$method $url" in
"GET servers") jq -c '{servers: .}' servers ;;
"GET floating_ips") jq -c '{floating_ips: [{ip: "192.0.2.9", server: .}]}' address ;;
"GET servers/"*) jq -c --argjson id "${url##*/}" '{server: (.[] | select(.id == $id))}' servers ;;
"POST servers/"*/actions/poweroff)
	id="${url#servers/}" id="${id%%/*}"
	jq -c --argjson id "$id" 'map(if .id == $id then .status = "off" else . end)' servers >new && mv new servers
	[[ "$WORLD" == address-stays ]] || jq --argjson id "$id" '[.[] | select(.id != $id)][0].id' servers >address
	;;
"DELETE servers/"*)
	jq -c --argjson id "${url##*/}" 'map(select(.id != $id))' servers >new && mv new servers
	touch lost
	;;
*) echo "unexpected request: $method $url" >&2; exit 22 ;;
esac
STUB

cat >"$root/bin/ksail" <<'STUB'
#!/usr/bin/env bash
set -euo pipefail
echo "ksail $*" >>calls
[[ "$1 $2" == "cluster update" && " $* " == *" --provider Hetzner "* ]] || exit 64
if [[ " $* " == *" --dry-run "* ]]; then
	extra=''
	[[ "$WORLD" != extra-change ]] || extra=',{"field":"provider.hetzner.workerServerType","oldValue":"a","newValue":"b"}'
	printf '{"totalChanges":%d,"inPlaceChanges":[{"field":"cluster.controlPlanes","oldValue":"2","newValue":"3"}%s]}\n' \
		"$([[ -z "$extra" ]] && echo 1 || echo 2)" "$extra"
	exit
fi
if [[ "$(jq length servers)" == 2 ]]; then
	jq -c '. + [{id: 14, name: "st-control-plane-1", status: "running", public_net: {ipv4: {ip: "192.0.2.14"}}}]' servers >new
	mv new servers
	echo "applied 1 changes successfully"
elif [[ -e lost && "$WORLD" == never-settles ]]; then
	echo "applied 1 changes successfully"
else
	echo "ℹ No changes detected"
fi
STUB

cat >"$root/bin/kubectl" <<'STUB'
#!/usr/bin/env bash
set -euo pipefail
case "$1 $2" in
"get --raw=/readyz")
	# After the replacement the API answers once, is away once, and then stays.
	if [[ -e lost && "$(jq length servers)" == 3 && "$WORLD" == api-gap ]]; then
		echo asked >>readyz
		[[ "$(grep -c . readyz)" != 2 ]] || exit 1
	fi
	echo ok
	;;
"get nodes")
	jq -c --arg world "$WORLD" '{items: [.[] | {
		metadata: {name}, spec: {providerID: "hcloud://\(if .id == 14 and $world == "old-server-id" then 11 else .id end)"},
		status: {conditions: [{type: "Ready", status: (if .status == "off" then "Unknown" else "True" end)}]}}]}' servers
	;;
"create configmap")
	[[ ! -e marker ]] || { echo "already exists" >&2; exit 1; }
	echo before-the-loss >marker
	# Stored, but the answer is lost.
	[[ "$WORLD" != api-gap ]] || exit 1
	;;
"get configmap") [[ -e lost && "$WORLD" == data-gone ]] || cat marker ;;
"delete configmap") rm marker ;;
*) echo "unexpected: kubectl $*" >&2; exit 1 ;;
esac
STUB

cat >"$root/bin/talosctl" <<'STUB'
#!/usr/bin/env bash
set -euo pipefail
[[ "$1 $3 $5" == "--talosconfig -e -n" && "$4" == "$6" ]] || exit 64
ip="$6" new='{"id":14}'
case "$7 $8" in
"etcd members")
	echo "NODE ID HOSTNAME PEER-URLS CLIENT-URLS LEARNER"
	jq -r --arg ip "$ip" --arg world "$WORLD" --argjson new "$new" '.[]
		| select(.id != $new.id or $world != "two-members")
		| "\($ip) member\(.id) \(.name) peer client \(.id == $new.id and $world == "still-learning")"' servers
	;;
"etcd status")
	echo "NODE MEMBER DB-SIZE IN-USE LEADER RAFT-INDEX"
	leader=member12
	[[ "$ip $WORLD" != "192.0.2.14 two-leaders" ]] || leader=member14
	echo "$ip member${ip##*.} 20 kB 16 kB (80.00%) $leader 22"
	;;
*) exit 64 ;;
esac
STUB

printf '#!/usr/bin/env bash\ngrep -q floatingIPEnabled <<<"$*"\n' >"$root/bin/yq"
chmod +x "$root/bin/"*

# trial WORLD runs the script, and leaves its output and the calls it made in $root/WORLD.
trial() {
	local dir="$root/$1"
	mkdir "$dir"
	jq -nc '[11, 12, 13 | {id: ., name: "st-control-plane-\(. - 10)", status: "running",
		public_net: {ipv4: {ip: "192.0.2.\(.)"}}}]' >"$dir/servers"
	echo 11 >"$dir/address"
	(cd "$dir" && WORLD="$1" PATH="$root/bin:$PATH" HOME="$dir" LOG_DIR="$dir" HCLOUD_TOKEN=test-token \
		CLUSTER_NAME=st UPDATE_ARGS='--distribution Talos --provider Hetzner --name st' SETTLE_TRIES=2 SETTLE_PAUSE=0 STEADY_CHECKS=3 STEADY_PAUSE=0 \
		bash "$action_dir/replace-lost-control-plane.sh" >output 2>&1)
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
	echo 'FAIL: a replacement that works was refused' >&2
	exit 1
}
grep -Fxq 'DELETE servers/11' "$root/works/calls"
[[ "$(grep -c '^DELETE' "$root/works/calls")" == 1 ]]

trial api-gap || {
	cat "$root/api-gap/output" >&2
	echo "FAIL: a short API gap failed the trial" >&2
	exit 1
}
[[ "$(grep -c . "$root/api-gap/readyz")" == 5 ]] || {
	echo "FAIL: the check did not start over after the gap" >&2
	exit 1
}

refused address-stays 'not reached in time: the floating address moved to another server'
if grep -q '^DELETE' "$root/address-stays/calls"; then
	echo 'FAIL: a server was deleted although the address had not moved' >&2
	exit 1
fi
refused extra-change 'the plan is not exactly cluster.controlPlanes'
# The update after the plan must not have run: only the one that set up the address did.
[[ "$(grep -c 'update --force' "$root/extra-change/calls")" == 1 ]]
refused two-members 'not reached in time: etcd has three voters and one leader'
refused still-learning 'not reached in time: etcd has three voters and one leader'
refused two-leaders 'not reached in time: etcd has three voters and one leader'
refused old-server-id 'not reached in time: each Node names its own server'
refused data-gone 'not reached in time: data from before the loss is still there'
refused never-settles 'the update after the replacement still found changes'
echo 'PASS: the lost control plane trial accepts a full replacement and refuses each partial one'
