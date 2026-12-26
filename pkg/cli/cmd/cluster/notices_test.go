package cluster_test

import (
	"bytes"
	"strings"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/cli/cmd/cluster"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/clusterupdate"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const otherNodes = "the cluster has other nodes"

// noticeOnly returns a diff whose only difference is one that KSail cannot apply, and a command that
// writes in the given format.
func noticeOnly(
	format string,
) (*clusterupdate.UpdateResult, *cobra.Command, *bytes.Buffer, *bytes.Buffer) {
	diff := clusterupdate.NewEmptyUpdateResult()
	diff.Notices = []string{otherNodes}

	var out, errOut bytes.Buffer

	cmd := &cobra.Command{}
	cmd.SetOut(&out)
	cmd.SetErr(&errOut)
	cmd.Flags().String("output", format, "")

	return diff, cmd, &out, &errOut
}

// A difference that KSail cannot apply must not read as a clean cluster.
func TestUpdateShowsNotices(t *testing.T) {
	t.Parallel()

	diff, cmd, out, errOut := noticeOnly("text")
	cluster.ExportDisplayChangesSummary(cmd, diff)
	cluster.ExportReportNoApplicableChanges(cmd, diff)

	assert.Contains(t, errOut.String(), otherNodes)
	assert.Contains(t, out.String(), "No changes applied")
	assert.NotContains(t, out.String(), "No changes detected")
}

// The JSON result holds the notice, and a dry run adds no second document.
func TestUpdateShowsNoticesInJSON(t *testing.T) {
	t.Parallel()

	diff, cmd, out, _ := noticeOnly("json")
	cluster.ExportDisplayChangesSummary(cmd, diff)
	require.NoError(t, cluster.ExportReportDryRun(cmd, diff))

	assert.Equal(t, 1, strings.Count(out.String(), otherNodes))
	assert.Equal(t, 1, strings.Count(out.String(), "totalChanges"))
}

func TestDiffShowsNotices(t *testing.T) {
	t.Parallel()

	for _, format := range []string{"text", "json"} {
		t.Run(format, func(t *testing.T) {
			t.Parallel()

			diff, cmd, out, errOut := noticeOnly(format)
			err := cluster.ExportReportDrift(cmd, diff, true)

			var drift *cluster.DriftExitError

			require.ErrorAs(t, err, &drift)
			assert.Contains(t, errOut.String(), otherNodes)
			assert.NotContains(t, out.String(), "No configuration drift detected")
			assert.Equal(t, format == "json", strings.Contains(out.String(), otherNodes))
		})
	}
}
