package cluster_test

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/devantler-tech/ksail/v7/pkg/cli/cmd/cluster"
	"github.com/devantler-tech/ksail/v7/pkg/cli/setup/localregistry"
	clusterprovisioner "github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster"
	"github.com/devantler-tech/ksail/v7/pkg/svc/state"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	replacedClusterName = "dev"
	replacedClusterTTL  = 2 * time.Second
	saysReplaced        = "was deleted or replaced after this command created it"
)

// deleteRecorder is a provisioner, and the factory that returns it, that notes what is deleted.
type deleteRecorder struct {
	fakeProvisioner

	deleted []string
}

func (r *deleteRecorder) Delete(_ context.Context, name string) error {
	r.deleted = append(r.deleted, name)

	return nil
}

func (r *deleteRecorder) Create(
	context.Context,
	*v1alpha1.Cluster,
) (clusterprovisioner.Provisioner, any, error) {
	return deleteRecorderProvisioner{r}, nil, nil
}

// deleteRecorderProvisioner is the provisioner half: a factory and a provisioner both have Create.
type deleteRecorderProvisioner struct{ *deleteRecorder }

func (deleteRecorderProvisioner) Create(context.Context, string) error { return nil }

// ttlCommand returns a create command that waits for replacedClusterTTL, and its output.
func ttlCommand(t *testing.T) (*cobra.Command, *bytes.Buffer) {
	t.Helper()

	cmd := &cobra.Command{Use: "create"}
	cmd.Flags().String("ttl", "", "")
	require.NoError(t, cmd.Flags().Set("ttl", replacedClusterTTL.String()))

	output := &bytes.Buffer{}
	cmd.SetOut(output)
	cmd.SetErr(output)
	cmd.SetContext(t.Context())

	return cmd, output
}

// TestTTLDeletesOnlyTheClusterItCreated covers #9358: the timer of a deleted cluster also deleted a
// newer cluster of the same name.
//
//nolint:paralleltest // mutates HOME and shared test hooks.
func TestTTLDeletesOnlyTheClusterItCreated(t *testing.T) {
	distributions := map[v1alpha1.Distribution]v1alpha1.Provider{
		v1alpha1.DistributionVanilla:  v1alpha1.ProviderDocker,
		v1alpha1.DistributionK3s:      v1alpha1.ProviderDocker,
		v1alpha1.DistributionTalos:    v1alpha1.ProviderHetzner,
		v1alpha1.DistributionVCluster: v1alpha1.ProviderDocker,
		v1alpha1.DistributionKWOK:     v1alpha1.ProviderDocker,
	}

	for distribution, provider := range distributions {
		t.Run(string(distribution)+" replaced", func(t *testing.T) {
			deleted, output, err := waitWhile(t, distribution, provider, func() {
				require.NoError(t, state.DeleteClusterState(replacedClusterName))
				require.NoError(t, state.SaveClusterTTL(replacedClusterName, 3*time.Hour))
			})
			require.NoError(t, err)
			assert.Empty(t, deleted, "the newer cluster must be left alone")
			assert.Contains(t, output, saysReplaced)

			ttl, err := state.LoadClusterTTL(replacedClusterName)
			require.NoError(t, err)
			assert.Equal(t, "3h0m0s", ttl.Duration, "the newer cluster keeps its own TTL")
		})
	}
}

// TestTTLChecksTheRecordedCluster covers what else the timer can find when its time is up (#9358).
//
//nolint:paralleltest // mutates HOME and shared test hooks.
func TestTTLChecksTheRecordedCluster(t *testing.T) {
	vanilla, docker := v1alpha1.DistributionVanilla, v1alpha1.ProviderDocker

	t.Run("deleted, or replaced by one without a TTL", func(t *testing.T) {
		deleted, output, err := waitWhile(t, vanilla, docker, func() {
			require.NoError(t, state.DeleteClusterState(replacedClusterName))
		})
		require.NoError(t, err)
		assert.Empty(t, deleted)
		assert.Contains(t, output, saysReplaced)
	})

	t.Run("unreadable TTL", func(t *testing.T) {
		deleted, _, err := waitWhile(t, vanilla, docker, func() {
			home, homeErr := os.UserHomeDir()
			require.NoError(t, homeErr)
			require.NoError(t, os.WriteFile(
				filepath.Join(home, ".ksail", "clusters", replacedClusterName, "ttl.json"),
				[]byte("{"), 0o600,
			))
		})
		require.ErrorContains(t, err, "still the cluster this command created")
		assert.Empty(t, deleted)
	})

	t.Run("still the same cluster", func(t *testing.T) {
		deleted, output, err := waitWhile(t, vanilla, docker, func() {})
		require.NoError(t, err)
		assert.Equal(t, []string{replacedClusterName}, deleted)
		assert.Contains(t, output, "auto-destroyed after TTL expiry")
	})
}

// waitWhile runs the wait of `create --ttl` and calls during once the TTL is recorded. It returns
// the names of the clusters deleted when the time was up, the output and the command's error.
func waitWhile(
	t *testing.T,
	distribution v1alpha1.Distribution,
	provider v1alpha1.Provider,
	during func(),
) ([]string, string, error) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())

	recorder := &deleteRecorder{}
	t.Cleanup(cluster.SetProvisionerFactoryForTests(recorder))

	clusterCfg := &v1alpha1.Cluster{}
	clusterCfg.Spec.Cluster.Distribution = distribution
	clusterCfg.Spec.Cluster.Provider = provider

	cmd, output := ttlCommand(t)
	// Recording must finish before the timer starts. Replace the cluster at
	// that boundary, then fire the timer through the usual select.
	started := false
	expire := func(ttl time.Duration) *time.Timer {
		require.Equal(t, replacedClusterTTL, ttl)

		record, err := state.LoadClusterTTL(replacedClusterName)
		require.NoError(t, err)
		require.Equal(t, ttl.String(), record.Duration)

		started = true

		during()

		return time.NewTimer(0)
	}

	err := cluster.ExportWaitForTTLWithTimer(cmd, replacedClusterName, clusterCfg, expire)

	require.True(t, started)

	return recorder.deleted, output.String(), err
}

// TestTTLNotRecordedLeavesTheClusterRunning proves that a TTL which cannot be recorded never ends in
// a deletion by name alone (#9358).
func TestTTLNotRecordedLeavesTheClusterRunning(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	require.NoError(t, os.WriteFile(filepath.Join(home, ".ksail"), nil, 0o600))

	recorder := &deleteRecorder{}
	t.Cleanup(cluster.SetProvisionerFactoryForTests(recorder))

	cmd, output := ttlCommand(t)

	require.NoError(
		t, cluster.ExportMaybeWaitForTTL(cmd, replacedClusterName, &v1alpha1.Cluster{}),
	)
	assert.Empty(t, recorder.deleted)
	assert.Contains(t, output.String(), "will not be auto-destroyed")
}

// earlierTTLCase is a creation while an earlier cluster of the same name has a recorded TTL.
type earlierTTLCase struct {
	distribution v1alpha1.Distribution
	lookUp       fakeFactory
	created      bool
	wantDuring   error
	wantAfter    error
}

// TestCreateDropsTheTTLOfAnEarlierCluster proves that the TTL of a cluster removed without KSail is
// not taken for the new cluster's (#9358), and that an existing cluster keeps its TTL while the
// creation runs, when it fails, and when KWOK only starts the cluster again.
func TestCreateDropsTheTTLOfAnEarlierCluster(t *testing.T) {
	tests := map[string]earlierTTLCase{
		"no cluster exists": {
			v1alpha1.DistributionTalos,
			fakeFactory{},
			true,
			state.ErrTTLNotSet, state.ErrTTLNotSet,
		},
		"no cluster exists and the creation fails": {
			v1alpha1.DistributionTalos,
			fakeFactory{},
			false,
			state.ErrTTLNotSet, state.ErrTTLNotSet,
		},
		"the creation fails because the cluster exists": {
			v1alpha1.DistributionTalos, fakeFactory{exists: true}, false, nil, nil,
		},
		"KWOK starts the existing cluster again": {
			v1alpha1.DistributionKWOK, fakeFactory{exists: true}, true, nil, nil,
		},
		"vCluster replaces what is left of one": {
			v1alpha1.DistributionVCluster,
			fakeFactory{exists: true},
			true,
			nil, state.ErrTTLNotSet,
		},
		"the check fails and the creation succeeds": {
			v1alpha1.DistributionKWOK,
			fakeFactory{existsErr: assert.AnError},
			true,
			nil, state.ErrTTLNotSet,
		},
		"the check and the creation fail": {
			v1alpha1.DistributionKWOK, fakeFactory{existsErr: assert.AnError}, false, nil, nil,
		},
	}

	for name, testCase := range tests {
		t.Run(name, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			testCase.check(t)
		})
	}
}

func (testCase earlierTTLCase) check(t *testing.T) {
	t.Helper()
	t.Cleanup(cluster.SetProvisionerFactoryForTests(testCase.lookUp))

	clusterCfg := &v1alpha1.Cluster{}
	clusterCfg.Spec.Cluster.Distribution = testCase.distribution

	require.NoError(t, state.SaveClusterTTL(replacedClusterName, time.Hour))

	before, err := state.LoadClusterTTL(replacedClusterName)
	require.NoError(t, err)

	cmd, _ := ttlCommand(t)
	finish := cluster.ExportDropEarlierTTL(
		cmd, replacedClusterName, &localregistry.Context{ClusterCfg: clusterCfg},
	)

	requireEarlierTTL(t, before, testCase.wantDuring)
	finish(testCase.created, nil)
	requireEarlierTTL(t, before, testCase.wantAfter)
}

func requireEarlierTTL(t *testing.T, before *state.TTLInfo, want error) {
	t.Helper()

	ttl, err := state.LoadClusterTTL(replacedClusterName)
	require.ErrorIs(t, err, want)

	if want == nil {
		assert.Equal(t, before, ttl)
	}
}

// TestEKSTTLFollowsTheCluster covers the two ways an EKS cluster is replaced: a new create drops the
// earlier TTL of its own region only, and a recreating update keeps it (#9358).
func TestEKSTTLFollowsTheCluster(t *testing.T) {
	ctx := managedEKSComponentContext(replacedClusterName)

	t.Run("new create", func(t *testing.T) {
		t.Setenv("HOME", t.TempDir())
		seedSameNamedEKSTTLs(t, replacedClusterName)

		cmd, _ := ttlCommand(t)
		cluster.ExportDropEarlierTTL(cmd, replacedClusterName, ctx)(
			true, ctx.EKSConfig,
		)

		_, err := state.LoadEKSClusterTTL(replacedClusterName, eksTTLRegionNorth)
		require.ErrorIs(t, err, state.ErrTTLNotSet)

		_, err = state.LoadEKSClusterTTL(replacedClusterName, eksTTLRegionEast)
		require.NoError(t, err, "another region's TTL must be left alone")
	})

	t.Run("recreating update", func(t *testing.T) {
		t.Setenv("HOME", t.TempDir())
		require.NoError(
			t,
			state.SaveEKSClusterTTL(replacedClusterName, eksTTLRegionNorth, time.Hour),
		)

		before, err := state.LoadEKSClusterTTL(replacedClusterName, eksTTLRegionNorth)
		require.NoError(t, err)

		require.NoError(t, cluster.ExportClearDeletedEKSState(ctx, replacedClusterName))

		after, err := state.LoadEKSClusterTTL(replacedClusterName, eksTTLRegionNorth)
		require.NoError(t, err)
		assert.Equal(t, before, after)
	})
}
