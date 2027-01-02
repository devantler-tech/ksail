package talosprovisioner

import (
	"testing"

	"github.com/cosi-project/runtime/pkg/state"
	"github.com/cosi-project/runtime/pkg/state/impl/inmem"
	talosruntime "github.com/siderolabs/talos/pkg/machinery/resources/runtime"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestTalosRestartReadyRequiresNewReadyBoot(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	nodeState := state.WrapCore(inmem.NewState())
	machineStatus := talosruntime.NewMachineStatus()
	machineStatus.TypedSpec().Stage = talosruntime.MachineStageRunning
	machineStatus.TypedSpec().Status.Ready = true
	require.NoError(t, nodeState.Create(ctx, machineStatus))
	assert.False(t, talosRestartReady(ctx, nodeState, "previous-boot", "previous-boot"))

	machineStatus.TypedSpec().Stage = talosruntime.MachineStageBooting
	machineStatus.TypedSpec().Status.Ready = false
	require.NoError(t, nodeState.Update(ctx, machineStatus))
	assert.False(t, talosRestartReady(ctx, nodeState, "previous-boot", "new-boot"))

	machineStatus.TypedSpec().Stage = talosruntime.MachineStageRunning
	machineStatus.TypedSpec().Status.Ready = true
	require.NoError(t, nodeState.Update(ctx, machineStatus))
	assert.True(t, talosRestartReady(ctx, nodeState, "previous-boot", "new-boot"))
}
