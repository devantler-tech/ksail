package ciharness_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// TestLoadBalancerTrialRunsOnTalosDocker is ksail#9509: the only setup where KSail installs MetalLB
// must have its LoadBalancer Services called from outside the cluster.
func TestLoadBalancerTrialRunsOnTalosDocker(t *testing.T) {
	t.Parallel()

	action := readCompositeAction(t, ".github/actions/ksail-system-test/action.yaml")
	step := findHarnessStep(
		t, action.Runs.Steps, "🧪 LoadBalancer Service answers on the Docker host",
	)

	assert.Contains(t, step.If, "inputs.provider == 'Docker'")
	assert.Contains(t, step.If, "inputs.distribution == 'Talos'")
	assert.Contains(t, step.If, "--load-balancer Enabled")
	assert.Contains(t, step.Run, "load-balancer-reachable.sh")
	assert.Equal(t, "${{ inputs.test-workload-image }}", step.Env["TEST_IMAGE"])
}
