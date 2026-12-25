package talosprovisioner_test

import (
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	talosconfigmanager "github.com/devantler-tech/ksail/v7/pkg/fsutil/configmanager/talos"
	talosprovisioner "github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/talos"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Without the pin, update compares a Docker cluster with the version KSail ships and recreates
// it, on the pinned version again, every time it runs.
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

// The pin must also reach a cluster that Omni manages: the provisioner reports it as the wanted
// version, and does not take the running version for it.
func TestFactoryKeepsThePinnedTalosVersionForOmni(t *testing.T) {
	t.Setenv("OMNI_SERVICE_ACCOUNT_KEY", "test")

	provisioner, err := talosprovisioner.CreateProvisioner(
		&talosconfigmanager.Configs{Name: "pinned"},
		"", "",
		v1alpha1.ProviderOmni,
		v1alpha1.OptionsTalos{Version: "v1.13.10"},
		v1alpha1.OptionsHetzner{},
		v1alpha1.OptionsOmni{Endpoint: "https://omni.example.invalid"},
		true,
	)
	require.NoError(t, err)

	assert.Equal(t, "v1.13.10", provisioner.PinnedDistributionVersion())
}
