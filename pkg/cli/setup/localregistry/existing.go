package localregistry

import (
	"context"
	"fmt"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/devantler-tech/ksail/v7/pkg/cli/lifecycle"
	dockerclient "github.com/devantler-tech/ksail/v7/pkg/client/docker"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/registry"
	"github.com/spf13/cobra"
)

// usesContainer reports whether the configured cluster has its registry in a container on this
// machine.
func usesContainer(ctx *Context) bool {
	spec := &ctx.ClusterCfg.Spec.Cluster

	provider := spec.Provider
	if provider == "" {
		provider = v1alpha1.DefaultProviderForDistribution(spec.Distribution)
	}

	return provider.NeedsLocalDocker() &&
		spec.LocalRegistry.Enabled() &&
		!spec.LocalRegistry.IsExternal()
}

func contextOf(ctx *Context) registryContext {
	return newRegistryContext(
		ctx.ClusterCfg, ctx.KindConfig, ctx.K3dConfig, ctx.TalosConfig, ctx.VClusterConfig,
	)
}

// Missing reports whether the configuration asks for a registry container that does not exist, does not
// run, or is not attached to the network of the cluster. That is the case for a cluster that another tool
// created, for one that KSail created before the registry was configured, and after an update that
// stopped between creating the container and attaching it.
func Missing(cmd *cobra.Command, ctx *Context, localDeps Dependencies) (bool, error) {
	if !usesContainer(ctx) {
		return false, nil
	}

	regCtx := contextOf(ctx)
	ready := false

	err := withRegistryContainer(cmd, regCtx, localDeps,
		func(manager *dockerclient.RegistryManager, name string) error {
			var err error

			ready, err = manager.IsContainerRunningOnNetwork(
				cmd.Context(),
				name,
				regCtx.networkName,
			)
			if err != nil {
				return fmt.Errorf("look for registry %s: %w", name, err)
			}

			return nil
		},
	)
	if err != nil {
		return false, fmt.Errorf("check local registry: %w", err)
	}

	return !ready, nil
}

// repairForeign starts and attaches a registry container that KSail didn't create, and reports whether
// there is one. Creating it again would fail on its name.
func repairForeign(
	cmd *cobra.Command,
	regCtx registryContext,
	localDeps Dependencies,
) (bool, error) {
	repaired := false

	err := withRegistryContainer(cmd, regCtx, localDeps,
		func(manager *dockerclient.RegistryManager, name string) error {
			var err error

			repaired, err = manager.RunForeignContainerOnNetwork(
				cmd.Context(), name, regCtx.networkName,
			)
			if err != nil {
				return fmt.Errorf("repair registry %s: %w", name, err)
			}

			return nil
		},
	)

	return repaired, err
}

// withRegistryContainer runs action with the name of the registry container. K3d creates its registry
// without the labels of KSail, so callers look for the name only.
func withRegistryContainer(
	cmd *cobra.Command,
	regCtx registryContext,
	localDeps Dependencies,
	action func(manager *dockerclient.RegistryManager, name string) error,
) error {
	return localDeps.DockerInvoker(cmd, func(dockerClient dockerclient.Client) error {
		manager, err := dockerclient.NewRegistryManager(dockerClient)
		if err != nil {
			return fmt.Errorf("create registry manager: %w", err)
		}

		return action(manager, registry.BuildLocalRegistryName(regCtx.clusterName))
	})
}

// AddToExistingCluster creates the registry container, or starts the one that is stopped, and
// attaches it to the network of a cluster that already runs. Unlike the stages of cluster creation it
// does this for K3d as well, because K3d creates its own registry only together with a cluster.
func AddToExistingCluster(
	cmd *cobra.Command,
	ctx *Context,
	deps lifecycle.Deps,
	localDeps Dependencies,
) error {
	if !usesContainer(ctx) {
		return nil
	}

	regCtx := contextOf(ctx)
	regCtx.projectDir = ctx.ProjectDir

	repaired, err := repairForeign(cmd, regCtx, localDeps)
	if err != nil || repaired {
		return err
	}

	provision := provisionAction(ctx.ClusterCfg)
	connect := connectAction(ctx.ClusterCfg)

	runner := &actionRunner{
		cmd:  cmd,
		ctx:  ctx,
		deps: deps,
		info: ProvisionStageInfo(),
		action: func(execCtx context.Context, svc registry.Service, regCtx registryContext) error {
			err := provision(execCtx, svc, regCtx)
			if err != nil {
				return err
			}

			return connect(execCtx, svc, regCtx)
		},
		localDeps: localDeps,
	}

	return runner.runStage(regCtx)
}
