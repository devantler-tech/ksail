package cluster_test

import (
	"bytes"
	"os"
	"syscall"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/cli/cmd/cluster"
	"github.com/stretchr/testify/assert"
)

func TestReportStoppedCreate(t *testing.T) {
	t.Parallel()

	for name, test := range map[string]struct {
		signal os.Signal
		code   int
	}{
		"Ctrl+C":    {signal: os.Interrupt, code: 130},
		"terminate": {signal: syscall.SIGTERM, code: 143},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			signals := make(chan os.Signal, 1)
			signals <- test.signal

			var (
				out  bytes.Buffer
				code int
			)

			cluster.ExportReportStoppedCreate(
				&out,
				"demo",
				signals,
				nil,
				func(exitCode int) { code = exitCode },
			)

			assert.Equal(t, test.code, code)
			assert.Contains(t, out.String(), `stopped before cluster "demo" was finished`)
			assert.Contains(t, out.String(), "ksail cluster delete")
		})
	}
}

func TestReportStoppedCreateStaysQuietWhenTheCreationEnds(t *testing.T) {
	t.Parallel()

	done := make(chan struct{})
	close(done)

	var out bytes.Buffer

	cluster.ExportReportStoppedCreate(
		&out,
		"demo",
		nil,
		done,
		func(int) { t.Error("KSail must not exit") },
	)

	assert.Empty(t, out.String())
}
