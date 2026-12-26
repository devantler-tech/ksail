package talosprovisioner_test

import (
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/devantler-tech/ksail/v7/pkg/client/docker"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/clustererr"
	talosprovisioner "github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/talos"
	"github.com/docker/docker/api/types/system"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

// KSail tells the user about a skipped upgrade before it starts, so the check must agree with
// what the upgrade does for each provider.
func TestUpgradeCheckSaysWhatWouldBeSkipped(t *testing.T) {
	t.Parallel()

	const supported, tooNew = "v1.13.4", "v99.0.0"

	docker := talosprovisioner.NewProvisioner(nil, nil)
	require.NoError(t, docker.CheckDistributionUpgrade(t.Context(), supported))
	require.ErrorIs(
		t,
		docker.CheckDistributionUpgrade(t.Context(), tooNew),
		clustererr.ErrUpgradeSkipped,
	)
	// The version that create uses must never be skipped.
	require.NoError(
		t,
		docker.CheckDistributionUpgrade(t.Context(), docker.PinnedDistributionVersion()),
	)
	require.NoError(t, docker.CheckKubernetesUpgrade(t.Context(), "v1.36.8"))

	hetzner := talosprovisioner.NewProvisioner(nil, nil).
		WithHetznerOptions(v1alpha1.OptionsHetzner{})
	require.NoError(t, hetzner.CheckDistributionUpgrade(t.Context(), tooNew))
	require.NoError(t, hetzner.CheckKubernetesUpgrade(t.Context(), "v1.36.8"))

	omni := talosprovisioner.NewProvisioner(nil, nil).WithOmniOptions(v1alpha1.OptionsOmni{})
	require.ErrorIs(
		t,
		omni.CheckDistributionUpgrade(t.Context(), supported),
		clustererr.ErrUpgradeSkipped,
	)
	require.ErrorIs(
		t,
		omni.CheckKubernetesUpgrade(t.Context(), "v1.36.8"),
		clustererr.ErrUpgradeSkipped,
	)
}

// A new KSail ships a newer Talos version than the Docker host may be able to run. Update must
// then leave Talos as it is and go on with the other changes, instead of stopping.
func TestUpgradeCheckSkipsATalosVersionTheDockerHostCannotRun(t *testing.T) {
	t.Parallel()

	for kernel, skipped := range map[string]bool{"6.8.0-117-generic": true, "6.17.8-linuxkit": false} {
		t.Run(kernel, func(t *testing.T) {
			t.Parallel()

			client := docker.NewMockAPIClient(t)
			client.EXPECT().Info(mock.Anything).Return(system.Info{KernelVersion: kernel}, nil)

			provisioner := talosprovisioner.NewProvisioner(nil, nil).WithDockerClient(client)
			err := provisioner.CheckDistributionUpgrade(
				t.Context(), provisioner.PinnedDistributionVersion(),
			)

			if !skipped {
				require.NoError(t, err)

				return
			}

			require.ErrorIs(t, err, clustererr.ErrUpgradeSkipped)
			require.ErrorIs(t, err, talosprovisioner.ErrDockerHostKernelTooOld)
		})
	}
}

func TestCheckKubernetesPath(t *testing.T) {
	t.Parallel()

	provisioner := talosprovisioner.NewProvisioner(nil, nil)

	require.NoError(t, provisioner.CheckKubernetesPath("v1.34.2", "v1.34.3"))
	require.NoError(t, provisioner.CheckKubernetesPath("v1.34.2", "1.35.0"))
	require.ErrorIs(
		t,
		provisioner.CheckKubernetesPath("v1.33.0", "v1.35.0"),
		talosprovisioner.ErrKubernetesPathUnsupported,
	)
}
