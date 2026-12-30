package telemetry_test

import (
	"bytes"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/cli/cmd/telemetry"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Use a fresh command for each read so status must reflect the saved choice.
func TestStatusReadsSavedChoice(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("DO_NOT_TRACK", "")

	run := func(args ...string) string {
		t.Helper()

		var out bytes.Buffer

		command := telemetry.NewTelemetryCmd()
		command.SetOut(&out)
		command.SetErr(&out)
		command.SetArgs(append([]string{}, args...))
		require.NoError(t, command.Execute())

		return out.String()
	}

	assert.Contains(t, run(), "What is sent:")
	assert.Contains(t, run("on"), "Telemetry is on")
	assert.Contains(t, run("status"), "you turned it on")
	assert.Contains(t, run("off"), "Telemetry is off")
	assert.Contains(t, run("status"), "you turned it off")
}
