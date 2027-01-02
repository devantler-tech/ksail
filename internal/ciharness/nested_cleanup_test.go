package ciharness_test

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const nestedCleanupKubectlStub = `#!/usr/bin/env bash
set -euo pipefail
printf 'kubectl %s\n' "$*" >> "$FIXTURE_CALLS"
if [[ "${1:-}" == --context ]]; then
  if [[ "$2" != fixture-host ]]; then
    suffix=""
    if [[ "$HOST_PROVIDER" == Hetzner ]]; then suffix=-42; fi
    case "$2" in
      "kind-nested-vanilla$suffix"|"k3k-nested-k3s$suffix"|"vcluster-nested-vcluster$suffix"|\
      "admin@nested-talos$suffix"|"kwok-nested-kwok$suffix")
        if [[ "$3 ${4:-}" == 'config view' ]]; then echo https://203.0.113.7:31234; exit 0; fi
        ;;
      *) exit 99 ;;
    esac
    if [[ "$3 ${4:-} ${5:-} ${6:-} ${7:-}" == '-n kube-system rollout status deployment/coredns' ]]; then
      [[ "$FIXTURE_MODE" != pod-cuts-api-off ]] || { echo 'fixture nested API timed out' >&2; exit 1; }
      exit 0
    fi
    [[ "$3 ${4:-}" == 'get --raw=/readyz' ]] || exit 99
    case "$FIXTURE_MODE" in
      ready-error) echo 'fixture nested API unreachable' >&2; exit 1 ;;
      ready-ok-error) echo ok; exit 1 ;;
      ready-hang) echo ok; trap '' TERM; exec sleep 60 ;;
      ready-invalid) echo 'not ready' ;;
      ready-delayed) /bin/sleep 4; echo ok ;;
      ready-flaky)
        if [[ -e "$FIXTURE_CALLS.ready-seen" ]]; then
          echo ok
        else
          : > "$FIXTURE_CALLS.ready-seen"
          echo 'fixture nested API not ready yet' >&2
          exit 1
        fi ;;
      *) echo ok ;;
    esac
    exit 0
  fi
  shift 2
fi
case "$1 $2" in
  'config current-context') echo fixture-host ;;
  'config use-context') [[ "$FIXTURE_MODE" != host-error ]] ;;
  'get --raw=/readyz') echo ok ;;
  '-n ksail-nested-talos'|'-n ksail-nested-vanilla')
    [[ "$FIXTURE_MODE" != create-diag-error ]] || exit 1
    case "${3:-}" in
      get|exec) echo 'fixture endpoint diagnostics' ;;
      *) exit 99 ;;
    esac ;;
  'get ns'|'get namespace')
    case "$FIXTURE_MODE" in
      query-error) echo 'Forbidden: fixture namespace read' >&2; exit 1 ;;
      pending) echo namespace/ksail-nested-vanilla ;;
      unrelated)
        if [[ "$2" == ns ]]; then
          echo namespace/ksail-nested-vanilla-unrelated
        fi ;;
    esac ;;
  *) exit 99 ;;
esac
`

const nestedCleanupKSailStub = `#!/usr/bin/env bash
set -euo pipefail
printf 'ksail %s\n' "$*" >> "$FIXTURE_CALLS"
if [[ "$FIXTURE_MODE" == delete-error || "$FIXTURE_MODE" == info-delete-error ]] && [[ "$2" == delete ]]; then
  echo 'fixture delete failed' >&2
  exit 1
fi
if [[ "$FIXTURE_MODE" == info-delete-error && "$2" == info ]]; then
  echo 'fixture info failed' >&2
  exit 1
fi
if [[ "$FIXTURE_MODE" == create-error || "$FIXTURE_MODE" == create-diag-error ]] &&
  [[ "$2" == create && "$*" == *nested-vanilla* ]]; then
  echo 'fixture create failed' >&2
  exit 1
fi
if [[ "$FIXTURE_MODE" == create-hang && "$2" == create ]]; then
  echo 'fixture create stuck' >&2
  trap '' TERM
  exec sleep 60
fi
if [[ "$2" == info && "$FIXTURE_MODE" == ready-error ]]; then
  echo 'Status: UNKNOWN'
  echo 'Ready: 0/0'
  echo 'Kubernetes API: unreachable'
fi
if [[ "$2" == info && "$FIXTURE_MODE" == info-hang ]]; then
  echo 'Status: RUNNING'
  trap '' TERM
  exec sleep 60
fi
`

const nestedCleanupTimeoutStub = `#!/usr/bin/env bash
set -euo pipefail
printf 'timeout %s\n' "$*" >> "$FIXTURE_CALLS"
if [[ "${1:-}" == --kill-after=* ]]; then
  shift
fi
duration="${1:-}"
shift
if [[ "$FIXTURE_MODE" == ready-delayed && "$*" == *--raw=/readyz* ]]; then
  exec "$FIXTURE_TIMEOUT" --kill-after=0.1s "$duration" "$@"
fi
if [[ "$FIXTURE_MODE" == ready-timeout && "$*" == *--raw=/readyz* ]]; then
  echo ok
  exit 124
fi
if [[ "$FIXTURE_MODE" == ready-hang && "$*" == *--raw=/readyz* ]]; then
  exec "$FIXTURE_TIMEOUT" --kill-after=0.1s 0.2s "$@"
fi
if [[ "$FIXTURE_MODE" == info-hang && "$*" == *'cluster info'* ]]; then
  exec "$FIXTURE_TIMEOUT" --kill-after=0.1s 0.2s "$@"
fi
if [[ "$FIXTURE_MODE" == query-timeout && "$1" == kubectl ]]; then
  exit 124
fi
exec "$@"
`

const nestedCleanupDockerStub = `#!/usr/bin/env bash
set -euo pipefail
printf 'docker %s\n' "$*" >> "$FIXTURE_CALLS"
[[ "$*" == "network inspect kind --format {{len .IPAM.Config}}" ]] || exit 99
[[ "$FIXTURE_MODE" != create-diag-error ]] || exit 1
echo 1
`

func runNestedCleanup(t *testing.T, mode string, distributions ...string) (string, string, error) {
	t.Helper()

	// This bounds the whole fixture, not a product operation. Each real readiness
	// and cleanup deadline is independently exercised by the timeout stub below.
	return runNestedCleanupWithWatchdog(t, false, mode, distributions...)
}

func runNestedCleanupWithWatchdog(
	t *testing.T,
	shortWatchdog bool,
	mode string,
	distributions ...string,
) (string, string, error) {
	t.Helper()
	version, err := exec.CommandContext(t.Context(), "bash", "-c", `printf '%s' "${BASH_VERSINFO[0]}"`).
		Output()
	require.NoError(t, err)

	if string(version) == "3" {
		t.Skip("the Ubuntu composite action requires Bash 4 or newer")
	}

	action := readCompositeAction(t, ".github/actions/ksail-test-kubernetes-provider/action.yaml")
	step := findHarnessStep(t, action.Runs.Steps, "🧪 Test Kubernetes Provider (nested clusters)")
	dir := t.TempDir()
	logAssignment := `LOG_DIR="/tmp/ksail-system-test-logs/kubernetes-provider"`
	require.Equal(t, 1, strings.Count(step.Run, logAssignment))
	script := strings.Replace(step.Run, logAssignment, `LOG_DIR="$FIXTURE_LOG_DIR"`, 1)
	// Advance the actual Bash loop's clock without a two-minute test or changed production deadline.
	script = "trap '' TERM\nsleep() { SECONDS=$((SECONDS + 121)); }\n" + script

	writeNestedCleanupStubs(t, dir)
	timeoutPath := nestedFixtureTimeoutPath(t)

	command := exec.CommandContext(t.Context(), "timeout", "--kill-after=0.1s", "30s", "bash")
	if filepath.Base(timeoutPath) == "gtimeout" {
		command = exec.CommandContext(t.Context(), "gtimeout", "--kill-after=0.1s", "30s", "bash")
	}

	if shortWatchdog {
		command = exec.CommandContext(t.Context(), "timeout", "--kill-after=0.1s", "5s", "bash")
		if filepath.Base(timeoutPath) == "gtimeout" {
			command = exec.CommandContext(
				t.Context(), "gtimeout", "--kill-after=0.1s", "5s", "bash",
			)
		}

		require.Equal(t, "5s", command.Args[2],
			"the deliberate hang must use the short watchdog, not the normal fixture bound")
	}

	command.Stdin = strings.NewReader(script)
	command.Dir = filepath.Join("..", "..")
	command.Env = nestedCleanupEnvironment(t, dir, mode)
	command.Env = append(command.Env, "FIXTURE_TIMEOUT="+timeoutPath)

	if len(distributions) > 0 {
		command.Env = append(command.Env, "DISTRIBUTIONS="+distributions[0])
	}

	output, err := command.CombinedOutput()
	root, openErr := os.OpenRoot(dir)
	require.NoError(t, openErr)
	t.Cleanup(func() { require.NoError(t, root.Close()) })
	calls := readOptionalVersionFixture(t, root, "calls")

	return string(output), string(calls), err
}

func writeNestedCleanupStubs(t *testing.T, dir string) {
	t.Helper()
	writeExecutableStub(t, filepath.Join(dir, "kubectl"), nestedCleanupKubectlStub)
	writeExecutableStub(t, filepath.Join(dir, "ksail"), nestedCleanupKSailStub)
	writeExecutableStub(t, filepath.Join(dir, "timeout"), nestedCleanupTimeoutStub)
	writeExecutableStub(t, filepath.Join(dir, "docker"), nestedCleanupDockerStub)
}

func nestedFixtureTimeoutPath(t *testing.T) string {
	t.Helper()

	path, err := exec.LookPath("timeout")
	if err != nil {
		path, err = exec.LookPath("gtimeout")
	}

	require.NoError(t, err, "GNU timeout is required for the process-bound regression")

	return path
}

// TestNestedReadinessAsksAgainOnceAPodRuns covers #9544: the API answered right after creation and
// stopped when the first nested pod started.
func TestNestedReadinessAsksAgainOnceAPodRuns(t *testing.T) {
	t.Parallel()

	output, calls, err := runNestedCleanup(t, "pod-cuts-api-off")
	require.Error(t, err, output)
	assert.Contains(t, output, "nested API stopped answering, or no nested pod became ready")
	assert.NotContains(t, output, "All Kubernetes provider tests passed")
	assert.Contains(
		t, calls, "ksail cluster delete --provider Kubernetes --name nested-vanilla --force",
	)
}

func TestNestedReadinessRejectsUnreachableAPIDespiteInfoSuccess(t *testing.T) {
	t.Parallel()

	for _, mode := range []string{"ready-error", "ready-ok-error", "ready-invalid", "ready-timeout", "ready-hang"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			output, calls, err := runNestedCleanup(t, mode)
			require.Error(t, err, output)
			assert.NotContains(t, output, "All Kubernetes provider tests passed")
			assert.Contains(t, calls, "kubectl --context kind-nested-vanilla get --raw=/readyz")
			assert.Contains(
				t,
				calls,
				"ksail cluster delete --provider Kubernetes --name nested-vanilla --force",
			)
			assert.Contains(t, output, "Vanilla resources drained")
			assert.Contains(t, output, "nested API readiness FAILED")
		})
	}
}

func TestNestedReadinessRetriesATransientFailure(t *testing.T) {
	t.Parallel()

	output, calls, err := runNestedCleanup(t, "ready-flaky")
	require.NoError(t, err, output)
	assert.Contains(t, output, "All Kubernetes provider tests passed")
	assert.NotContains(t, output, "nested API readiness FAILED")
	assert.Equal(
		t,
		2,
		strings.Count("\n"+calls, "\nkubectl --context kind-nested-vanilla get --raw=/readyz"),
		"one failed read must be followed by exactly one retry",
	)
}

func TestNestedReadinessBindsEachDistributionContext(t *testing.T) {
	t.Parallel()
	output, calls, err := runNestedCleanup(t, "empty", "Vanilla,K3s,VCluster,Talos,KWOK")
	require.NoError(t, err, output)
	assert.Contains(t, output, "All Kubernetes provider tests passed")

	for _, contextName := range []string{
		"kind-nested-vanilla", "k3k-nested-k3s", "vcluster-nested-vcluster", "admin@nested-talos", "kwok-nested-kwok",
	} {
		assert.Contains(t, calls, "timeout --kill-after=1s 20s kubectl --context "+
			contextName+" get --raw=/readyz --request-timeout=15s")
	}

	assert.NotContains(t, calls, "kubectl --context fixture-host get --raw=/readyz")
}

func TestNestedReadinessAllowsSlowSuccessfulFixture(t *testing.T) {
	t.Parallel()

	output, calls, err := runNestedCleanup(t, "ready-delayed", "Vanilla")
	require.NoError(t, err,
		"a successful readiness response within its own deadline must finish: %s", output)
	assert.Contains(t, calls, "kubectl --context kind-nested-vanilla get --raw=/readyz")
	assert.Contains(t, output, "Vanilla resources drained")
	assert.Contains(t, output, "All Kubernetes provider tests passed")
}

func TestNestedDelayedReadHonorsItsOperationDeadline(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	writeExecutableStub(t, filepath.Join(dir, "kubectl"), nestedCleanupKubectlStub)
	command := exec.CommandContext(t.Context(), "bash", "-s", "--",
		"--kill-after=0.1s", "0.2s", "kubectl", "--context", "kind-nested-vanilla",
		"get", "--raw=/readyz", "--request-timeout=15s")
	command.Stdin = strings.NewReader(nestedCleanupTimeoutStub)

	command.Env = append(nestedCleanupEnvironment(t, dir, "ready-delayed"),
		"FIXTURE_TIMEOUT="+nestedFixtureTimeoutPath(t))
	output, err := command.CombinedOutput()

	var exitError *exec.ExitError

	require.ErrorAs(t, err, &exitError,
		"the four-second response must exceed the supplied operation deadline: %s", output)
	assert.Equal(t, 124, exitError.ExitCode())
	assert.NotContains(t, string(output), "ok")
}

func TestNestedFixtureWatchdogRejectsAHungCommand(t *testing.T) {
	t.Parallel()

	output, _, err := runNestedCleanupWithWatchdog(t, true, "create-hang", "Vanilla")
	require.Error(t, err, output)
	assert.Contains(t, output, "fixture create stuck",
		"the fixture must reach the deliberately hung command")
	assert.NotContains(t, output, "All Kubernetes provider tests passed")
}

func TestNestedReadinessReportsAPIErrorBeforeInfo(t *testing.T) {
	t.Parallel()
	output, calls, err := runNestedCleanup(t, "ready-error", "Talos")
	require.Error(t, err, output)
	assert.Contains(t, output, "fixture nested API unreachable")
	assert.Contains(t, calls, "kubectl --context admin@nested-talos get --raw=/readyz")
	assert.NotContains(t, calls, "ksail cluster info",
		"an unreachable API must be diagnosed before info can hang and hide its error")
	assert.Contains(
		t,
		calls,
		"ksail cluster delete --provider Kubernetes --name nested-talos --force",
	)
	assert.Contains(t, output, "Talos resources drained")
	assert.NotContains(t, output, "All Kubernetes provider tests passed")
}

func TestNestedReadinessCapturesOnlyEndpointEvidenceBeforeDeletion(t *testing.T) {
	t.Parallel()
	output, calls, err := runNestedCleanup(t, "ready-error", "Talos")
	require.Error(t, err, output)

	diagnosticCall := "kubectl --context fixture-host -n ksail-nested-talos exec dind -c dind -- " +
		"docker inspect --type container --format " +
		"{{range .NetworkSettings.Ports}}{{range .}}{{.HostPort}}{{println}}{{end}}{{end}} " +
		"nested-talos-control-plane-1"
	assert.Contains(t, calls, diagnosticCall)
	assert.Contains(t, calls, "get service apiserver")
	assert.Contains(t, calls, "get endpointslices -l kubernetes.io/service-name=apiserver")
	diagnosticIndex := strings.Index(calls, diagnosticCall)
	deleteIndex := strings.Index(calls, "ksail cluster delete")

	require.NotEqual(t, -1, diagnosticIndex)
	require.NotEqual(t, -1, deleteIndex)
	assert.Less(t, diagnosticIndex, deleteIndex)
	assert.NotContains(t, calls, ".Config.Env")
	assert.NotContains(t, calls, "config view")
	assert.NotContains(t, calls, "get secret")
	assert.NotContains(t, output, "All Kubernetes provider tests passed")
}

func TestNestedReadinessBoundsInfoAndStillCleansUp(t *testing.T) {
	t.Parallel()
	output, calls, err := runNestedCleanup(t, "info-hang")
	require.Error(t, err, output)
	assert.Contains(t, calls, "timeout --kill-after=1s 30s ksail cluster info")
	assert.Contains(t, output, "Vanilla info FAILED")
	assert.Contains(
		t,
		calls,
		"ksail cluster delete --provider Kubernetes --name nested-vanilla --force",
	)
	assert.Contains(t, output, "Vanilla resources drained")
	assert.NotContains(t, output, "All Kubernetes provider tests passed")
}

func nestedCleanupEnvironment(t *testing.T, dir, mode string) []string {
	t.Helper()

	workspace, err := filepath.Abs(filepath.Join("..", ".."))
	require.NoError(t, err)

	return append(os.Environ(),
		"GITHUB_WORKSPACE="+workspace,
		"GITHUB_RUN_ID=42",
		"PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"),
		"DISTRIBUTIONS=Vanilla,K3s", "TIMEOUT=1200", "CNI=", "ASSERT_K3K_SERVER_CREATOR=false",
		"DOCKERHUB_USERNAME=", "DOCKERHUB_TOKEN=", "GHCR_USERNAME=", "GHCR_TOKEN=",
		"HOST_PROVIDER=", "HCLOUD_TOKEN=",
		"FIXTURE_MODE="+mode, "FIXTURE_CALLS="+filepath.Join(dir, "calls"),
		"FIXTURE_LOG_DIR="+filepath.Join(dir, "logs"),
	)
}

func TestNestedCleanupRejectsFailedOrUnverifiedCleanup(t *testing.T) {
	t.Parallel()

	for _, testCase := range []struct {
		mode string
		stop bool
	}{
		{mode: "delete-error"},
		{mode: "query-error", stop: true},
		{mode: "query-timeout", stop: true},
		{mode: "pending", stop: true},
		{mode: "host-error", stop: true},
	} {
		t.Run(testCase.mode, func(t *testing.T) {
			t.Parallel()
			output, calls, err := runNestedCleanup(t, testCase.mode)
			require.Error(t, err, output)
			assert.NotContains(t, output, "All Kubernetes provider tests passed")
			assert.Contains(
				t,
				calls,
				"ksail cluster delete --provider Kubernetes --name nested-vanilla --force",
			)

			if testCase.stop {
				assert.NotContains(t, calls, "ksail cluster create --distribution K3s")
				assert.NotContains(t, output, "Vanilla resources drained")
			}
		})
	}
}

func TestNestedCleanupReadsOnlyExactNamespacesOnOriginalHost(t *testing.T) {
	t.Parallel()

	for _, mode := range []string{"empty", "unrelated"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			output, calls, err := runNestedCleanup(t, mode)
			require.NoError(t, err, output)
			assert.Contains(t, output, "All Kubernetes provider tests passed")
			assert.Contains(t, calls, "ksail cluster create --distribution K3s")
			assert.Regexp(t, `timeout [1-9][0-9]*s kubectl --context fixture-host`, calls)

			for _, name := range []string{"vanilla", "k3s"} {
				assert.Contains(t, calls, "kubectl --context fixture-host get namespace "+
					"ksail-nested-"+name+" k3k-nested-"+name+" vcluster-nested-"+name+" --ignore-not-found -o name")
			}
		})
	}
}

func TestNestedCleanupPreservesCreateFailureAndStillDeletes(t *testing.T) {
	t.Parallel()
	output, calls, err := runNestedCleanup(t, "create-error")
	require.Error(t, err, output)
	assert.Contains(
		t,
		calls,
		"ksail cluster delete --provider Kubernetes --name nested-vanilla --force",
	)
	assert.NotContains(t, calls, "ksail cluster info --name nested-vanilla")
	assert.NotContains(t, output, "All Kubernetes provider tests passed")
}

func TestNestedKindDiagnosticsPrecedeDeletion(t *testing.T) {
	t.Parallel()

	for _, mode := range []string{"create-error", "ready-error", "create-diag-error"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			output, calls, err := runNestedCleanup(t, mode, "Vanilla")
			require.Error(t, err, output)

			diagnostics := strings.Index(calls, "-n ksail-nested-vanilla get service apiserver")
			deletion := strings.Index(
				calls,
				"ksail cluster delete --provider Kubernetes --name nested-vanilla",
			)

			require.NotEqual(
				t,
				-1,
				diagnostics,
				"failed create/readiness must preserve endpoint evidence",
			)
			require.Greater(
				t,
				deletion,
				diagnostics,
				"collect evidence before deleting the owned fixture",
			)
			assert.Contains(t, calls, "-n ksail-nested-vanilla get endpointslices")
			assert.Contains(t, calls, "exec dind -c dind -- docker inspect --type container")
			assert.Contains(t, calls, "nested-vanilla-control-plane")
			assert.Contains(t, calls, "exec dind -c dind -- docker network inspect kind")
			assert.Contains(t, calls, "\ndocker network inspect kind --format")
			assert.NotContains(t, calls, "get secret")
			assert.NotContains(t, calls, "config view")
			assert.NotContains(t, calls, "{{json .IPAM.Config}}")
			assert.NotContains(t, calls, ".endpoints[*].addresses")
			assert.NotContains(t, output, "All Kubernetes provider tests passed")
		})
	}
}

// nestedSummary returns the lifecycle counts the action prints for a trial of
// total distributions, so each case states its whole expected summary once.
func nestedSummary(attempted, passed, failed, unattempted, total int) []string {
	return []string{
		fmt.Sprintf("  Attempted: %d / %d\n", attempted, total),
		fmt.Sprintf("  Passed: %d / %d\n", passed, total),
		fmt.Sprintf("  Failed: %d / %d\n", failed, total),
		fmt.Sprintf("  Unattempted: %d / %d\n", unattempted, total),
	}
}

type nestedSummaryCase struct {
	name          string
	mode          string
	distributions string
	summary       []string
	operations    []string
	failedLine    string
}

func nestedSummaryFailureCases() []nestedSummaryCase {
	return []nestedSummaryCase{
		{
			name:          "delete failure after a healthy create is failed only",
			mode:          "delete-error",
			distributions: "Vanilla",
			summary:       nestedSummary(1, 0, 1, 0, 1),
			operations: []string{
				"Vanilla info and nested API readiness succeeded",
				"Vanilla delete FAILED",
			},
			failedLine: "1 distribution(s) failed (1 failed operation(s))",
		},
		{
			name: "drain failure after a healthy create is failed only", mode: "pending",
			distributions: "Vanilla", summary: nestedSummary(1, 0, 1, 0, 1),
			operations: []string{"Vanilla delete succeeded", "Vanilla cleanup was not verified"},
			failedLine: "1 distribution(s) failed (1 failed operation(s))",
		},
		{
			name: "several failures in one distribution fail it once", mode: "info-delete-error",
			distributions: "Vanilla", summary: nestedSummary(1, 0, 1, 0, 1),
			operations: []string{"Vanilla info FAILED", "Vanilla delete FAILED"},
			failedLine: "1 distribution(s) failed (2 failed operation(s))",
		},
		{
			name:          "a create failure does not hide a later pass",
			mode:          "create-error",
			distributions: "Vanilla,K3s",
			summary:       nestedSummary(2, 1, 1, 0, 2),
			operations: []string{
				"Vanilla create FAILED",
				"Vanilla resources drained",
				"K3s resources drained",
			},
			failedLine: "1 distribution(s) failed (1 failed operation(s))",
		},
		{
			name:          "a drain stop leaves the rest unattempted",
			mode:          "query-error",
			distributions: "Vanilla,K3s,VCluster,Talos",
			summary:       nestedSummary(1, 0, 1, 3, 4),
			operations: []string{
				"Vanilla namespace verification FAILED",
				"Vanilla cleanup was not verified",
			},
			failedLine: "1 distribution(s) failed (1 failed operation(s)); 3 not attempted",
		},
		{
			name: "a host restoration stop leaves the rest unattempted", mode: "host-error",
			distributions: "Vanilla,K3s", summary: nestedSummary(1, 0, 1, 1, 2),
			operations: []string{"Vanilla host context restoration FAILED; stopping nested tests"},
			failedLine: "1 distribution(s) failed (1 failed operation(s)); 1 not attempted",
		},
	}
}

func TestNestedSummaryCountsEachDistributionOnce(t *testing.T) {
	t.Parallel()

	for _, testCase := range nestedSummaryFailureCases() {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()
			output, _, err := runNestedCleanup(t, testCase.mode, testCase.distributions)
			require.Error(t, err, output)

			for _, line := range testCase.summary {
				assert.Contains(t, output, line)
			}

			for _, operation := range testCase.operations {
				assert.Contains(t, output, operation, "every operation outcome must stay visible")
			}

			assert.Contains(t, output, testCase.failedLine)
			assert.NotContains(t, output, "All Kubernetes provider tests passed")
		})
	}
}

func TestNestedSummaryReportsACompleteHealthyTrial(t *testing.T) {
	t.Parallel()
	output, calls, err := runNestedCleanup(t, "empty", "Vanilla,K3s,VCluster,Talos")
	require.NoError(t, err, output)

	for _, line := range nestedSummary(4, 4, 0, 0, 4) {
		assert.Contains(t, output, line)
	}

	assert.Contains(t, output, "All Kubernetes provider tests passed")
	assert.Equal(t, 4, strings.Count(calls, "ksail cluster delete --provider Kubernetes"))
	assert.Equal(t, 4, strings.Count(output, "resources drained"))
}
