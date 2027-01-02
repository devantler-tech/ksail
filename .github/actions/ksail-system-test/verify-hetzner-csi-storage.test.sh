#!/usr/bin/env bash
set -euo pipefail

script_dir=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)
cleanup=${CSI_CLEANUP_SCRIPT:-$script_dir/verify-hetzner-csi-storage.sh}
scratch=$(mktemp -d)
trap 'rm -r -- "$scratch"' EXIT
mkdir "$scratch/bin"

cat >"$scratch/bin/hcloud" <<'FAKE'
#!/usr/bin/env bash
set -euo pipefail
if [[ "$1 $2" == 'volume delete' && "$3" == 42 ]]; then
	echo "$3" >>"$CASE_DIR/deletes"
	touch "$CASE_DIR/deleted"
	exit
fi
[[ "$*" == 'volume list -o json -l managed-by=csi-driver,pvc-namespace='* ]]
namespace=${6#managed-by=csi-driver,pvc-namespace=}
echo "$namespace" >>"$CASE_DIR/namespaces"

if [[ "$CASE_NAME" == list-error && "$namespace" == ksail-nested-vanilla-123 ]]; then
	exit 1
fi
if [[ "$namespace" != vcluster-nested-vcluster-123 || -e "$CASE_DIR/deleted" ]]; then
	echo '[]'
	exit
fi

server=null
case "$CASE_NAME" in
late-detach)
	if [[ ! -e "$CASE_DIR/listed" ]]; then
		server=7
		touch "$CASE_DIR/listed"
	fi
	;;
still-attached) server=7 ;;
foreign-namespace) namespace=vcluster-nested-vcluster-456 ;;
esac
name=pvc-12345678-1234-1234-1234-123456789abc
jq -nc --arg ns "$namespace" --arg name "$name" --argjson server "$server" '
  [{id: 42, name: $name, server: $server, labels: {
    "managed-by": "csi-driver", "pvc-namespace": $ns, "pvc-name": "workload", "pv-name": $name
  }}]
'
FAKE

printf '#!/usr/bin/env bash\nexit 0\n' >"$scratch/bin/sleep"
chmod +x "$scratch/bin/hcloud" "$scratch/bin/sleep"

run_case() {
	local name="$1" expected_status="$2" expected_deletions="$3"
	local state="$scratch/$name" status=0
	mkdir "$state"
	touch "$state/deletes" "$state/namespaces"
	PATH="$scratch/bin:$PATH" CASE_NAME="$name" CASE_DIR="$state" HCLOUD_TOKEN=test GITHUB_RUN_ID=123 \
		bash "$cleanup" cleanup-nested >"$state/output" 2>&1 || status=$?
	if [[ "$status" != "$expected_status" || "$(<"$state/deletes")" != "$expected_deletions" ]]; then
		echo "Unexpected cleanup status or deletions for $name" >&2
		cat "$state/output" >&2
		return 1
	fi
	# Independent namespaces must still be checked after a list or delete failure.
	diff -u <(printf '%s\n' k3k-nested-k3s-123 ksail-nested-talos-123 \
		ksail-nested-vanilla-123 vcluster-nested-vcluster-123) <(sort -u "$state/namespaces")
}

run_case late-detach 0 42
run_case list-error 1 42
run_case foreign-namespace 1 ''
run_case still-attached 1 ''

echo 'Verified run-scoped nested CSI reclamation with a local Hetzner fixture.'
