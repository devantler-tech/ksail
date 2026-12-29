package ciharness_test

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

const versionStub = `#!/usr/bin/env bash
set -euo pipefail
version=$(cat "$FIXTURE_VERSION")
case "$1" in
  version) printf '{"serverVersion":{"gitVersion":"%s"}}\n' "$version" ;;
  get)
    cat <<EOF
{"items":[{"status":{"nodeInfo":{"kubeletVersion":"${FIXTURE_NODE_VERSION:-$version}",
"osImage":"${FIXTURE_OS_IMAGE:-Talos (v1.12.4)}"},
"conditions":[{"type":"Ready","status":"${FIXTURE_READY:-True}"}]}}${FIXTURE_EXTRA_NODE:-}]}
EOF
    ;;
  *) exit 99 ;;
esac
`

const updateStub = `#!/usr/bin/env bash
set -euo pipefail
for argument in "$@"; do
  if [[ -z "$argument" ]]; then
    echo 'unexpected empty update argument' >&2
    exit 97
  fi
done
printf '%s\037' "$@" >> "$FIXTURE_CALLS"
printf '\n' >> "$FIXTURE_CALLS"
json=false
if [[ " $* " == *" --output json "* ]]; then
  json=true
fi
# The cluster's own state decides whether this request upgrades: the first request
# finds the source version and upgrades, a repeated one finds the target already.
if [[ "$(cat "$FIXTURE_VERSION")" != v1.37.1 ]]; then
  printf '%s' "${FIXTURE_OBSERVED:-v1.37.1}" > "$FIXTURE_VERSION"
  if [[ "$json" == false || "${FIXTURE_FIRST_STDOUT:-}" == progress ]]; then
    echo 'Kubernetes upgraded to pinned version v1.37.1'
  else
    echo 'Kubernetes upgraded to pinned version v1.37.1' >&2
  fi
  if [[ "$json" == true ]]; then
    printf '{"totalChanges":1}\n'
  fi
  if [[ "$json" == true && "${FIXTURE_FIRST_STDOUT:-}" == two-documents ]]; then
    printf '{"totalChanges":1}\n'
  fi
  exit 0
fi
if [[ "$json" == true ]]; then
  printf '{"totalChanges":0}\n'
fi
echo 'No changes detected' >&2
if [[ "${FIXTURE_REPEAT_UPGRADE:-false}" == true ]]; then
  echo 'Kubernetes upgrade path: v1.36.2 → v1.37.1 (1 step(s))' >&2
fi
`

func runVersionStep(t *testing.T, stepName string, env map[string]string) (string, string, error) {
	t.Helper()

	return runVersionStepWithShell(t, stepName, env, "bash")
}

func runVersionStepWithShell(
	t *testing.T,
	stepName string,
	env map[string]string,
	shell string,
) (string, string, error) {
	t.Helper()
	action := readCompositeAction(t, ".github/actions/ksail-system-test/action.yaml")
	step := findHarnessStep(t, action.Runs.Steps, stepName)
	dir := t.TempDir()
	versionFile := filepath.Join(dir, "version")
	outputFile := filepath.Join(dir, "outputs")
	callsFile := filepath.Join(dir, "calls")

	require.NoError(t, os.WriteFile(versionFile, []byte("v1.36.2"), 0o600))

	if shell != "bash" {
		require.NoError(t, os.Symlink(shell, filepath.Join(dir, "bash")))
	}

	writeExecutableStub(t, filepath.Join(dir, "kubectl"), versionStub)
	writeExecutableStub(t, filepath.Join(dir, "ksail"), updateStub)
	writeExecutableStub(
		t,
		filepath.Join(dir, "timeout"),
		"#!/usr/bin/env bash\nshift 2\nexec \"$@\"\n",
	)

	command := exec.CommandContext(t.Context(), shell)
	command.Stdin = strings.NewReader(step.Run)
	command.Dir = filepath.Join("..", "..")

	command.Env = append(
		os.Environ(),
		"PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"),
		"DISTRIBUTION=Talos",
		"PROVIDER=Docker",
		"ARGS=",
		"GHCR_USER=",
		"GHCR_TOKEN=",
		"ARTIFACT_TAG=fixture",
		"UPGRADE_FROM=v1.36.2",
		"UPGRADE_TO=v1.37.1",
		"GITHUB_OUTPUT="+outputFile,
		"SYSTEM_TEST_LOG_DIR="+dir,
		"FIXTURE_VERSION="+versionFile,
		"FIXTURE_CALLS="+callsFile,
	)
	for key, value := range env {
		command.Env = append(command.Env, key+"="+value)
	}

	output, err := command.CombinedOutput()
	fixtureRoot, openErr := os.OpenRoot(dir)
	require.NoError(t, openErr)
	t.Cleanup(func() { require.NoError(t, fixtureRoot.Close()) })
	outputs := readOptionalVersionFixture(t, fixtureRoot, "outputs")
	calls := readOptionalVersionFixture(t, fixtureRoot, "calls")

	return string(output) + string(outputs), string(calls), err
}

func requireBash32(t *testing.T) string {
	t.Helper()

	const shell = "/bin/bash"

	version, err := exec.CommandContext(t.Context(), shell, "--version").CombinedOutput()
	require.NoError(t, err, string(version))

	isBash32 := strings.Contains(string(version), "GNU bash, version 3.2.")
	if os.Getenv("KSAIL_REQUIRE_BASH32") == "true" {
		require.True(t, isBash32, "%s must provide Bash 3.2, got:\n%s", shell, version)
	} else if !isBash32 {
		t.Skipf("%s is not Bash 3.2: %s", shell, strings.SplitN(string(version), "\n", 2)[0])
	}

	return shell
}

func readOptionalVersionFixture(t *testing.T, root *os.Root, name string) []byte {
	t.Helper()

	contents, err := root.ReadFile(name)
	if errors.Is(err, os.ErrNotExist) {
		return nil // Failed steps can legitimately leave no output or call record.
	}

	require.NoError(t, err)

	return contents
}

func TestSystemTestTalosNoopUsesRunningVersion(t *testing.T) {
	t.Parallel()

	output, _, err := runVersionStep(
		t,
		"🔖 Resolve Kubernetes version pin for update",
		map[string]string{"FIXTURE_OS_IMAGE": "Talos (v1.14.7)"},
	)
	require.NoError(t, err, output)
	assert.Contains(t, output, "flag=--kubernetes-version v1.36.2 --distribution-version v1.14.7\n")
}

// Hetzner nodes initially boot from a fixed ISO, whose version can lag the default Docker image.
func TestSystemTestTalosNoopPinsHetznerTalosVersion(t *testing.T) {
	t.Parallel()

	output, _, err := runVersionStep(
		t,
		"🔖 Resolve Kubernetes version pin for update",
		map[string]string{"PROVIDER": "Hetzner"},
	)
	require.NoError(t, err, output)
	assert.Contains(t, output, "flag=--kubernetes-version v1.36.2 --distribution-version v1.12.4")
}

func TestSystemTestTalosNoopPinsOnlyKubernetesForOmni(t *testing.T) {
	t.Parallel()

	output, _, err := runVersionStep(
		t,
		"🔖 Resolve Kubernetes version pin for update",
		map[string]string{"PROVIDER": "Omni", "FIXTURE_OS_IMAGE": "unknown"},
	)
	require.NoError(t, err, output)
	assert.Contains(t, output, "flag=--kubernetes-version v1.36.2\n")
	assert.NotContains(t, output, "--distribution-version")
}

// The no-op update must not upgrade the Talos OS either (#8543): an unpinned update follows the
// newest registry tag while Hetzner boots from a fixed ISO.
func TestSystemTestTalosNoopPinsOneRunningTalosVersion(t *testing.T) {
	t.Parallel()

	for name, env := range map[string]map[string]string{
		"mixed versions": {
			"FIXTURE_EXTRA_NODE": `,{"status":{"nodeInfo":{"osImage":"Talos (v1.12.5)"}}}`,
		},
		"not Talos":  {"FIXTURE_OS_IMAGE": "Ubuntu 24.04"},
		"no version": {"FIXTURE_OS_IMAGE": "Talos"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			env["PROVIDER"] = "Hetzner"

			output, _, err := runVersionStep(t, "🔖 Resolve Kubernetes version pin for update", env)
			require.Error(t, err, output)
			assert.Contains(t, output, "could not determine one running Talos version")
			assert.NotContains(t, output, "flag=")
		})
	}
}

// runNoopDryRun runs the no-op dry-run step against a ksail stub that prints dryRunOutput.
func runNoopDryRun(t *testing.T, dryRunOutput string) (string, error) {
	t.Helper()

	action := readCompositeAction(t, ".github/actions/ksail-system-test/action.yaml")
	step := findHarnessStep(t, action.Runs.Steps, "🧪 ksail cluster update --dry-run")
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "output"), []byte(dryRunOutput), 0o600))
	writeExecutableStub(
		t,
		filepath.Join(dir, "ksail"),
		"#!/usr/bin/env bash\ncat \"$FIXTURE_OUTPUT\" >&2\n",
	)

	command := exec.CommandContext(t.Context(), "bash")
	command.Stdin = strings.NewReader(step.Run)
	command.Dir = filepath.Join("..", "..")
	command.Env = append(
		os.Environ(),
		"PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"),
		"DISTRIBUTION=Talos",
		"PROVIDER=Hetzner",
		"ARGS=",
		"K8S_VERSION_FLAG=--kubernetes-version v1.35.0 --distribution-version v1.12.4",
		"CREATED_BY_RELEASE=false",
		"KSAIL_SYSTEM_TEST_LOG_DIR="+dir,
		"FIXTURE_OUTPUT="+filepath.Join(dir, "output"),
	)

	output, err := command.CombinedOutput()

	return string(output), err
}

// The 2026-11-23 Hetzner trial's dry run planned a 28-step Talos upgrade and still printed
// "No changes detected" (#8542), so the no-op check must reject the plan on its own (#8543).
func TestSystemTestNoopDryRunRejectsPlannedUpgrade(t *testing.T) {
	t.Parallel()

	for name, planned := range map[string]string{
		"distribution": "ℹ distribution upgrade path: v1.12.4 → v1.14.6 (28 step(s))\n" +
			"  1. v1.12.5\nℹ Dry run complete. No distribution upgrades applied.\n",
		"kubernetes": "ℹ Dry run complete. No kubernetes upgrades applied.\n",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			output, err := runNoopDryRun(t, planned+"ℹ No changes detected\n")
			require.Error(t, err, output)
			assert.Contains(t, output, "the dry run plans a version upgrade")
		})
	}
}

func TestSystemTestNoopDryRunAcceptsNoChanges(t *testing.T) {
	t.Parallel()

	output, err := runNoopDryRun(t, "ℹ No changes detected\n")
	require.NoError(t, err, output)
	assert.Contains(t, output, "No unexpected changes detected (dry run)")
}

func TestSystemTestTalosUpgradeObservesTargetAndRepeatsNoop(t *testing.T) {
	t.Parallel()
	output, calls, err := runVersionStep(t, "🧪 Talos Kubernetes upgrade — known version path", nil)
	require.NoError(t, err, output)
	assert.Equal(t, 2, strings.Count(calls, "cluster\x1fupdate\x1f"), calls)

	for line := range strings.SplitSeq(strings.TrimSpace(calls), "\n") {
		assert.Contains(t, line, "--kubernetes-version\x1fv1.37.1\x1f")
		assert.Contains(
			t,
			line,
			"--output\x1fjson\x1f",
			"the first upgrade and the repeat both run in JSON mode",
		)
	}

	assert.Contains(t, output, "v1.36.2 → v1.37.1")
	assert.Contains(
		t,
		output,
		"Kubernetes upgraded to pinned version v1.37.1",
		"the upgrade's progress is shown",
	)
}

func TestSystemTestTalosUpgradePreservesUpdateArguments(t *testing.T) {
	t.Parallel()
	output, calls, err := runVersionStep(
		t,
		"🧪 Talos Kubernetes upgrade — known version path",
		map[string]string{"ARGS": "--name fixture --kubernetes-version=v1.36.2"},
	)
	require.NoError(t, err, output)
	assert.Equal(t, 2, strings.Count(calls, "cluster\x1fupdate\x1f"), calls)

	for line := range strings.SplitSeq(strings.TrimSpace(calls), "\n") {
		assert.Contains(t, line, "--name\x1ffixture\x1f")
		assert.Contains(t, line, "--kubernetes-version\x1fv1.37.1\x1f")
		assert.NotContains(t, line, "v1.36.2")
	}
}

func TestSystemTestTalosUpgradeEmptyArgumentsUnderBash32(t *testing.T) {
	t.Parallel()
	output, calls, err := runVersionStepWithShell(
		t,
		"🧪 Talos Kubernetes upgrade — known version path",
		nil,
		requireBash32(t),
	)
	require.NoError(t, err, output)
	assert.Equal(t, 2, strings.Count(calls, "cluster\x1fupdate\x1f"), calls)
}

func TestSystemTestTalosUpgradeRejectsWrongLiveState(t *testing.T) {
	t.Parallel()

	for _, testCase := range []struct {
		name string
		env  map[string]string
		want string
	}{
		{name: "server_unchanged", env: map[string]string{"FIXTURE_OBSERVED": "v1.36.2"}, want: "server version"},
		{name: "lagging_node", env: map[string]string{"FIXTURE_NODE_VERSION": "v1.36.2"}, want: "node versions or readiness"},
		{name: "node_not_ready", env: map[string]string{"FIXTURE_READY": "False"}, want: "node versions or readiness"},
		{
			name: "repeat_upgrades", env: map[string]string{"FIXTURE_REPEAT_UPGRADE": "true"},
			want: "repeated update performed a Kubernetes upgrade",
		},
		{
			name: "first_upgrade_progress_on_stdout", env: map[string]string{"FIXTURE_FIRST_STDOUT": "progress"},
			want: "did not write exactly one JSON document to stdout",
		},
		{
			name: "first_upgrade_two_documents", env: map[string]string{"FIXTURE_FIRST_STDOUT": "two-documents"},
			want: "did not write exactly one JSON document to stdout",
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()
			output, _, err := runVersionStep(
				t,
				"🧪 Talos Kubernetes upgrade — known version path",
				testCase.env,
			)
			require.Error(t, err)
			assert.Contains(t, output, testCase.want)
		})
	}
}

func TestSystemTestTalosUpgradeFixtureRequiresBothVersions(t *testing.T) {
	t.Parallel()

	for _, versions := range []struct{ from, to string }{
		{from: "v1.36.2"}, {to: "v1.37.1"}, {from: "v1.36.2;true", to: "v1.37.1"},
	} {
		t.Run(fmt.Sprintf("%s_%s", versions.from, versions.to), func(t *testing.T) {
			t.Parallel()
			output, _, err := runVersionStep(
				t,
				"🔧 Resolve GHCR credentials in args",
				map[string]string{
					"UPGRADE_FROM": versions.from, "UPGRADE_TO": versions.to,
				},
			)
			require.Error(t, err, output)
		})
	}
}

func TestSystemTestTalosUpgradeMatrixWiresKnownVersions(t *testing.T) {
	t.Parallel()

	var workflow struct {
		Jobs map[string]struct {
			Strategy struct {
				Matrix struct {
					Include []map[string]any `yaml:"include"`
				} `yaml:"matrix"`
			} `yaml:"strategy"`
			Steps []harnessStep `yaml:"steps"`
		} `yaml:"jobs"`
	}

	require.NoError(t, yaml.Unmarshal(readRepoFile(t, ".github/workflows/ci.yaml"), &workflow))

	var trialEntries int

	for _, job := range workflow.Jobs {
		for _, entry := range job.Strategy.Matrix.Include {
			if entry["kubernetes-upgrade-from"] == nil && entry["kubernetes-upgrade-to"] == nil {
				continue
			}

			trialEntries++

			assertNamedTalosUpgradeEntry(t, entry)

			var wired bool

			for _, step := range job.Steps {
				if step.Uses != "./.github/actions/ksail-system-test" {
					continue
				}

				wired = true

				assertNestedTalosTrialInputs(t, step)
			}

			assert.True(t, wired, "the matrix must pass its known versions to the system test")
		}
	}

	assert.Equal(
		t,
		1,
		trialEntries,
		"run one known upgrade path, separate from ordinary no-op legs",
	)
}

// assertNestedTalosTrialInputs verifies that the named host, complete nested
// distribution set, and known upgrade versions reach the actual test action.
func assertNestedTalosTrialInputs(t *testing.T, step harnessStep) {
	t.Helper()

	assert.Equal(t, "${{ matrix.effective-args || matrix.args }}", step.With["args"])
	assert.Equal(t, "${{ matrix.test-kubernetes-provider || 'false' }}",
		step.With["test-kubernetes-provider"])
	assert.Equal(
		t,
		"${{ matrix.kubernetes-provider-distributions || 'Vanilla,K3s,VCluster,Talos' }}",
		step.With["kubernetes-provider-distributions"],
	)

	for _, input := range []string{"kubernetes-upgrade-from", "kubernetes-upgrade-to"} {
		assert.Equal(t, "${{ matrix."+input+" || '' }}", step.With[input])
	}
}

// assertNamedTalosUpgradeEntry keeps the upgrade on a named host of its own. The nested clusters
// run on another one: see TestNestedTalosTrialUsesANamedHost.
func assertNamedTalosUpgradeEntry(t *testing.T, entry map[string]any) {
	t.Helper()

	assert.Equal(t, "Talos", entry["distribution"])
	assert.Equal(t, "Docker", entry["provider"])
	assert.Equal(t, true, entry["init"])
	assert.Regexp(t, `(?:^|\s)--name(?:=|\s+)\S+`, entry["effective-args"])
	assert.Nil(
		t,
		entry["test-kubernetes-provider"],
		"the two longest Talos trials must not share a host",
	)
	assert.Equal(t, "v1.36.2", entry["kubernetes-upgrade-from"])
	assert.Equal(t, "v1.37.1", entry["kubernetes-upgrade-to"])
}
