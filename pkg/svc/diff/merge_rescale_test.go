package diff_test

import (
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/svc/diff"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/clusterupdate"
	"github.com/stretchr/testify/assert"
)

const rescaleField = "provider.hetzner.controlPlaneServerType"

func rescaleOf() clusterupdate.Change {
	return clusterupdate.Change{
		Field:    rescaleField,
		OldValue: "cx33",
		NewValue: "cx43",
		Category: clusterupdate.ChangeCategoryInPlaceRescale,
	}
}

// TestMergeProvisionerDiff_RescaleRefinesRollingRecreate verifies that the
// provisioner's proof that a server-type change keeps every disk turns the
// Engine's count-based rolling recreate of that field into an in-place rescale.
func TestMergeProvisionerDiff_RescaleRefinesRollingRecreate(t *testing.T) {
	t.Parallel()

	main := clusterupdate.NewEmptyUpdateResult()
	main.RollingRecreate = append(main.RollingRecreate,
		clusterupdate.Change{
			Field: rescaleField, Category: clusterupdate.ChangeCategoryRollingRecreate,
		},
		clusterupdate.Change{
			Field:    "provider.hetzner.workerServerType",
			Category: clusterupdate.ChangeCategoryRollingRecreate,
		},
	)

	provisioner := clusterupdate.NewEmptyUpdateResult()
	provisioner.InPlaceRescale = append(provisioner.InPlaceRescale, rescaleOf())

	diff.MergeProvisionerDiff(main, provisioner)

	assert.Equal(t, []clusterupdate.Change{rescaleOf()}, main.InPlaceRescale)
	assert.Len(t, main.RollingRecreate, 1, "only the refined field leaves the rolling list")
	assert.Equal(t, "provider.hetzner.workerServerType", main.RollingRecreate[0].Field)
	assert.True(t, main.NeedsUserConfirmation(), "the worker roll still needs consent")
}

// TestMergeProvisionerDiff_RescaleNeverOverridesRecreate verifies that a field
// the Engine classified as needing a recreate keeps that category.
func TestMergeProvisionerDiff_RescaleNeverOverridesRecreate(t *testing.T) {
	t.Parallel()

	main := clusterupdate.NewEmptyUpdateResult()
	main.RecreateRequired = append(main.RecreateRequired, clusterupdate.Change{
		Field:    "cluster." + rescaleField,
		Category: clusterupdate.ChangeCategoryRecreateRequired,
	})

	provisioner := clusterupdate.NewEmptyUpdateResult()
	provisioner.InPlaceRescale = append(provisioner.InPlaceRescale, rescaleOf())

	diff.MergeProvisionerDiff(main, provisioner)

	assert.Empty(t, main.InPlaceRescale)
	assert.Len(t, main.RecreateRequired, 1)
}

// TestMergeProvisionerDiff_AppendsNewRescale verifies that a rescale the Engine
// did not report is added.
func TestMergeProvisionerDiff_AppendsNewRescale(t *testing.T) {
	t.Parallel()

	main := clusterupdate.NewEmptyUpdateResult()
	provisioner := clusterupdate.NewEmptyUpdateResult()
	provisioner.InPlaceRescale = append(provisioner.InPlaceRescale, rescaleOf())

	diff.MergeProvisionerDiff(main, provisioner)

	assert.Equal(t, 1, main.TotalChanges())
	assert.True(t, main.HasInPlaceRescale())
	assert.False(t, main.NeedsUserConfirmation())
}
