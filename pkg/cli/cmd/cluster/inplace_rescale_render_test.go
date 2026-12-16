package cluster_test

import (
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/cli/cmd/cluster"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/clusterupdate"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func inPlaceRescaleDiff() *clusterupdate.UpdateResult {
	diff := clusterupdate.NewEmptyUpdateResult()
	diff.InPlaceRescale = append(diff.InPlaceRescale, clusterupdate.Change{
		Field:    testFieldHetznerCPServerType,
		OldValue: "cx33",
		NewValue: "cx43",
		Category: clusterupdate.ChangeCategoryInPlaceRescale,
		Reason:   clusterupdate.InPlaceRescaleReason("control-plane"),
	})

	return diff
}

// TestDiffToJSON_InPlaceRescale verifies the JSON plan names an in-place rescale
// as such and does not ask for confirmation.
func TestDiffToJSON_InPlaceRescale(t *testing.T) {
	t.Parallel()

	out := cluster.ExportDiffToJSON(inPlaceRescaleDiff())

	assert.Equal(t, 1, out.TotalChanges)
	require.Len(t, out.InPlaceRescale, 1)
	assert.Equal(t, "in-place-rescale", out.InPlaceRescale[0].Category)
	assert.Equal(t, "cx43", out.InPlaceRescale[0].NewValue)
	assert.Empty(t, out.RollingRecreate)
	assert.False(t, out.RequiresConfirmation)
}

// TestFormatDiffTable_InPlaceRescale verifies the plan table names an in-place
// rescale as one.
func TestFormatDiffTable_InPlaceRescale(t *testing.T) {
	t.Parallel()

	got := cluster.ExportFormatDiffTable(inPlaceRescaleDiff(), 1)

	assert.Contains(t, got, "🔵")
	assert.Contains(t, got, "cx43")
	assert.Contains(t, got, "in-place-rescale")
}
