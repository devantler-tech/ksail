package talosprovisioner_test

import (
	"io"
	"testing"

	"github.com/cosi-project/runtime/pkg/safe"
	"github.com/cosi-project/runtime/pkg/state"
	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	omniprovider "github.com/devantler-tech/ksail/v7/pkg/svc/provider/omni"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/clusterupdate"
	talosprovisioner "github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/talos"
	"github.com/siderolabs/omni/client/api/omni/specs"
	omnires "github.com/siderolabs/omni/client/pkg/omni/resources/omni"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	scaledOmniCluster = "scaled-cluster"
	omniMachineClass  = "servers"
)

// newOmniClusterToScale is an Omni that offers a newer Talos version than its ready cluster with
// one control plane runs.
func newOmniClusterToScale(
	t *testing.T,
	name string,
	workers int,
) (state.State, *omniprovider.Provider) {
	t.Helper()

	omniState := newInMemStateForOmniTest()

	for _, version := range []string{"1.11.2", "1.12.4"} {
		offered := omnires.NewTalosVersion(version)
		offered.TypedSpec().Value.CompatibleKubernetesVersions = []string{"1.31.0", "1.32.0"}

		require.NoError(t, omniState.Create(t.Context(), offered))
	}

	status := omnires.NewClusterStatus(name)
	status.TypedSpec().Value.Phase = specs.ClusterStatusSpec_RUNNING
	status.TypedSpec().Value.Ready = true

	require.NoError(t, omniState.Create(t.Context(), status))

	template, err := omniprovider.BuildClusterTemplate(omniprovider.TemplateParams{
		ClusterName:       name,
		TalosVersion:      "1.11.2",
		KubernetesVersion: "1.31.0",
		ControlPlanes:     1,
		Workers:           workers,
		MachineClass:      omniMachineClass,
	})
	require.NoError(t, err)

	omniProv := omniprovider.NewProviderWithState(omniState)
	require.NoError(t, omniProv.CreateCluster(t.Context(), template, io.Discard))

	return omniState, omniProv
}

// scaleOmniWorkers asks KSail for three workers instead of one.
func scaleOmniWorkers(
	t *testing.T,
	omniProv *omniprovider.Provider,
	opts v1alpha1.OptionsOmni,
) error {
	t.Helper()

	opts.MachineClass = omniMachineClass

	provisioner := talosprovisioner.NewProvisioner(createTestTalosConfigs(t, scaledOmniCluster), nil).
		WithOmniOptions(opts).
		WithInfraProvider(omniProv).
		WithLogWriter(io.Discard)

	//nolint:wrapcheck // the tests compare the error as KSail returns it.
	return provisioner.ApplyNodeScalingChangesForTest(
		t.Context(), scaledOmniCluster,
		&v1alpha1.ClusterSpec{ControlPlanes: 1, Workers: 1},
		&v1alpha1.ClusterSpec{ControlPlanes: 1, Workers: 3},
		clusterupdate.NewEmptyUpdateResult(),
	)
}

func omniWorkers(t *testing.T, omniState state.State) uint32 {
	t.Helper()

	workers, err := safe.StateGet[*omnires.MachineSet](
		t.Context(), omniState,
		omnires.NewMachineSet(omnires.WorkersResourceID(scaledOmniCluster)).Metadata(),
	)
	require.NoError(t, err)

	return workers.TypedSpec().Value.GetMachineAllocation().GetMachineCount()
}

func TestOmniScalingKeepsTheVersionsOfTheCluster(t *testing.T) {
	t.Parallel()

	for name, opts := range map[string]v1alpha1.OptionsOmni{
		"no pin":      {},
		"another pin": {TalosVersion: "v1.12.4", KubernetesVersion: "v1.32.0"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			omniState, omniProv := newOmniClusterToScale(t, scaledOmniCluster, 1)

			require.NoError(t, scaleOmniWorkers(t, omniProv, opts))
			assert.Equal(t, uint32(3), omniWorkers(t, omniState))

			talos, kubernetes, err := omniProv.ClusterVersions(t.Context(), scaledOmniCluster)
			require.NoError(t, err)
			assert.Equal(t, "1.11.2", talos)
			assert.Equal(t, "1.31.0", kubernetes)
		})
	}
}

func TestOmniScalingChangesNothingWithoutTheVersionsOfTheCluster(t *testing.T) {
	t.Parallel()

	omniState, omniProv := newOmniClusterToScale(t, scaledOmniCluster, 1)

	_, err := safe.StateUpdateWithConflicts(
		t.Context(), omniState, omnires.NewCluster(scaledOmniCluster).Metadata(),
		func(cluster *omnires.Cluster) error {
			cluster.TypedSpec().Value.TalosVersion = ""

			return nil
		},
	)
	require.NoError(t, err)

	err = scaleOmniWorkers(t, omniProv, v1alpha1.OptionsOmni{})
	require.ErrorIs(t, err, omniprovider.ErrClusterVersionUnknown)
	assert.Equal(t, uint32(1), omniWorkers(t, omniState))
}
