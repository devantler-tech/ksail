package talosprovisioner_test

import (
	"testing"

	talosprovisioner "github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/talos"
	"github.com/stretchr/testify/assert"
)

func TestSupportsKubernetesVersion(t *testing.T) {
	t.Parallel()

	provisioner := talosprovisioner.NewProvisioner(nil, talosprovisioner.NewOptions())

	assert.True(t, provisioner.SupportsKubernetesVersion("v1.13.10", "v1.36.8"))
	assert.False(t, provisioner.SupportsKubernetesVersion("v1.13.10", "v1.37.0"))
	assert.True(t, provisioner.SupportsKubernetesVersion("v1.14.6", "v1.37.0"))
	// Talos versions that this build does not know: the upgrade itself reports the problem.
	assert.True(t, provisioner.SupportsKubernetesVersion("v1.99.0", "v1.37.0"))
	assert.True(t, provisioner.SupportsKubernetesVersion("v1.1.0", "v1.25.0"))
	assert.True(t, provisioner.SupportsKubernetesVersion("unknown", "v1.37.0"))
}

func TestKnowsDistributionVersion(t *testing.T) {
	t.Parallel()

	provisioner := talosprovisioner.NewProvisioner(nil, talosprovisioner.NewOptions())

	assert.True(t, provisioner.KnowsDistributionVersion("v1.13.10"))
	assert.True(t, provisioner.KnowsDistributionVersion("1.14.99"))
	assert.False(t, provisioner.KnowsDistributionVersion("v1.99.0"))
	assert.False(t, provisioner.KnowsDistributionVersion("unknown"))
}
