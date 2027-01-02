package ciharness_test

import (
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// nestedGrantCurlStub answers the firewall list for the nested cluster that the fixture is
// working on: its grant exists from create until delete, unless the mode breaks that.
const nestedGrantCurlStub = `#!/usr/bin/env bash
set -euo pipefail
[[ "$(cat)" == 'Authorization: Bearer fixture-token' ]] || exit 91
output=''
while (($#)); do
  if [[ "$1" == --output ]]; then output="$2"; fi
  shift
done
last="$(grep '^ksail cluster ' "$FIXTURE_CALLS" | tail -n 1)"
name="${last##*--name }"
name="${name%% *}"
case "$name" in
  nested-k3s-42) namespace="k3k-$name" ;;
  nested-vcluster-42) namespace="vcluster-$name" ;;
  *) namespace="ksail-$name" ;;
esac
sources='["192.0.2.0/24"]'
[[ "$FIXTURE_MODE" != grant-wide ]] || sources='["0.0.0.0/0"]'
inbound='"direction":"in","protocol":"tcp"'
grant="{$inbound,\"port\":\"31234\",\"source_ips\":$sources"
grant+=",\"description\":\"KSail nested API: $namespace\"}"
if [[ "$last" == *' delete '* && "$FIXTURE_MODE" != grant-kept ]]; then grant=''; fi
host="{$inbound,\"port\":\"6443\",\"source_ips\":[\"192.0.2.0/24\"],\"description\":\"API\"}"
printf '{"firewalls":[{"rules":[%s%s]}],"meta":{"pagination":{"next_page":null}}}' \
  "$host" "${grant:+,$grant}" > "$output"
`

func runNestedGrantTrial(t *testing.T, mode string) (string, error) {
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
	script := strings.Replace(
		step.Run,
		`LOG_DIR="/tmp/ksail-system-test-logs/kubernetes-provider"`,
		`LOG_DIR="$FIXTURE_LOG_DIR"`,
		1,
	)

	writeNestedCleanupStubs(t, dir)
	writeExecutableStub(t, filepath.Join(dir, "curl"), nestedGrantCurlStub)

	//nolint:gosec // runs the reviewed action step under test
	command := exec.CommandContext(t.Context(), nestedFixtureTimeoutPath(t), "30s", "bash")
	command.Stdin = strings.NewReader(script)
	command.Dir = filepath.Join("..", "..")

	command.Env = append(nestedCleanupEnvironment(t, dir, mode),
		"DISTRIBUTIONS=Vanilla,K3s,VCluster,Talos", "HOST_PROVIDER=Hetzner",
		"HCLOUD_TOKEN=fixture-token", "TMPDIR="+dir)

	output, err := command.CombinedOutput()

	return string(output), err
}

func TestNestedTrialChecksEachGrantOnAHetznerHost(t *testing.T) {
	t.Parallel()

	output, err := runNestedGrantTrial(t, "empty")
	require.NoError(t, err, output)
	assert.Equal(t, 4, strings.Count(output, "API grant is exact"))
	assert.Equal(t, 4, strings.Count(output, "API grant removed"))
}

func TestNestedTrialRejectsAWideOrLeftoverGrant(t *testing.T) {
	t.Parallel()

	for mode, want := range map[string]string{
		"grant-wide": "NESTED-API-GRANT=WRONG expected=present reason=wrong-sources",
		"grant-kept": "NESTED-API-GRANT=WRONG expected=absent reason=still-present",
	} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()

			output, err := runNestedGrantTrial(t, mode)
			require.Error(t, err, output)
			assert.Equal(t, 4, strings.Count(output, want))
			assert.Contains(t, output, "  Failed: 4 / 4\n")
			assert.NotContains(t, output, "All Kubernetes provider tests passed")
		})
	}
}
