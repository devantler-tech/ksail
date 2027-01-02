package cluster

import (
	"context"
	"strings"
	"time"

	"github.com/devantler-tech/ksail/v7/pkg/cli/lifecycle"
	"github.com/devantler-tech/ksail/v7/pkg/cli/setup/localregistry"
	"github.com/devantler-tech/ksail/v7/pkg/cli/setup/mirrorregistry"
	ksailconfigmanager "github.com/devantler-tech/ksail/v7/pkg/fsutil/configmanager/ksail"
	"github.com/devantler-tech/ksail/v7/pkg/notify"
	"github.com/spf13/cobra"
)

// createRollbackTimeout bounds the clean-up after a failed create.
const createRollbackTimeout = 2 * time.Minute

// runClusterCreationWorkflow performs the full cluster creation workflow. When it fails and leaves no
// cluster behind, the registries and the network this attempt added to Docker are removed (#8360).
func runClusterCreationWorkflow(
	cmd *cobra.Command,
	cfgManager *ksailconfigmanager.ConfigManager,
	ctx *localregistry.Context,
	deps lifecycle.Deps,
) (bool, error) {
	rollback := prepareCreateRollback(cmd, ctx)

	controllerReconciliationStarted, err := createClusterAndComponents(cmd, cfgManager, ctx, deps)
	if err != nil {
		rollback()
	}

	return controllerReconciliationStarted, err
}

// prepareCreateRollback notes what Docker holds for the cluster now, and returns the function that
// removes what a failed create added since. Without a reliable "before" that function does nothing.
func prepareCreateRollback(cmd *cobra.Command, ctx *localregistry.Context) func() {
	clusterCfg := ctx.ClusterCfg
	clusterName := localregistry.ClusterName(ctx)

	if !clusterCfg.Spec.Cluster.Provider.NeedsLocalDocker() || clusterName == "" {
		return func() {}
	}

	distribution := clusterCfg.Spec.Cluster.Distribution

	before, err := mirrorregistry.ListClusterResources(
		cmd, distribution, clusterName, getCleanupDeps(),
	)
	if err != nil {
		return func() {}
	}

	return func() {
		// The create may have failed because its context ended, so the clean-up gets its own.
		rollbackCtx, cancel := context.WithTimeout(
			context.WithoutCancel(cmd.Context()), createRollbackTimeout,
		)
		defer cancel()

		rollbackCmd := &cobra.Command{}
		rollbackCmd.SetContext(rollbackCtx)
		rollbackCmd.SetOut(cmd.OutOrStdout())
		rollbackCmd.SetErr(cmd.ErrOrStderr())

		after, err := mirrorregistry.ListClusterResources(
			rollbackCmd, distribution, clusterName, getCleanupDeps(),
		)
		if err != nil {
			notify.Warningf(
				cmd.OutOrStdout(),
				"could not check what the failed create left in Docker: %v",
				err,
			)

			return
		}

		removeAddedByFailedCreate(rollbackCmd, clusterName, after.AddedSince(before))
	}
}

// removeAddedByFailedCreate removes the registries and the network that a failed create added. It
// keeps them when the cluster exists after all, because then they are in use, and when KSail cannot
// list every kind of cluster in Docker. A failure here is only a warning: the user needs the error
// of the create itself.
func removeAddedByFailedCreate(
	cmd *cobra.Command,
	clusterName string,
	added mirrorregistry.ClusterResources,
) {
	if added.IsEmpty() {
		return
	}

	existing, complete := listDockerClustersFunc(cmd.Context())
	names := strings.Join(added.Names(), ", ")

	if _, exists := existing[clusterName]; exists {
		notify.Warningf(
			cmd.OutOrStdout(),
			"kept %s because Docker still lists cluster %q after the failed create. "+
				"If you intend to remove the cluster, run ksail cluster delete --name %q --provider Docker",
			names,
			clusterName,
			clusterName,
		)

		return
	}

	if !complete {
		notify.Warningf(
			cmd.OutOrStdout(),
			"kept what the failed create added, because a cluster named '%s' may exist: %s",
			clusterName,
			names,
		)

		return
	}

	notify.Infof(
		cmd.OutOrStdout(),
		"cluster '%s' was not created, so what this attempt added is removed: %s",
		clusterName,
		names,
	)

	if len(added.Registries) > 0 {
		// The volumes stay, as on delete: they hold the images that were already downloaded.
		err := mirrorregistry.CleanupPreDiscoveredRegistries(
			cmd, nil, added.Registries, false, getCleanupDeps(),
		)
		if err != nil {
			notify.Warningf(cmd.OutOrStdout(), "failed to clean up after the create: %v", err)
		}
	}

	if added.Network != "" {
		err := mirrorregistry.CleanupNetwork(cmd, added.Network, getCleanupDeps())
		if err != nil {
			notify.Warningf(cmd.OutOrStdout(), "failed to clean up after the create: %v", err)
		}
	}
}
