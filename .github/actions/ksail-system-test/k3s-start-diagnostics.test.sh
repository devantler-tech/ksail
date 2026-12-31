#!/usr/bin/env bash
# Run the composite action's actual start step with no Docker daemon or Kubernetes API.
set -euo pipefail

action_dir=$(CDPATH='' cd -- "$(dirname -- "$0")" && pwd -P)
fixture=$(mktemp -d)
trap 'rm -rf "$fixture"' EXIT
mkdir -p "$fixture/bin"
yq -er '.runs.steps[] | select(.name == "🧪 ksail cluster start") | .run' "$action_dir/action.yaml" >"$fixture/start.sh"
bash -n "$fixture/start.sh"

cat >"$fixture/bin/ksail" <<'SH'
#!/usr/bin/env bash
set -euo pipefail
[[ "$*" == "cluster start${START_FLAGS}" ]]
echo start >>"$EVENTS"
if [[ "$SCENARIO" == fail ]]; then exit 1; fi
[[ "$SCENARIO" == healthy || $(grep -c '^start$' "$EVENTS") -eq 2 ]]
SH

cat >"$fixture/bin/docker" <<'SH'
#!/usr/bin/env bash
set -euo pipefail
id=0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef
echo "$1" >>"$EVENTS"
case "$1" in
ps)
	[[ $# -eq 9 && "$2 $3 $4 $5 $6 $7 $8" == "--all --no-trunc --filter label=k3d.cluster=$SERVER_CLUSTER --filter label=k3d.role=server --format" ]]
	[[ "$9" == '{{.ID}} {{.Names}}' ]]
	printf '%s k3d-%s-server-0\n' "$id" "$SERVER_CLUSTER"
	if [[ "$SCENARIO" == ambiguous ]]; then
		printf '%s k3d-%s-server-1\n' "${id%?}0" "$SERVER_CLUSTER"
	fi
	;;
inspect)
	[[ $# -eq 6 && "$2 $3 $4" == '--type container --format' && "$6" == "$id" ]]
	[[ "$5" == '{{.State.Status}} {{.State.Running}} {{.State.OOMKilled}} {{.State.ExitCode}} {{.RestartCount}}' ]]
	echo 'exited false true 137 2'
	echo 'secret-inspect-stderr' >&2
	;;
logs)
	[[ $# -eq 5 && "$2 $3 $4" == '--tail 60 --timestamps' && "$5" == "$id" ]]
	if [[ "$SCENARIO" == timeout ]]; then exec "$REAL_SLEEP" 30; fi
	cat <<'LOGS'
2026-10-17T15:40:00.123456789Z time="2026-10-17T15:40:00Z" level=error msg="failed to reserve sandbox name secret-sandbox"
2026-10-17T15:40:01Z {"level":"error","msg":"some other problem","token":"secret-json"}
2026-10-17T15:40:02Z time="2026-10-17T15:40:02Z" level=info msg="secret-unmatched"
::warning::secret-workflow-command context deadline exceeded
LOGS
	;;
*) exit 95 ;;
esac
SH

cat >"$fixture/bin/timeout" <<'SH'
#!/usr/bin/env bash
set -euo pipefail
if [[ "$1" == 900 ]]; then
	shift
	exec "$@"
fi
[[ "$1 $2 $3" == '--kill-after=2s 10s bash' ]]
echo deadline >>"$EVENTS"
shift 2
if [[ "$SCENARIO" == timeout ]]; then
	exec "$REAL_TIMEOUT" --kill-after=1s 2s "$@"
fi
exec "$@"
SH

cat >"$fixture/bin/sleep" <<'SH'
#!/usr/bin/env bash
set -euo pipefail
[[ "$*" == 10 ]]
echo sleep >>"$EVENTS"
SH

cat >"$fixture/bin/tee" <<'SH'
#!/usr/bin/env bash
set -euo pipefail
[[ "$*" == /tmp/ksail-system-test-logs/cluster-start.log ]]
cat
SH

chmod +x "$fixture/bin/"*
REAL_TIMEOUT=$(command -v timeout)
REAL_SLEEP=$(command -v sleep)
REAL_GREP=$(command -v grep)
export REAL_TIMEOUT REAL_SLEEP REAL_GREP

# The action runs on Ubuntu with GNU grep. Emulate its existing name extraction on local hosts
# where grep lacks PCRE so the fixture can still run the unchanged start step.
if ! grep -oP '(?<=--name\s)\S+' <<<'--name fixture' >/dev/null 2>&1; then
	cat >"$fixture/bin/grep" <<'SH'
#!/usr/bin/env bash
if [[ "$*" == '-oP (?<=--name\s)\S+' ]]; then
	exec sed -nE 's/.*--name[[:space:]]([^[:space:]]+).*/\1/p'
fi
exec "$REAL_GREP" "$@"
SH
	chmod +x "$fixture/bin/grep"
fi

run_case() (
	export SCENARIO="$1" DISTRIBUTION="$2" PROVIDER="$3" ARGS="$4" START_FLAGS="$5" SERVER_CLUSTER="$6"
	export EVENTS="$fixture/$SCENARIO.events" GITHUB_ACTION_PATH="$action_dir" PATH="$fixture/bin:$PATH"
	unset KSAIL_METADATA_NAME
	mkdir -p "$fixture/$SCENARIO-project"
	cd "$fixture/$SCENARIO-project"
	cat >ksail.yaml <<'YAML'
apiVersion: ksail.io/v1alpha1
kind: Cluster
spec:
  cluster:
    distribution: K3s
    provider: Docker
    distributionConfig: k3d.yaml
YAML
	cat >k3d.yaml <<'YAML'
apiVersion: k3d.io/v1alpha5
kind: Simple
metadata:
  name: scaffolded-cluster
YAML
	: >"$EVENTS"
	status=0
	bash --noprofile --norc -eo pipefail "$fixture/start.sh" >"$fixture/$SCENARIO.out" 2>&1 || status=$?
	if [[ "$status" != "$7" ]]; then
		cat "$fixture/$SCENARIO.out" >&2
		printf 'FAIL %s: expected exit %s, got %s\n' "$SCENARIO" "$7" "$status" >&2
		exit 1
	fi
	if grep -Fq 'secret-' "$fixture/$SCENARIO.out"; then
		printf 'FAIL %s: unsafe diagnostic output\n' "$SCENARIO" >&2
		exit 1
	fi
)

expect_events() {
	local scenario="$1"
	shift
	printf '%s\n' "$@" | diff -u - "$fixture/$scenario.events"
}

run_case healthy K3s Docker '' '' scaffolded-cluster 0
expect_events healthy start

run_case retry K3s Docker '--name explicit-cluster' ' --provider Docker --name explicit-cluster' explicit-cluster 0
expect_events retry start deadline ps inspect logs sleep start
grep -Fxq 'K3s server k3d-explicit-cluster-server-0: state=exited running=false oom-killed=true exit-code=137 restarts=2' "$fixture/retry.out"
grep -Fxq '  2026-10-17T15:40:00.123456789Z pod sandbox name already reserved' "$fixture/retry.out"
grep -Fxq '  2026-10-17T15:40:01Z server error (message omitted)' "$fixture/retry.out"

run_case fail K3s Docker '' '' scaffolded-cluster 1
expect_events fail start deadline ps inspect logs sleep start deadline ps inspect logs sleep start deadline ps inspect logs
[[ $(grep -c '^K3s server k3d-scaffolded-cluster-server-0: state=' "$fixture/fail.out") -eq 3 ]]
[[ $(grep -c '^Recent K3s server log excerpts:$' "$fixture/fail.out") -eq 3 ]]
grep -Fq 'cluster start failed after 3 attempts' "$fixture/fail.out"

run_case timeout K3s Docker '' '' scaffolded-cluster 0
expect_events timeout start deadline ps inspect logs sleep start
grep -Fq 'K3s server diagnostics unavailable or deadline exceeded' "$fixture/timeout.out"

run_case ambiguous K3s Docker '' '' scaffolded-cluster 0
expect_events ambiguous start deadline ps sleep start
grep -Fq 'expected exactly one matching server container' "$fixture/ambiguous.out"

run_case cloud K3s Hetzner '' '' scaffolded-cluster 0
expect_events cloud start sleep start

run_case talos Talos Docker '' '' scaffolded-cluster 0
expect_events talos start sleep start

echo 'PASS: K3s start diagnostics precede retries and final failure, are time bounded, and preserve the start result'
