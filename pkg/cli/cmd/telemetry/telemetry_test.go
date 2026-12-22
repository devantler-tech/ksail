package telemetry_test

import (
	"bytes"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/cli/cmd"
	"github.com/devantler-tech/ksail/v7/pkg/cli/experimental"
	"github.com/devantler-tech/ksail/v7/pkg/telemetry"
	"github.com/devantler-tech/ksail/v7/pkg/toolgen"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func execute(t *testing.T, args ...string) (string, error) {
	t.Helper()

	var out bytes.Buffer

	root := cmd.NewRootCmd("dev", "none", "unknown")
	root.SetOut(&out)
	root.SetErr(&out)
	root.SetArgs(append([]string{"telemetry"}, args...))

	err := cmd.Execute(root)

	return out.String(), err
}

func TestTelemetryIsTurnedOnOnlyBehindTheGateAndOffAlways(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("DO_NOT_TRACK", "")

	out, err := execute(t, "status")
	require.NoError(t, err)
	assert.Contains(t, out, "Telemetry is off: you have not turned it on.")
	assert.Contains(t, out, `"stringValue": "cluster.create"`)

	_, err = execute(t, "on")
	require.ErrorIs(t, err, experimental.ErrDisabled)

	out, err = execute(t, "status")
	require.NoError(t, err)
	assert.Contains(t, out, "Telemetry is off")

	out, err = execute(t, "on", "--experimental")
	require.NoError(t, err)
	assert.Contains(t, out, "Telemetry is on: you turned it on. This build sends nothing")

	t.Setenv("DO_NOT_TRACK", "1")

	out, err = execute(t, "status")
	require.NoError(t, err)
	assert.Contains(t, out, "Telemetry is off: DO_NOT_TRACK is set.")

	out, err = execute(t, "off")
	require.NoError(t, err)
	assert.Contains(t, out, "Telemetry is off")
}

func TestAssistantsCannotChangeTelemetry(t *testing.T) {
	t.Parallel()

	root := cmd.NewRootCmd("dev", "none", "unknown")

	for _, tool := range toolgen.GenerateTools(root, toolgen.DefaultOptions()) {
		assert.NotContains(t, tool.Name, "telemetry")
	}
}

func TestRealCommandsAreOperations(t *testing.T) {
	t.Parallel()

	operations := telemetry.Operations(cmd.NewRootCmd("dev", "none", "unknown"))

	assert.Contains(t, operations, "cluster.create")
	assert.Contains(t, operations, "workload.apply")
	assert.NotContains(t, operations, "telemetry.off")

	for _, operation := range operations {
		assert.Regexp(t, `^[a-z0-9-]+(\.[a-z0-9-]+)*$`, operation)
	}
}
