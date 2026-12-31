package talosprovisioner_test

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/cosi-project/runtime/pkg/safe"
	"github.com/cosi-project/runtime/pkg/state"
	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/devantler-tech/ksail/v7/pkg/fsutil/configmanager"
	talosconfigmanager "github.com/devantler-tech/ksail/v7/pkg/fsutil/configmanager/talos"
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

// omniConfigsWithPatches loads patch files, each named by its path below the talos folder.
func omniConfigsWithPatches(
	t *testing.T,
	patches map[string]string,
) *talosconfigmanager.Configs {
	t.Helper()

	dir := t.TempDir()

	for _, scope := range []string{"cluster", "control-planes", "workers"} {
		require.NoError(t, os.MkdirAll(filepath.Join(dir, scope), 0o750))
	}

	for path, content := range patches {
		require.NoError(t, os.WriteFile(filepath.Join(dir, path), []byte(content), 0o600))
	}

	configs, err := talosconfigmanager.
		NewConfigManager(dir, scaledOmniCluster, "", "").
		Load(configmanager.LoadOptions{})
	require.NoError(t, err)

	return configs
}

// planOmniWorkers asks for the plan of a change from one worker to the given number.
func planOmniWorkers(
	t *testing.T,
	omniProv *omniprovider.Provider,
	patches map[string]string,
	opts v1alpha1.OptionsOmni,
	workers int32,
) (map[string]string, string) {
	t.Helper()

	var output bytes.Buffer

	opts.MachineClass = omniMachineClass

	provisioner := talosprovisioner.NewProvisioner(omniConfigsWithPatches(t, patches), nil).
		WithOmniOptions(opts).
		WithInfraProvider(omniProv).
		WithLogWriter(&output)

	plan, err := provisioner.DiffConfig(
		t.Context(), scaledOmniCluster,
		&v1alpha1.ClusterSpec{ControlPlanes: 1, Workers: 1},
		&v1alpha1.ClusterSpec{ControlPlanes: 1, Workers: workers},
	)
	require.NoError(t, err)

	changes := map[string]string{}
	for _, change := range plan.InPlaceChanges {
		changes[change.Field] = change.OldValue + " -> " + change.NewValue
	}

	return changes, output.String()
}

func TestOmniScalingPlanShowsTheChangedPatches(t *testing.T) {
	t.Parallel()

	const sysctl = "machine:\n  sysctls:\n    vm.max_map_count: \"%d\"\n"

	_, omniProv := newOmniClusterToScale(t, scaledOmniCluster, 1)

	sent := map[string]string{
		"cluster/kept.yaml":    fmt.Sprintf(sysctl, 1),
		"cluster/removed.yaml": fmt.Sprintf(sysctl, 2),
		"workers/changed.yaml": fmt.Sprintf(sysctl, 3),
	}

	provisioner := talosprovisioner.NewProvisioner(omniConfigsWithPatches(t, sent), nil).
		WithOmniOptions(v1alpha1.OptionsOmni{MachineClass: omniMachineClass}).
		WithInfraProvider(omniProv).
		WithLogWriter(io.Discard)
	require.NoError(t, provisioner.ApplyNodeScalingChangesForTest(
		t.Context(), scaledOmniCluster,
		&v1alpha1.ClusterSpec{ControlPlanes: 1, Workers: 2},
		&v1alpha1.ClusterSpec{ControlPlanes: 1, Workers: 1},
		clusterupdate.NewEmptyUpdateResult(),
	))

	changes, output := planOmniWorkers(t, omniProv, sent, v1alpha1.OptionsOmni{}, 3)
	assert.Equal(t, map[string]string{"workers": "1 -> 3"}, changes)
	assert.Empty(t, output)

	// "added" comes before the others by name, so the kept patch gets another number.
	edited := map[string]string{
		"cluster/added.yaml":   fmt.Sprintf(sysctl, 4),
		"cluster/kept.yaml":    sent["cluster/kept.yaml"],
		"workers/changed.yaml": fmt.Sprintf(sysctl, 5),
	}
	pins := v1alpha1.OptionsOmni{TalosVersion: "v1.12.4", KubernetesVersion: "v1.31.0"}

	changes, output = planOmniWorkers(t, omniProv, edited, pins, 3)
	assert.Equal(t, map[string]string{
		"workers":                      "1 -> 3",
		"omni.patches.cluster/added":   "absent -> added",
		"omni.patches.cluster/removed": "current -> removed",
		"omni.patches.workers/changed": "current -> changed",
	}, changes)
	assert.Contains(t, output, "keeps Talos 1.11.2, not v1.12.4")
	assert.NotContains(t, output, "keeps Kubernetes")

	// Without a new number of nodes nothing is sent, so the plan has nothing to show.
	changes, output = planOmniWorkers(t, omniProv, edited, pins, 1)
	assert.Empty(t, changes)
	assert.Empty(t, output)
}

func TestOmniScalingPlanStopsWithoutTheVersionsOfTheCluster(t *testing.T) {
	t.Parallel()

	provisioner := talosprovisioner.NewProvisioner(createTestTalosConfigs(t, scaledOmniCluster), nil).
		WithOmniOptions(v1alpha1.OptionsOmni{MachineClass: omniMachineClass}).
		WithInfraProvider(omniprovider.NewProviderWithState(newInMemStateForOmniTest())).
		WithLogWriter(io.Discard)

	_, err := provisioner.DiffConfig(
		t.Context(), scaledOmniCluster,
		&v1alpha1.ClusterSpec{ControlPlanes: 1, Workers: 1},
		&v1alpha1.ClusterSpec{ControlPlanes: 1, Workers: 3},
	)
	require.Error(t, err)
	assert.True(t, state.IsNotFoundError(err), err)
}
