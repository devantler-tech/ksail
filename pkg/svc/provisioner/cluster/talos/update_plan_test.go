package talosprovisioner_test

import (
	"context"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/devantler-tech/ksail/v7/pkg/fsutil/configmanager/talos"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/clusterupdate"
	talosprovisioner "github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/talos"
	talosconfig "github.com/siderolabs/talos/pkg/machinery/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// changedFields returns the fields of the changes, for a comparison that names them.
func changedFields(changes []clusterupdate.Change) []string {
	fields := make([]string, 0, len(changes))
	for _, change := range changes {
		fields = append(fields, change.Field)
	}

	return fields
}

// The command shows, and asks about, what DiffConfig reports. A reboot or wipe that only Update
// finds is one that nobody was told about (#9131).
func TestDiffConfig_ReportsRebootsAndWipes(t *testing.T) {
	t.Parallel()

	running, err := talos.NewDefaultConfigsWithPatches(nil)
	require.NoError(t, err)

	desired, err := talos.NewDefaultConfigsWithPatches([]talos.Patch{{
		Path:  "disruptive.yaml",
		Scope: talos.PatchScopeCluster,
		Content: []byte(`machine:
  features:
    diskQuotaSupport: false
  systemDiskEncryption:
    ephemeral:
      provider: luks2
      keys:
        - slot: 0
          nodeID: {}
`),
	}})
	require.NoError(t, err)

	server := fipUpdateTestServerWithServers(t, false, &fipUpdateCalls{},
		fipUpdateControlPlaneServerJSON, fipUpdateWorkerServerJSON)
	provisioner := newFloatingIPTestProvisionerWithConfigs(t, v1alpha1.OptionsHetzner{
		ControlPlaneServerType: "cx22",
		WorkerServerType:       "cx22",
		NodeAutoscalerEnabled:  true,
	}, nil, desired).
		WithInfraProvider(newFipUpdateProvider(server.URL))
	provisioner.WithNodeConfigFetcherForTest(
		func(context.Context, string) (talosconfig.Provider, error) {
			return running.ControlPlane(), nil
		},
	)

	spec := &v1alpha1.ClusterSpec{ControlPlanes: 1, Workers: 1}

	plan, err := provisioner.DiffConfig(t.Context(), "fip-cluster", spec, spec.DeepCopy())
	require.NoError(t, err)

	assert.Equal(t, []string{"machine.features.diskQuotaSupport"},
		changedFields(plan.RebootRequired))
	assert.Equal(t, []string{talosprovisioner.FieldEphemeralEncryption},
		changedFields(plan.WipeRequired))
	assert.Contains(t, plan.WipeRequired[0].Reason, "every autoscaler server is deleted",
		"the user must know that a wipe also replaces the autoscaler servers")

	update, err := provisioner.Update(t.Context(), "fip-cluster", spec, spec.DeepCopy(),
		clusterupdate.UpdateOptions{DryRun: true})
	require.NoError(t, err)
	assert.Equal(t, plan, update, "the update must not find anything the plan left out")
}

// The operator calls Update, with every permission, for any change that DiffConfig reports. A
// server type that differs from the spec must not start that by itself. Update still finds it.
func TestDiffConfig_LeavesServerTypesToUpdate(t *testing.T) {
	t.Parallel()

	server := fipUpdateTestServerWithServers(t, false, &fipUpdateCalls{},
		fipUpdateControlPlaneServerJSON, fipUpdateWorkerServerJSON)
	provisioner := newFloatingIPTestProvisioner(t, v1alpha1.OptionsHetzner{
		ControlPlaneServerType: "cx32",
		WorkerServerType:       "cx32",
	}).WithInfraProvider(newFipUpdateProvider(server.URL))
	running := provisioner.TalosConfigsForTest()
	provisioner.WithNodeConfigFetcherForTest(
		func(_ context.Context, node string) (talosconfig.Provider, error) {
			if node == "203.0.113.20" {
				return running.Worker(), nil
			}

			return running.ControlPlane(), nil
		},
	)

	spec := &v1alpha1.ClusterSpec{ControlPlanes: 1, Workers: 1}

	plan, err := provisioner.DiffConfig(t.Context(), "fip-cluster", spec, spec.DeepCopy())
	require.NoError(t, err)
	assert.Zero(t, plan.TotalChanges(), "%v", changedFields(plan.AllChanges()))

	update, err := provisioner.Update(t.Context(), "fip-cluster", spec, spec.DeepCopy(),
		clusterupdate.UpdateOptions{DryRun: true})
	require.NoError(t, err)
	assert.Equal(t, []string{"provider.hetzner.workerServerType"},
		changedFields(update.RollingRecreate))
	assert.Equal(t, []string{"provider.hetzner.controlPlaneServerType"},
		changedFields(update.RecreateRequired))

	live, err := provisioner.DiffLiveConfig(t.Context(), "fip-cluster", spec, spec.DeepCopy())
	require.NoError(t, err)
	assert.Equal(t, update.RollingRecreate, live.RollingRecreate)
	assert.Equal(t, update.RecreateRequired, live.RecreateRequired)
	assert.Empty(t, live.UnknownBaseline)

	provisioner.WithNodeConfigFetcherForTest(
		func(context.Context, string) (talosconfig.Provider, error) {
			return nil, assert.AnError
		},
	)

	live, err = provisioner.DiffLiveConfig(t.Context(), "fip-cluster", spec, spec.DeepCopy())
	require.NoError(t, err)
	require.Len(t, live.UnknownBaseline, 1)
	assert.Equal(t, "talos.config", live.UnknownBaseline[0].Field)
	assert.Equal(t, clusterupdate.ChangeCategoryUnknown, live.UnknownBaseline[0].Category)
	assert.Equal(t, update.RollingRecreate, live.RollingRecreate)
}
