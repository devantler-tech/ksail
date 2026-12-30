package localregistry

import (
	"context"
	"errors"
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

// Missing reports whether the configuration asks for a registry container that does not exist.
// That is the case for a cluster that another tool created, and for one that KSail created before
// the registry was configured.
func Missing(cmd *cobra.Command, ctx *Context, localDeps Dependencies) (bool, error) {
	if !usesContainer(ctx) {
		return false, nil
	}

	name := registry.BuildLocalRegistryName(ClusterName(ctx))
	missing := false

	err := localDeps.DockerInvoker(cmd, func(dockerClient dockerclient.Client) error {
		manager, err := dockerclient.NewRegistryManager(dockerClient)
		if err != nil {
			return fmt.Errorf("create registry manager: %w", err)
		}

		// K3d creates its registry without the labels of KSail, so look for the name only. A
		// container without a port exists too: it is stopped.
		_, err = manager.GetContainerPort(cmd.Context(), name, dockerclient.DefaultRegistryPort)

		switch {
		case errors.Is(err, dockerclient.ErrRegistryNotFound):
			missing = true

			return nil
		case err == nil, errors.Is(err, dockerclient.ErrRegistryPortNotFound):
			return nil
		default:
			return fmt.Errorf("look for registry %s: %w", name, err)
		}
	})
	if err != nil {
		return false, fmt.Errorf("check local registry: %w", err)
	}

	return missing, nil
}

// AddToExistingCluster creates the registry container and attaches it to the network of a cluster
// that already runs. Unlike the stages of cluster creation it does this for K3d as well, because
// K3d creates its own registry only together with a cluster.
func AddToExistingCluster(
	cmd *cobra.Command,
	ctx *Context,
	deps lifecycle.Deps,
	localDeps Dependencies,
) error {
	if !usesContainer(ctx) {
		return nil
	}

	regCtx := newRegistryContext(
		ctx.ClusterCfg, ctx.KindConfig, ctx.K3dConfig, ctx.TalosConfig, ctx.VClusterConfig,
	)
	regCtx.projectDir = ctx.ProjectDir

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
