package ciharness_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const eksConfigPreflightStep = "🔎 Validate EKS configuration before create"

func TestEKSSmokeRequiresConfigValidationBeforeCreate(t *testing.T) {
	t.Parallel()

	workflow := readCIWorkflow(t, ".github/workflows/system-test-eks.yaml")
	steps := workflow.Jobs["smoke-test"].Steps
	upgrade := harnessStepIndex(t, steps, "🔧 Prepare EKS upgrade trial project")
	validate := harnessStepIndex(t, steps, eksConfigPreflightStep)
	capacity := harnessStepIndex(t, steps, "🔎 Check EKS capacity before create")
	create := harnessStepIndex(t, steps, "🧪 ksail cluster create")
	assert.Less(t, upgrade, validate, "validate the configuration after upgrade preparation")
	assert.Less(t, validate, capacity, "validate before checking capacity")
	assert.Less(t, validate, create, "validate before provisioning")
	assert.Empty(t, steps[validate].If, "both smoke paths require configuration validation")
	assert.False(t, steps[validate].ContinueOnError, "a rejected configuration must fail the step")
	assert.Empty(t, steps[create].If, "create must require the preceding steps to succeed")
}

func TestEKSConfigPreflightDryRun(t *testing.T) {
	t.Parallel()

	workflow := readCIWorkflow(t, ".github/workflows/system-test-eks.yaml")
	step := findHarnessStep(t, workflow.Jobs["smoke-test"].Steps, eksConfigPreflightStep)

	for _, testCase := range []struct {
		name     string
		exitCode int
	}{
		{name: "valid"},
		{name: "invalid", exitCode: 23},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			workdir := filepath.Join(dir, "smoke project")
			config := filepath.Join(workdir, "eks.yaml")
			require.NoError(t, os.Mkdir(workdir, 0o700))
			require.NoError(t, os.WriteFile(config, []byte("kind: ClusterConfig\n"), 0o600))
			writeExecutableStub(t, filepath.Join(dir, "eksctl"), `#!/bin/sh
set -eu
if [ "$#" -ne 5 ] || [ "$1" != create ] || [ "$2" != cluster ] ||
   [ "$3" != --config-file ] || [ "$4" != "$KSAIL_EKS_WORKDIR/eks.yaml" ] ||
   [ "$5" != --dry-run ] || [ ! -f "$4" ]; then
  printf 'unexpected eksctl arguments: %s\n' "$*" >&2
  exit 99
fi
printf 'rendered eksctl configuration\n'
if [ "$EKSCTL_EXIT_CODE" -ne 0 ]; then
  printf 'invalid EKS configuration\n' >&2
fi
exit "$EKSCTL_EXIT_CODE"
`)

			output, err := runBinaryArtifactStep(t, step,
				"PATH="+dir,
				"KSAIL_EKS_WORKDIR="+workdir,
				"EKSCTL_EXIT_CODE="+strconv.Itoa(testCase.exitCode),
			)
			assert.NotContains(t, output, "rendered eksctl configuration")

			if testCase.exitCode == 0 {
				require.NoError(t, err, output)

				return
			}

			var exitError *exec.ExitError

			require.ErrorAs(t, err, &exitError, output)
			assert.Equal(t, testCase.exitCode, exitError.ExitCode())
			assert.Contains(t, output, "invalid EKS configuration")
		})
	}
}
