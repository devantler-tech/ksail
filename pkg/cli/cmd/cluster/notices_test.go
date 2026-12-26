package cluster_test

import (
	"bytes"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/cli/cmd/cluster"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/clusterupdate"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A difference that KSail cannot apply must not read as a clean cluster.
func TestNoticesAreNotReportedAsNoChanges(t *testing.T) {
	t.Parallel()

	diff := clusterupdate.NewEmptyUpdateResult()
	diff.Notices = []string{"the cluster has other nodes"}

	command := func() (*cobra.Command, *bytes.Buffer, *bytes.Buffer) {
		var out, errOut bytes.Buffer

		cmd := &cobra.Command{}
		cmd.SetOut(&out)
		cmd.SetErr(&errOut)

		return cmd, &out, &errOut
	}

	t.Run("update", func(t *testing.T) {
		t.Parallel()

		cmd, out, errOut := command()
		cluster.ExportDisplayChangesSummary(cmd, diff)
		cluster.ExportReportNoApplicableChanges(cmd, diff)

		assert.Contains(t, errOut.String(), "the cluster has other nodes")
		assert.Contains(t, out.String(), "No changes applied")
		assert.NotContains(t, out.String(), "No changes detected")
	})

	t.Run("json", func(t *testing.T) {
		t.Parallel()

		cmd, out, errOut := command()
		cmd.Flags().String("output", "json", "")

		require.NoError(t, cluster.ExportReportDrift(cmd, diff, false))
		assert.Contains(t, errOut.String(), "the cluster has other nodes")
		assert.Contains(t, out.String(), "the cluster has other nodes")
	})

	t.Run("diff", func(t *testing.T) {
		t.Parallel()

		cmd, out, errOut := command()
		err := cluster.ExportReportDrift(cmd, diff, true)

		var drift *cluster.DriftExitError

		require.ErrorAs(t, err, &drift)
		assert.Contains(t, errOut.String(), "the cluster has other nodes")
		assert.NotContains(t, out.String(), "No configuration drift detected")
	})
}
