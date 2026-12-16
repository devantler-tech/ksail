package clusterupdate_test

import (
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/clusterupdate"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func inPlaceRescaleChange() clusterupdate.Change {
	return clusterupdate.Change{
		Field:    fieldHetznerCPServerType,
		OldValue: "cx33",
		NewValue: "cx43",
		Category: clusterupdate.ChangeCategoryInPlaceRescale,
		Reason:   clusterupdate.InPlaceRescaleReason("control-plane"),
	}
}

// TestUpdateResult_InPlaceRescaleNeedsNoConfirmation verifies that an in-place
// rescale counts as a change but, unlike a rolling recreate, needs no consent.
func TestUpdateResult_InPlaceRescaleNeedsNoConfirmation(t *testing.T) {
	t.Parallel()

	result := clusterupdate.NewEmptyUpdateResult()
	change := inPlaceRescaleChange()
	result.InPlaceRescale = append(result.InPlaceRescale, change)

	assert.Equal(t, 1, result.TotalChanges())
	assert.True(t, result.HasInPlaceRescale())
	assert.False(t, result.NeedsUserConfirmation())
	assert.False(t, result.HasRollingRecreate())
	assert.Contains(t, result.AllChanges(), change)
	assert.Equal(t, "in-place-rescale", clusterupdate.ChangeCategoryInPlaceRescale.String())
	assert.Contains(t, change.Reason, "resized in place")
}

// TestPrepareUpdate_InPlaceRescaleProceedsWithoutConsent verifies that an
// in-place rescale is applied without --yes, also when nothing else consents.
func TestPrepareUpdate_InPlaceRescaleProceedsWithoutConsent(t *testing.T) {
	t.Parallel()

	diff := clusterupdate.NewEmptyUpdateResult()
	diff.InPlaceRescale = append(diff.InPlaceRescale, inPlaceRescaleChange())

	result, proceed, err := clusterupdate.PrepareUpdate(
		diff, nil, clusterupdate.UpdateOptions{}, errRecreateRequired,
	)

	require.NoError(t, err)
	assert.True(t, proceed)
	require.NotNil(t, result)
	assert.Equal(t, diff.InPlaceRescale, result.InPlaceRescale)
}

// TestPrepareUpdate_InPlaceRescaleDoesNotAuthorizeRollingRecreate verifies that
// a rescale riding along with a rolling recreate does not lift the rolling
// recreate's consent gate.
func TestPrepareUpdate_InPlaceRescaleDoesNotAuthorizeRollingRecreate(t *testing.T) {
	t.Parallel()

	diff := clusterupdate.NewEmptyUpdateResult()
	diff.InPlaceRescale = append(diff.InPlaceRescale, inPlaceRescaleChange())
	diff.RollingRecreate = append(diff.RollingRecreate, clusterupdate.Change{
		Field:    "provider.hetzner.workerServerType",
		Category: clusterupdate.ChangeCategoryRollingRecreate,
	})

	_, proceed, err := clusterupdate.PrepareUpdate(
		diff, nil, clusterupdate.UpdateOptions{}, errRecreateRequired,
	)

	require.ErrorIs(t, err, clusterupdate.ErrRollingRecreateRequired)
	assert.False(t, proceed)
}
