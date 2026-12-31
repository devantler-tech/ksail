package talosprovisioner

import (
	"context"
	"io"
	"testing"

	talosconfigmanager "github.com/devantler-tech/ksail/v7/pkg/fsutil/configmanager/talos"
	talosconfig "github.com/siderolabs/talos/pkg/machinery/config"
	"github.com/siderolabs/talos/pkg/machinery/config/types/v1alpha1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestDetectWorkerMachineConfigDriftChecksEveryWorker covers a setting that only an
// older worker still holds: its patch file is gone, and newer workers never had it.
// The first worker being clean or unreadable must not hide that (#9249).
func TestDetectWorkerMachineConfigDriftChecksEveryWorker(t *testing.T) {
	t.Parallel()

	configs, err := talosconfigmanager.NewDefaultConfigsWithPatches(nil)
	require.NoError(t, err)

	older, err := configs.Worker().PatchV1Alpha1(func(config *v1alpha1.Config) error {
		//nolint:staticcheck // The deprecated field is what an older node can still hold.
		config.MachineConfig.MachineSysctls = map[string]string{"net.core.rmem_max": "1"}

		return nil
	})
	require.NoError(t, err)

	nodes := []nodeWithRole{
		{IP: "10.0.0.2", Role: RoleControlPlane},
		{IP: "10.0.0.3", Role: RoleWorker},
		{IP: "10.0.0.4", Role: RoleWorker},
		{IP: "10.0.0.5", Role: RoleWorker},
	}

	prov := NewProvisioner(configs, nil)
	prov.logWriter = io.Discard

	last := configs.Worker()
	prov.nodeConfigFetcher = func(_ context.Context, nodeIP string) (talosconfig.Provider, error) {
		switch nodeIP {
		case "10.0.0.4":
			return nil, errRollRead
		case "10.0.0.5":
			return last, nil
		default:
			return configs.Worker(), nil
		}
	}

	changes, err := prov.detectWorkerMachineConfigDrift(t.Context(), nodes, configs.ControlPlane())
	require.NoError(t, err)
	assert.Empty(t, changes)

	last = older

	changes, err = prov.detectWorkerMachineConfigDrift(t.Context(), nodes, configs.ControlPlane())
	require.NoError(t, err)
	assert.Len(t, changes, 1)
}
