package ciharness_test

import (
	"maps"
	"os/exec"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

const controlPlaneLossSelection = "✅ Validate lost control plane trial selection"

func readHetznerWorkflow(t *testing.T) hetznerWorkflow {
	t.Helper()

	var workflow hetznerWorkflow
	require.NoError(
		t,
		yaml.Unmarshal(readRepoFile(t, ".github/workflows/system-test-hetzner.yaml"), &workflow),
	)

	return workflow
}

func TestHetznerControlPlaneLossTrialIsOptIn(t *testing.T) {
	t.Parallel()

	workflow := readHetznerWorkflow(t)

	input, found := workflow.On.WorkflowDispatch.Inputs["control_plane_loss"]
	require.True(t, found, "manual dispatch must offer the lost control plane trial")
	assert.Equal(t, "boolean", input.Type)
	assert.Equal(t, false, input.Default)

	steps := workflow.Jobs["system-test"].Steps
	assert.Less(
		t,
		harnessStepIndex(t, steps, controlPlaneLossSelection),
		harnessStepIndex(t, steps, "🧪 Run KSail System Test"),
		"a wrong selection must be refused before any server is created",
	)
	assert.Equal(
		t,
		"${{ github.event_name == 'workflow_dispatch' && inputs.control_plane_loss || false }}",
		findHarnessStep(t, steps, "🧪 Run KSail System Test").With["control-plane-loss"],
	)
}

func TestHetznerControlPlaneLossTrialRunsAloneWithThreeControlPlanes(t *testing.T) {
	t.Parallel()

	steps := readHetznerWorkflow(t).Jobs["system-test"].Steps
	script := findHarnessStep(t, steps, controlPlaneLossSelection).Run
	accepted := map[string]string{
		"DISTRIBUTION": "Talos", "INIT": "true", "CONTROL_PLANES": "3", "ROLLING_RESIZE": "",
		"FLOATING_IP_TOGGLE": "false", "LOAD_BALANCER_TOGGLE": "false", "INVENTORY_TRIAL": "false",
		"SCHEMATIC_TRIAL": "false", "CSI_STORAGE_TRIAL": "false",
	}

	run := func(changed map[string]string) (string, error) {
		values := maps.Clone(accepted)
		maps.Copy(values, changed)

		env := make([]string, 0, len(values))
		for key, value := range values {
			env = append(env, key+"="+value)
		}

		return runStepScript(t, script, "", env)
	}

	log, err := run(nil)
	require.NoError(t, err, log)

	for key, value := range map[string]string{
		"DISTRIBUTION": "K3s", "INIT": "false", "CONTROL_PLANES": "4", "ROLLING_RESIZE": "cx33",
		"FLOATING_IP_TOGGLE": "true", "LOAD_BALANCER_TOGGLE": "true", "INVENTORY_TRIAL": "true",
		"SCHEMATIC_TRIAL": "true", "CSI_STORAGE_TRIAL": "true",
	} {
		log, err := run(map[string]string{key: value})
		require.Error(t, err, "%s=%s must be refused: %s", key, value, log)
	}

	assert.ElementsMatch(
		t,
		slices.Collect(maps.Keys(accepted)),
		slices.Collect(maps.Keys(findHarnessStep(t, steps, controlPlaneLossSelection).Env)),
	)
}

func TestReplaceLostControlPlaneScript(t *testing.T) {
	t.Parallel()

	output, err := exec.CommandContext(
		t.Context(), "bash",
		"../../.github/actions/ksail-system-test/replace-lost-control-plane.test.sh",
	).CombinedOutput()
	require.NoError(t, err, "%s", output)
}
