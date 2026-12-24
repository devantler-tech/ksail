#!/usr/bin/env bash
# Tests verify-calico-chart.sh against a stand-in for helm. Nothing is downloaded.
set -euo pipefail

script="$(cd "$(dirname "$0")" && pwd)/verify-calico-chart.sh"
work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT
mkdir "$work/bin"

# The stand-in fails the first $ADD_FAILURES index downloads and the first $SHOW_FAILURES downloads
# of $FAILING_CHART (the operator chart by default), and serves $INDEX.
cat >"$work/bin/helm" <<'HELM'
#!/usr/bin/env bash
count() {
  local calls
  calls="$(($(cat "$CALLS/$1" 2>/dev/null || echo 0) + 1))"
  echo "$calls" >"$CALLS/$1"
  echo "$calls"
}
case "$1 $2" in
"repo add")
  [ "$(count add)" -gt "${ADD_FAILURES:-0}" ] || { echo "Error: index unreachable" >&2; exit 1; }
  ;;
"search repo") echo "$INDEX" ;;
"show chart")
  [ "$3" = "${FAILING_CHART:-projectcalico/tigera-operator}" ] || exit 0
  [ "$(count show)" -gt "${SHOW_FAILURES:-0}" ] || { echo "Error: 503 from the chart server" >&2; exit 1; }
  ;;
*) echo "unexpected helm call: $*" >&2; exit 2 ;;
esac
HELM
chmod +x "$work/bin/helm"

echo "FROM docker.io/calico/node:v3.33.1@sha256:abc" >"$work/Dockerfile"
both='[{"name":"projectcalico/tigera-operator","version":"v3.33.1"},{"name":"projectcalico/projectcalico.org.v3","version":"v3.33.1"}]'
# The operator chart exists only at a version that merely starts with the pinned one.
missing='[{"name":"projectcalico/tigera-operator","version":"v3.33.10"},{"name":"projectcalico/projectcalico.org.v3","version":"v3.33.1"}]'

# check <name> <exit code> <text that must appear> <text that must not appear> [VAR=value...]
check() {
	local name="$1" want="$2" present="$3" absent="$4" got=0
	shift 4
	rm -rf "$work/calls"
	mkdir "$work/calls"
	env PATH="$work/bin:$PATH" CALLS="$work/calls" CALICO_DOCKERFILE="$work/Dockerfile" \
		CALICO_RETRY_DELAY_SECONDS=0 INDEX="$both" "$@" bash "$script" >"$work/out" 2>&1 || got=$?
	if [ "$got" -ne "$want" ] || ! grep -qF -- "$present" "$work/out" || grep -qF -- "$absent" "$work/out"; then
		echo "FAIL: $name (exit $got, want $want)"
		cat "$work/out"
		exit 1
	fi
	echo "ok: $name"
}

wrong_pin="has no published v3.33.1 chart"
outage="Could not download"

check "published charts pass" 0 "tigera-operator v3.33.1 is published" "::error"
check "a failed chart download is tried again" 0 "tigera-operator v3.33.1 is published" "::error" SHOW_FAILURES=2
check "a failed index download is tried again" 0 "tigera-operator v3.33.1 is published" "::error" ADD_FAILURES=2
check "a chart missing from the index is a wrong pin" 1 "$wrong_pin" "$outage" INDEX="$missing"
check "an unavailable chart is an outage" 1 "$outage" "$wrong_pin" SHOW_FAILURES=3
check "the CRD chart is checked too" 1 "Could not download projectcalico/projectcalico.org.v3" "$wrong_pin" \
	FAILING_CHART=projectcalico/projectcalico.org.v3 SHOW_FAILURES=3
check "an outage shows Helm's error" 1 "Error: 503 from the chart server" "$wrong_pin" SHOW_FAILURES=3
check "an error is shown even when a later attempt works" 0 "Error: 503 from the chart server" "::error" SHOW_FAILURES=1
check "an unavailable index is an outage" 1 "Error: index unreachable" "$wrong_pin" ADD_FAILURES=3

printf '%s\n' "# Not the image: docker.io/calico/node:v1.0.0" "FROM docker.io/calico/node:v3.33.1@sha256:abc" >"$work/Dockerfile"
check "only the FROM line sets the version" 0 "tigera-operator v3.33.1 is published" "v1.0.0"

echo "FROM docker.io/calico/node" >"$work/Dockerfile"
check "an image without a tag fails" 1 "Could not derive the calico/node tag" "$outage"
