package talos_test

import (
	"testing"

	talosconfig "github.com/devantler-tech/ksail/v7/pkg/fsutil/configmanager/talos"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Every node is told the first node's address, so the endpoint has to move with the range.
func TestWithNodeNetworkCIDRMovesTheEndpointAndKeepsTheSecrets(t *testing.T) {
	t.Parallel()

	original, err := talosconfig.NewDefaultConfigs()
	require.NoError(t, err)

	moved, err := original.WithNodeNetworkCIDR("10.5.1.0/24")
	require.NoError(t, err)

	named, err := moved.WithKubernetesNetwork("10.42.0.0/16", "10.43.0.0/16")
	require.NoError(t, err)

	assert.Equal(t, talosconfig.DefaultNetworkCIDR, original.NodeNetworkCIDR())
	assert.Equal(t, "10.5.0.2", original.ControlPlane().K8sClusterConfig().ClusterEndpoint().Hostname())

	for _, configs := range []*talosconfig.Configs{moved, named} {
		assert.Equal(t, "10.5.1.0/24", configs.NodeNetworkCIDR())
		assert.Equal(t, "10.5.1.2", configs.ControlPlane().K8sClusterConfig().ClusterEndpoint().Hostname())
		assert.Equal(t, "10.5.1.2", configs.Worker().K8sClusterConfig().ClusterEndpoint().Hostname())
		assert.Equal(t, original.ControlPlane().Machine().Security().IssuingCA().Crt,
			configs.ControlPlane().Machine().Security().IssuingCA().Crt)
	}
}

func TestWithNodeNetworkCIDRKeepsAnExplicitEndpoint(t *testing.T) {
	t.Parallel()

	original, err := talosconfig.NewDefaultConfigs()
	require.NoError(t, err)

	exposed, err := original.WithEndpoint("127.0.0.1")
	require.NoError(t, err)

	moved, err := exposed.WithNodeNetworkCIDR("10.5.1.0/24")
	require.NoError(t, err)

	assert.Equal(t, "127.0.0.1", moved.ControlPlane().K8sClusterConfig().ClusterEndpoint().Hostname())
}

func TestWithNodeNetworkCIDRReturnsTheSameConfigsWhenNothingChanges(t *testing.T) {
	t.Parallel()

	original, err := talosconfig.NewDefaultConfigs()
	require.NoError(t, err)

	for _, cidr := range []string{"", talosconfig.DefaultNetworkCIDR} {
		same, err := original.WithNodeNetworkCIDR(cidr)
		require.NoError(t, err)
		assert.Same(t, original, same)
	}

	assert.Equal(t, talosconfig.DefaultNetworkCIDR, (&talosconfig.Configs{}).NodeNetworkCIDR())
}
