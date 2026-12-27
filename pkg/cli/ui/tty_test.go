package ui_test

import (
	"os"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/cli/ui"
	"github.com/stretchr/testify/require"
)

//nolint:paralleltest // Replaces process-wide os.Stdin.
func TestStdinIsTTY_DevNull(t *testing.T) {
	devNull, err := os.Open(os.DevNull)
	require.NoError(t, err)

	t.Cleanup(func() {
		_ = devNull.Close()
	})

	originalStdin := os.Stdin
	os.Stdin = devNull

	t.Cleanup(func() {
		os.Stdin = originalStdin
	})

	require.False(t, ui.StdinIsTTY())
}

//nolint:paralleltest // Replaces process-wide os.Stdin.
func TestStdinIsTTY_Pipe(t *testing.T) {
	pipeReader, pipeWriter, err := os.Pipe()
	require.NoError(t, err)

	t.Cleanup(func() {
		_ = pipeReader.Close()
		_ = pipeWriter.Close()
	})

	originalStdin := os.Stdin
	os.Stdin = pipeReader

	t.Cleanup(func() {
		os.Stdin = originalStdin
	})

	require.False(t, ui.StdinIsTTY())
}

//nolint:paralleltest // Replaces process-wide os.Stdin.
func TestStdinIsTTY_NilStdin(t *testing.T) {
	originalStdin := os.Stdin
	os.Stdin = nil

	t.Cleanup(func() {
		os.Stdin = originalStdin
	})

	require.False(t, ui.StdinIsTTY())
}

//nolint:paralleltest // Replaces process-wide os.Stdin.
func TestStdinIsCharDevice_DevNull(t *testing.T) {
	devNull, err := os.Open(os.DevNull)
	require.NoError(t, err)

	t.Cleanup(func() {
		_ = devNull.Close()
	})

	originalStdin := os.Stdin
	os.Stdin = devNull

	t.Cleanup(func() {
		os.Stdin = originalStdin
	})

	require.True(t, ui.StdinIsCharDevice())
}

//nolint:paralleltest // Replaces process-wide os.Stdin.
func TestStdinIsCharDevice_Pipe(t *testing.T) {
	pipeReader, pipeWriter, err := os.Pipe()
	require.NoError(t, err)

	t.Cleanup(func() {
		_ = pipeReader.Close()
		_ = pipeWriter.Close()
	})

	originalStdin := os.Stdin
	os.Stdin = pipeReader

	t.Cleanup(func() {
		os.Stdin = originalStdin
	})

	require.False(t, ui.StdinIsCharDevice())
}

//nolint:paralleltest // Replaces process-wide os.Stdin.
func TestStdinIsCharDevice_NilStdin(t *testing.T) {
	originalStdin := os.Stdin
	os.Stdin = nil

	t.Cleanup(func() {
		os.Stdin = originalStdin
	})

	require.False(t, ui.StdinIsCharDevice())
}

//nolint:paralleltest // Replaces process-wide os.Stdin.
func TestStdinIsCharDevice_ClosedStdin(t *testing.T) {
	devNull, err := os.Open(os.DevNull)
	require.NoError(t, err)
	require.NoError(t, devNull.Close())

	originalStdin := os.Stdin
	os.Stdin = devNull

	t.Cleanup(func() {
		os.Stdin = originalStdin
	})

	require.False(t, ui.StdinIsCharDevice())
}

//nolint:paralleltest // Modifies process-wide TTY checker override.
func TestStdinIsCharDevice_Override(t *testing.T) {
	t.Cleanup(ui.SetTTYCheckerForTests(func() bool { return true }))
	require.True(t, ui.StdinIsCharDevice())

	t.Cleanup(ui.SetTTYCheckerForTests(func() bool { return false }))
	require.False(t, ui.StdinIsCharDevice())
}
