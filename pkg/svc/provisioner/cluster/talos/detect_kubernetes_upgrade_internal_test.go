package talosprovisioner

import (
	"context"
	"io"
	"testing"

	talosconfigmanager "github.com/devantler-tech/ksail/v7/pkg/fsutil/configmanager/talos"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/clusterupdate"
	talosconfig "github.com/siderolabs/talos/pkg/machinery/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// roleConfig is the config that a node of the role runs.
func roleConfig(configs *talosconfigmanager.Configs, role string) talosconfig.Provider {
	if role == RoleWorker {
		return configs.Worker()
	}

	return configs.ControlPlane()
}

// TestDriftSaysWhatAPinnedKubernetesUpgradeLeaves compares real Talos configs. The upgrade to
// the pinned version changes the images, and a patch changes something else (#9229).
func TestDriftSaysWhatAPinnedKubernetesUpgradeLeaves(t *testing.T) {
	t.Parallel()

	const setting = "machine.sysctls"

	current, err := talosconfigmanager.NewDefaultConfigsWithPatches(nil)
	require.NoError(t, err)

	patched, err := talosconfigmanager.NewDefaultConfigsWithPatches(
		[]talosconfigmanager.Patch{{
			Path: "cluster/test.yaml", Scope: talosconfigmanager.PatchScopeCluster,
			Content: []byte("machine:\n  sysctls:\n    net.core.rmem_max: \"1\"\n"),
		}},
	)
	require.NoError(t, err)

	older, err := current.WithKubernetesVersion("1.36.0")
	require.NoError(t, err)
	require.NotEqual(t, older.KubernetesVersion(), current.KubernetesVersion())

	pin := &Options{KubernetesVersion: current.KubernetesVersion()}

	for _, role := range []string{RoleControlPlane, RoleWorker} {
		detect := func(
			desired, live *talosconfigmanager.Configs, options *Options,
		) []clusterupdate.Change {
			prov := NewProvisioner(desired, options)
			prov.logWriter = io.Discard

			changes, detectErr := prov.detectRoleMachineConfigDrift(
				roleConfig(live, role), live.ControlPlane(), role,
			)
			require.NoError(t, detectErr)

			return changes
		}

		upgrade := detect(current, older, pin)
		require.Len(t, upgrade, 1, role)
		require.NotNil(t, upgrade[0].SettingsAfterKubernetesUpgrade, role)
		assert.Empty(t, *upgrade[0].SettingsAfterKubernetesUpgrade, role)

		both := detect(patched, older, pin)
		require.Len(t, both, 1, role)
		require.NotNil(t, both[0].SettingsAfterKubernetesUpgrade, role)
		require.Len(t, *both[0].SettingsAfterKubernetesUpgrade, 1, role)
		assert.Contains(t, (*both[0].SettingsAfterKubernetesUpgrade)[0], setting, role)
		assert.Greater(t, len(*both[0].ChangedSettings), 1, role)

		patch := detect(patched, current, pin)
		require.Len(t, patch, 1, role)
		assert.Nil(t, patch[0].SettingsAfterKubernetesUpgrade, role)

		assert.Empty(t, detect(current, older, nil), role)
	}
}

// TestKubernetesUpgradeDoesNotHideAnotherDrift covers servers that all wait for the pinned
// version, of which only the last one also misses a patch.
func TestKubernetesUpgradeDoesNotHideAnotherDrift(t *testing.T) {
	t.Parallel()

	current, err := talosconfigmanager.NewDefaultConfigsWithPatches(
		[]talosconfigmanager.Patch{{
			Path: "cluster/test.yaml", Scope: talosconfigmanager.PatchScopeCluster,
			Content: []byte("machine:\n  sysctls:\n    net.core.rmem_max: \"1\"\n"),
		}},
	)
	require.NoError(t, err)

	older, err := current.WithKubernetesVersion("1.36.0")
	require.NoError(t, err)

	unpatched, err := talosconfigmanager.NewDefaultConfigsWithPatches(nil)
	require.NoError(t, err)

	unpatched, err = unpatched.WithKubernetesVersion("1.36.0")
	require.NoError(t, err)

	prov := NewProvisioner(current, &Options{KubernetesVersion: current.KubernetesVersion()})
	prov.logWriter = io.Discard

	nodes := []nodeWithRole{
		{IP: "10.0.0.2", Role: RoleControlPlane},
		{IP: "10.0.0.3", Role: RoleControlPlane},
		{IP: "10.0.0.4", Role: RoleControlPlane},
	}
	last := older.ControlPlane()
	prov.nodeConfigFetcher = func(_ context.Context, nodeIP string) (talosconfig.Provider, error) {
		if nodeIP == "10.0.0.4" {
			return last, nil
		}

		return older.ControlPlane(), nil
	}

	changes, err := prov.detectControlPlaneConfigDrift(t.Context(), nodes, older.ControlPlane())
	require.NoError(t, err)
	require.Len(t, changes, 1)
	assert.True(t, onlyKubernetesUpgrade(changes))

	last = unpatched.ControlPlane()

	changes, err = prov.detectControlPlaneConfigDrift(t.Context(), nodes, older.ControlPlane())
	require.NoError(t, err)
	require.Len(t, changes, 1)
	assert.False(t, onlyKubernetesUpgrade(changes))
}
