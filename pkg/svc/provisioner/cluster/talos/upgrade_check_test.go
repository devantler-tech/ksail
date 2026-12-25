package talosprovisioner_test

import (
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/clustererr"
	talosprovisioner "github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/talos"
	"github.com/stretchr/testify/require"
)

// KSail tells the user about a skipped upgrade before it starts, so the check must agree with
// what the upgrade does for each provider.
func TestUpgradeCheckSaysWhatWouldBeSkipped(t *testing.T) {
	t.Parallel()

	const supported, tooNew = "v1.13.4", "v99.0.0"

	docker := talosprovisioner.NewProvisioner(nil, nil)
	require.NoError(t, docker.CheckDistributionUpgrade(supported))
	require.ErrorIs(t, docker.CheckDistributionUpgrade(tooNew), clustererr.ErrUpgradeSkipped)
	// The version that create uses must never be skipped.
	require.NoError(t, docker.CheckDistributionUpgrade(docker.PinnedDistributionVersion()))
	require.NoError(t, docker.CheckKubernetesUpgrade("v1.36.8"))

	hetzner := talosprovisioner.NewProvisioner(nil, nil).
		WithHetznerOptions(v1alpha1.OptionsHetzner{})
	require.NoError(t, hetzner.CheckDistributionUpgrade(tooNew))
	require.NoError(t, hetzner.CheckKubernetesUpgrade("v1.36.8"))

	omni := talosprovisioner.NewProvisioner(nil, nil).WithOmniOptions(v1alpha1.OptionsOmni{})
	require.ErrorIs(t, omni.CheckDistributionUpgrade(supported), clustererr.ErrUpgradeSkipped)
	require.ErrorIs(t, omni.CheckKubernetesUpgrade("v1.36.8"), clustererr.ErrUpgradeSkipped)
}
