#!/usr/bin/env bash
set -euo pipefail

script_dir="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"
trial="$script_dir/eks-upgrade-trial.sh"
real_timeout="$(command -v timeout || command -v gtimeout)"
scratch="$(mktemp -d)"
trap 'rm -rf "$scratch"' EXIT
mkdir -p "$scratch/bin"

cat >"$scratch/bin/curl" <<'STUB'
#!/usr/bin/env bash
printf '{"value":"fixture-oidc-token"}\n'
STUB
cat >"$scratch/bin/timeout" <<'STUB'
#!/usr/bin/env bash
if [[ "$TRIAL_SCENARIO" == terminate-upgrade ]]; then
  exec "$TRIAL_REAL_TIMEOUT" "$@"
fi
if [[ "$1" == --kill-after=* ]]; then shift; fi
shift
exec "$@"
STUB
cat >"$scratch/bin/aws" <<'STUB'
#!/usr/bin/env bash
set -euo pipefail
case "$1 $2" in
'sts assume-role-with-web-identity')
  [[ "$TRIAL_SCENARIO" != missing-expiry ]] || { echo '{"Credentials":{}}'; exit 0; }
  echo '{"Credentials":{"AccessKeyId":"fixture-key","SecretAccessKey":"fixture-secret","SessionToken":"fixture-session","Expiration":"2099-01-01T00:00:00Z"}}'
  ;;
'eks describe-cluster')
  case "$TRIAL_SCENARIO" in
  cleanup-updating | cleanup-wait-error | cleanup-slow-update) echo UPDATING; exit 0 ;;
  cleanup-active) echo ACTIVE; exit 0 ;;
  cleanup-updating-warning) echo 'warning: fixture CLI notice' >&2; echo UPDATING; exit 0 ;;
  cleanup-unexpected-status) echo BOGUS; exit 0 ;;
  cleanup-missing) echo 'An error occurred (ResourceNotFoundException) when calling the DescribeCluster operation: No cluster found'; exit 1 ;;
  cleanup-missing-leading-newline) printf '\nAn error occurred (ResourceNotFoundException) when calling the DescribeCluster operation: No cluster found\n' >&2; exit 1 ;;
  cleanup-missing-cli-prefix) printf '\naws: [ERROR]: An error occurred (ResourceNotFoundException) when calling the DescribeCluster operation: No cluster found\n' >&2; exit 1 ;;
  cleanup-partial-not-found) printf 'UPDATING\nAn error occurred (ResourceNotFoundException) when calling the DescribeCluster operation: No cluster found\n' >&2; exit 1 ;;
  cleanup-profile-not-found) echo 'The config profile ((ResourceNotFoundException) when calling the DescribeCluster operation) could not be found' >&2; exit 1 ;;
  cleanup-missing-error-prefix) echo '(ResourceNotFoundException) when calling the DescribeCluster operation: No cluster found' >&2; exit 1 ;;
  cleanup-wrong-operation) echo 'An error occurred (ResourceNotFoundException) when calling the DescribeNodegroup operation: No nodegroup found' >&2; exit 1 ;;
  cleanup-query-error) echo 'AccessDeniedException' >&2; exit 1 ;;
  cleanup-empty) echo None; exit 0 ;;
  esac
  version=1.34
  arn=original
  [[ ! -f "$TRIAL_STATE/upgraded" ]] || version=1.35
  [[ "$TRIAL_SCENARIO" != changed-identity || ! -f "$TRIAL_STATE/upgraded" ]] || arn=replaced
  [[ "$TRIAL_SCENARIO" != wrong-start ]] || version=1.33
  jq -n --arg version "$version" --arg arn "$arn" '{cluster:{arn:$arn,createdAt:123,status:"ACTIVE",version:$version}}'
  ;;
'eks list-updates')
  [[ "$TRIAL_SCENARIO" != inventory-error ]] || exit 1
  if [[ -f "$TRIAL_STATE/reupgraded" ]]; then echo '{"updateIds":["older","upgrade","unexpected"]}'; exit 0; fi
  if [[ -f "$TRIAL_STATE/upgraded" ]]; then
    echo '{"updateIds":["older","upgrade"]}'
  else
    echo '{"updateIds":["older"]}'
  fi
  ;;
'eks describe-update')
  status=Successful
  [[ "$TRIAL_SCENARIO" != unsuccessful-update ]] || status=Failed
  jq -n --arg status "$status" '{update:{id:"upgrade",type:"VersionUpdate",status:$status,params:[{type:"Version",value:"1.35"}]}}'
  ;;
'eks wait')
  [[ "$3" == cluster-active ]] || exit 86
  echo call >>"$TRIAL_STATE/waited"
  [[ "$TRIAL_SCENARIO" != cleanup-wait-error ]] || exit 255
  # The AWS waiter gives up after 20 minutes; a slow update outlasts one call.
  [[ "$TRIAL_SCENARIO" != cleanup-slow-update || "$(wc -l <"$TRIAL_STATE/waited")" -gt 1 ]] || exit 255
  ;;
*) exit 80 ;;
esac
STUB
cat >"$scratch/bin/ksail" <<'STUB'
#!/usr/bin/env bash
set -euo pipefail
[[ "$*" == 'cluster update --kubernetes-version 1.35 --yes' ]] || exit 81
if [[ -n "${AWS_SESSION_TOKEN:-}" ]]; then
  touch "$TRIAL_STATE/negative"
  case "$TRIAL_SCENARIO" in
  accepts-unknown-expiry) exit 0 ;;
  unrelated-rejection) echo 'network unavailable' >&2; exit 1 ;;
  *) echo 'EKS upgrade credentials must remain valid through the bounded wait plus one minute' >&2; exit 1 ;;
  esac
fi
[[ -f "$TRIAL_STATE/negative" ]] || exit 82
[[ "$AWS_PROFILE" == ksail-upgrade-trial ]] || exit 83
[[ -s "$AWS_CONFIG_FILE" ]] || exit 84
jq -e '.Version == 1 and .Expiration == "2099-01-01T00:00:00Z"' "$KSAIL_EKS_TRIAL_CREDENTIALS" >/dev/null || exit 85
case "$TRIAL_SCENARIO" in
upgrade-error) exit 1 ;;
upgrade-timeout) exit 124 ;;
silent-noop) exit 0 ;;
terminate-upgrade)
  trap 'touch "$TRIAL_STATE/upgrade-stopped"; exit 143' TERM
  printf '%s\n' "$$" >"$TRIAL_STATE/upgrade-pid"
  deadline=$((SECONDS + 15))
  while (( SECONDS < deadline )); do sleep 0.05; done
  exit 124
  ;;
esac
if [[ -f "$TRIAL_STATE/upgraded" ]]; then
  touch "$TRIAL_STATE/repeated"
  [[ "$TRIAL_SCENARIO" != repeat-error ]] || exit 1
  [[ "$TRIAL_SCENARIO" != repeat-mutated ]] || touch "$TRIAL_STATE/reupgraded"
else
  touch "$TRIAL_STATE/upgraded"
fi
STUB
cat >"$scratch/bin/kubectl" <<'STUB'
#!/usr/bin/env bash
if [[ "$TRIAL_SCENARIO" == unready-api ]]; then exit 1; fi
echo ok
STUB
chmod +x "$scratch/bin/"*

# Call in a subshell so its PID becomes the driver PID when testing a signal.
exec_trial() {
	local scenario="$1" state="$2"
	PATH="$scratch/bin:$PATH" TRIAL_SCENARIO="$scenario" TRIAL_STATE="$state" TRIAL_REAL_TIMEOUT="$real_timeout" \
		RUNNER_TEMP="$state/tmp" KSAIL_EKS_WORKDIR="$state/project" \
		KSAIL_EKS_CLUSTER_NAME=st-eks-fixture AWS_REGION=us-east-1 \
		EKS_UPGRADE_FROM=1.34 EKS_UPGRADE_TO=1.35 \
		AWS_OIDC_ROLE_ARN=arn:aws:iam::123456789012:role/eks-ci \
		ACTIONS_ID_TOKEN_REQUEST_URL='https://oidc.invalid/token?scope=fixture' \
		ACTIONS_ID_TOKEN_REQUEST_TOKEN=fixture-request-token \
		exec bash "$trial"
}

# run_case exercises the trial with local command stubs and inert credentials,
# checking its outcome, cleanup, and absence of credential values in output.
run_case() {
	local scenario="$1" expected="$2" state="$scratch/$1" status=0
	local expected_message="${3:-}"
	mkdir -p "$state/tmp" "$state/project"
	(exec_trial "$scenario" "$state") >"$state/output" 2>&1 || status=$?
	if [[ "$status" != "$expected" ]]; then
		cat "$state/output" >&2
		echo "FAIL: $scenario expected $expected got $status" >&2
		exit 1
	fi
	[[ -z "$(ls -A "$state/tmp")" ]] || {
		echo "FAIL: credentials survived $scenario" >&2
		exit 1
	}
	if grep -Eq 'fixture-(secret|session|oidc-token|request-token)' "$state/output"; then
		echo "FAIL: credentials leaked in $scenario" >&2
		exit 1
	fi
	if [[ -n "$expected_message" ]] && ! grep -Fq -- "$expected_message" "$state/output"; then
		echo "FAIL: $scenario missing error annotation" >&2
		exit 1
	fi
	if [[ "$scenario" == success ]]; then
		[[ -f "$state/repeated" ]] || {
			echo 'FAIL: repeat invocation missing' >&2
			exit 1
		}
		echo 'PASS: successful upgrade and repeat'
	else
		echo "PASS: $scenario"
	fi
}

run_termination_case() (
	local state="$scratch/terminate-upgrade" driver_pid='' upgrade_pid deadline status=0
	mkdir -p "$state/tmp" "$state/project"

	trap '
		if [[ -s "$state/upgrade-pid" && ! -f "$state/upgrade-stopped" ]]; then
			kill -TERM "$(<"$state/upgrade-pid")" 2>/dev/null || true
		fi
		if [[ -n "$driver_pid" ]]; then
			kill -TERM "$driver_pid" 2>/dev/null || true
			wait "$driver_pid" 2>/dev/null || true
		fi
	' EXIT

	(exec_trial terminate-upgrade "$state") >"$state/output" 2>&1 &
	driver_pid=$!
	deadline=$((SECONDS + 5))
	while [[ ! -s "$state/upgrade-pid" ]] && kill -0 "$driver_pid" 2>/dev/null && (( SECONDS < deadline )); do
		sleep 0.05
	done
	if [[ ! -s "$state/upgrade-pid" || -z "$(ls -A "$state/tmp")" ]]; then
		cat "$state/output" >&2
		echo 'FAIL: the positive upgrade did not start with a private directory' >&2
		exit 1
	fi

	upgrade_pid="$(<"$state/upgrade-pid")"
	kill -TERM "$driver_pid"
	deadline=$((SECONDS + 5))
	while (( SECONDS < deadline )) && { kill -0 "$driver_pid" 2>/dev/null || kill -0 "$upgrade_pid" 2>/dev/null; }; do
		sleep 0.05
	done
	if kill -0 "$driver_pid" 2>/dev/null || kill -0 "$upgrade_pid" 2>/dev/null || [[ ! -f "$state/upgrade-stopped" ]]; then
		cat "$state/output" >&2
		echo 'FAIL: TERM did not promptly stop the driver and its upgrade command' >&2
		exit 1
	fi

	wait "$driver_pid" || status=$?
	driver_pid=''
	if [[ "$status" != 143 || -n "$(ls -A "$state/tmp")" ]]; then
		cat "$state/output" >&2
		echo "FAIL: TERM must exit 143 and remove the private directory (exit $status)" >&2
		exit 1
	fi
	echo 'PASS: TERM stops the positive upgrade and removes its private directory'
)

run_case success 0
run_case accepts-unknown-expiry 1
run_case unrelated-rejection 1
run_case wrong-start 1
run_case upgrade-error 1 '::error::EKS control-plane upgrade failed or timed out.'
run_case upgrade-timeout 1 '::error::EKS control-plane upgrade failed or timed out.'
run_case repeat-error 1 '::error::Repeated EKS upgrade check failed or timed out.'
run_case silent-noop 1
run_case changed-identity 1
run_case unsuccessful-update 1
run_case unready-api 1
run_case missing-expiry 1
run_case inventory-error 1
run_case repeat-mutated 1
run_termination_case

for pair in '1.34:' ':1.35' '1.34:1.34' '1.34:1.36' '1.35:1.34' '1.034:1.35'; do
	if EKS_UPGRADE_FROM="${pair%:*}" EKS_UPGRADE_TO="${pair#*:}" bash "$trial" --validate-versions >/dev/null 2>&1; then
		echo "FAIL: invalid version pair accepted: $pair" >&2
		exit 1
	fi
done
EKS_UPGRADE_FROM='' EKS_UPGRADE_TO='' bash "$trial" --validate-versions
echo 'PASS: version inputs fail closed and default off'

# Cleanup must remain usable after the trial fails, without its private session
# files, version inputs, project directory, or OIDC request environment.
for scenario in cleanup-updating cleanup-slow-update cleanup-wait-error cleanup-active cleanup-missing \
	cleanup-missing-leading-newline cleanup-missing-cli-prefix cleanup-partial-not-found \
	cleanup-profile-not-found cleanup-missing-error-prefix cleanup-wrong-operation \
	cleanup-query-error cleanup-empty cleanup-updating-warning cleanup-unexpected-status; do
	state="$scratch/$scenario"
	mkdir -p "$state"
	status=0
	PATH="$scratch/bin:$PATH" TRIAL_SCENARIO="$scenario" TRIAL_STATE="$state" \
		KSAIL_EKS_CLUSTER_NAME=st-eks-fixture AWS_REGION=us-east-1 \
		EKS_UPGRADE_FROM='' EKS_UPGRADE_TO='' \
		bash "$trial" --wait-before-cleanup >"$state/output" 2>&1 || status=$?
	expected=0
	case "$scenario" in
	cleanup-wait-error | cleanup-query-error | cleanup-empty | cleanup-partial-not-found | \
		cleanup-profile-not-found | cleanup-missing-error-prefix | cleanup-wrong-operation | \
		cleanup-unexpected-status) expected=1 ;;
	esac
	if [[ "$status" != "$expected" ]]; then
		cat "$state/output" >&2
		echo "FAIL: $scenario expected $expected got $status" >&2
		exit 1
	fi
	case "$scenario" in
	cleanup-updating | cleanup-updating-warning) [[ "$(wc -l <"$state/waited")" -eq 1 ]] ;;
	cleanup-slow-update | cleanup-wait-error) [[ "$(wc -l <"$state/waited")" -eq 2 ]] ;;
	*) [[ ! -f "$state/waited" ]] ;;
	esac
	echo "PASS: $scenario"
done
