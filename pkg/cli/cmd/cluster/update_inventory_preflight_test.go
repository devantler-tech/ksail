package cluster_test

import (
	"context"
	"errors"
	"io"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/devantler-tech/ksail/v7/pkg/cli/cmd/cluster"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/clusterupdate"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type inventoryFailureUpgrader struct {
	updatableUpgraderFake

	inventoryErr error
}

var errFixtureNodeInventoryUnknownRole = errors.New("fixture inventory has an unknown role")

func (f *inventoryFailureUpgrader) GetCurrentConfig(context.Context, string) (
	*v1alpha1.ClusterSpec, *v1alpha1.ProviderSpec, error,
) {
	return nil, nil, f.inventoryErr
}

func TestUpdateRejectsUnknownInventoryBeforeVersionMutation(t *testing.T) {
	t.Parallel()

	provisioner := &inventoryFailureUpgrader{
		inventoryErr: errFixtureNodeInventoryUnknownRole,
	}
	provisioner.current = clusterupdate.VersionInfo{DistributionVersion: "v1.12.0"}
	provisioner.distributionPin = "v1.13.0"

	cmd := &cobra.Command{Use: "update"}
	cmd.SetContext(t.Context())
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	cmd.Flags().String("output", "text", "")

	cfg := &v1alpha1.Cluster{}
	cfg.Spec.Cluster.Distribution = v1alpha1.DistributionTalos

	err := cluster.ExportRunVerifiedUpdate(cmd, cfg, provisioner, false)
	require.ErrorIs(t, err, errFixtureNodeInventoryUnknownRole)
	assert.Empty(t, provisioner.upgrades, "capacity rejection must precede every version mutation")
}

// TestUpdateReadsBaselineAgainOnlyAfterVersionChange pins that the live
// configuration, which is slow to read on a large remote cluster, is read once
// when versions already match and again after anything may have changed them.
func TestUpdateReadsBaselineAgainOnlyAfterVersionChange(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		pin          string
		dryRun       bool
		imageChanged bool
		wantUpgrades int
		wantReads    int
	}{
		"versions match":            {pin: "v1.12.0", wantReads: 1},
		"dry run of an upgrade":     {pin: "v1.13.0", dryRun: true, wantReads: 1},
		"upgraded to a new version": {pin: "v1.13.0", wantUpgrades: 1, wantReads: 2},
		"new image, same version": {
			pin: "v1.12.0", imageChanged: true, wantUpgrades: 1, wantReads: 2,
		},
	}

	for name, testCase := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			provisioner := &updatableUpgraderFake{imageChanged: testCase.imageChanged}
			provisioner.current = clusterupdate.VersionInfo{DistributionVersion: "v1.12.0"}
			provisioner.distributionPin = testCase.pin

			cmd := &cobra.Command{Use: "update"}
			cmd.SetContext(t.Context())
			cmd.SetOut(io.Discard)
			cmd.SetErr(io.Discard)
			cmd.Flags().String("output", "text", "")

			cfg := &v1alpha1.Cluster{}
			cfg.Spec.Cluster.Distribution = v1alpha1.DistributionVanilla
			cfg.Spec.Cluster.Provider = v1alpha1.ProviderDocker

			err := cluster.ExportRunVerifiedUpdate(cmd, cfg, provisioner, testCase.dryRun)
			require.NoError(t, err)
			assert.Len(t, provisioner.upgrades, testCase.wantUpgrades)
			assert.Equal(t, testCase.wantReads, provisioner.reads)
		})
	}
}
