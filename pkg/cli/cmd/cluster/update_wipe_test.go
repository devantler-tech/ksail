package cluster_test

import (
	"bytes"
	"strings"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/devantler-tech/ksail/v7/pkg/cli/cmd/cluster"
	"github.com/devantler-tech/ksail/v7/pkg/cli/setup/localregistry"
	"github.com/devantler-tech/ksail/v7/pkg/cli/ui/confirm"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/clusterupdate"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func wipeDiff() *clusterupdate.UpdateResult {
	return &clusterupdate.UpdateResult{
		WipeRequired: []clusterupdate.Change{{
			Field:    "machine.systemDiskEncryption.ephemeral",
			OldValue: "none",
			NewValue: "luks2",
			Category: clusterupdate.ChangeCategoryWipeRequired,
			Reason:   "EPHEMERAL partition encryption change requires partition wipe",
		}},
	}
}

// A wipe that is the only change is refused without --force-drain, before anything is
// applied. It must never be reported as "No changes detected".
func TestApplyOrReportChanges_RefusesWipeWithoutForceDrain(t *testing.T) {
	t.Parallel()

	var out bytes.Buffer

	cmd := &cobra.Command{}
	cmd.SetContext(t.Context())
	cmd.SetOut(&out)
	cmd.SetErr(&out)

	updater := &fakeUpdater{}
	err := cluster.ExportApplyOrReportChanges(
		cmd, &localregistry.Context{ClusterCfg: &v1alpha1.Cluster{}}, "wipe-cluster",
		updater, &v1alpha1.ClusterSpec{}, wipeDiff(),
	)

	require.ErrorIs(t, err, clusterupdate.ErrWipeRequired)
	require.ErrorContains(t, err, "--force-drain")
	assert.Zero(t, updater.calls)
	assert.NotContains(t, out.String(), "No changes detected")
}

//nolint:paralleltest // Replaces the process-wide terminal check and stdin.
func TestConfirmDisruptiveChanges_AsksBeforeWipe(t *testing.T) {
	restoreTTY := confirm.SetTTYCheckerForTests(func() bool { return true })
	defer restoreTTY()

	restoreStdin := confirm.SetStdinReaderForTests(strings.NewReader("no\n"))
	defer restoreStdin()

	var out bytes.Buffer

	cmd := &cobra.Command{}
	cmd.SetOut(&out)
	cmd.SetErr(&out)

	_, proceed, err := cluster.ExportConfirmDisruptiveChanges(cmd, wipeDiff(), false)

	require.NoError(t, err)
	assert.False(t, proceed)
	assert.Contains(t, out.String(), "machine.systemDiskEncryption.ephemeral")
}

// The update gets the plan the user saw, so it can refuse a disruption that is not in it.
func TestApplyInPlaceChanges_PassesThePlanToTheUpdate(t *testing.T) {
	t.Parallel()

	cmd := &cobra.Command{}
	cmd.SetContext(t.Context())
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetErr(&bytes.Buffer{})

	plan := wipeDiff()
	updater := &fakeUpdater{err: clusterupdate.ErrUnplannedDisruption}
	err := cluster.ExportApplyInPlaceChanges(cmd, updater, "wipe-cluster", &v1alpha1.ClusterSpec{},
		&localregistry.Context{ClusterCfg: &v1alpha1.Cluster{}}, plan, nil, true, false)

	require.ErrorIs(t, err, clusterupdate.ErrUnplannedDisruption)
	assert.Same(t, plan, updater.opts.Planned)
}
