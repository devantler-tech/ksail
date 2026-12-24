package talosprovisioner_test

import (
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	talosconfigmanager "github.com/devantler-tech/ksail/v7/pkg/fsutil/configmanager/talos"
	talosprovisioner "github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/talos"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A pin that does not reach the provisioner makes update recreate a Docker cluster on
// KSail's own Talos version instead of the declared one.
func TestFactoryKeepsThePinnedTalosVersionForDocker(t *testing.T) {
	t.Parallel()

	provisioner, err := talosprovisioner.CreateProvisioner(
		&talosconfigmanager.Configs{Name: "pinned"},
		"", "",
		v1alpha1.ProviderDocker,
		v1alpha1.OptionsTalos{Version: "v1.13.10"},
		v1alpha1.OptionsHetzner{},
		v1alpha1.OptionsOmni{},
		true,
	)
	require.NoError(t, err)

	assert.Equal(t, "v1.13.10", provisioner.PinnedDistributionVersion())
}
