package cluster

import (
	"fmt"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/devantler-tech/ksail/v7/pkg/cli/setup/localregistry"
	dockerclient "github.com/devantler-tech/ksail/v7/pkg/client/docker"
	talosconfigmanager "github.com/devantler-tech/ksail/v7/pkg/fsutil/configmanager/talos"
	talosprovisioner "github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/talos"
	"github.com/spf13/cobra"
)

// prepareDockerHost checks that the Docker host can run the cluster and then settles the network
// range the cluster uses there.
func prepareDockerHost(
	cmd *cobra.Command,
	ctx *localregistry.Context,
	localDeps localregistry.Dependencies,
) error {
	err := checkDockerHost(cmd, ctx.ClusterCfg, localDeps)
	if err != nil {
		return err
	}

	return chooseTalosNetwork(cmd, ctx, localDeps)
}

// checkDockerHost stops when the Docker host cannot run the configured cluster. It runs
// before registries and networks are created and before an existing cluster is deleted, so
// a refusal leaves nothing behind. Only Talos has a requirement, and only on local Docker.
func checkDockerHost(
	cmd *cobra.Command,
	clusterCfg *v1alpha1.Cluster,
	localDeps localregistry.Dependencies,
) error {
	spec := clusterCfg.Spec.Cluster
	if spec.Distribution != v1alpha1.DistributionTalos || !spec.Provider.NeedsLocalDocker() {
		return nil
	}

	err := localDeps.DockerInvoker(cmd, func(dockerClient dockerclient.Client) error {
		return talosprovisioner.CheckDockerHostKernel(
			cmd.Context(), dockerClient, talosprovisioner.NodeImage(spec.Talos.Version),
			cmd.ErrOrStderr(),
		)
	})
	if err != nil {
		return fmt.Errorf("check docker host: %w", err)
	}

	return nil
}

// chooseTalosNetwork gives a new Talos cluster on local Docker a network range no other Docker
// network uses, so several clusters can run on one host. It runs before mirror registries are
// applied to the config and before the Docker network is created, because both follow the range.
func chooseTalosNetwork(
	cmd *cobra.Command,
	ctx *localregistry.Context,
	localDeps localregistry.Dependencies,
) error {
	spec := ctx.ClusterCfg.Spec.Cluster
	if spec.Distribution != v1alpha1.DistributionTalos || !spec.Provider.NeedsLocalDocker() ||
		ctx.TalosConfig == nil {
		return nil
	}

	clusterName := talosconfigmanager.ResolveClusterName(ctx.ClusterCfg, ctx.TalosConfig)

	err := localDeps.DockerInvoker(cmd, func(dockerClient dockerclient.Client) error {
		configs, err := talosprovisioner.ResolveNodeNetwork(
			cmd.Context(), dockerClient, ctx.TalosConfig, clusterName,
		)
		if err != nil {
			return fmt.Errorf("resolve node network: %w", err)
		}

		ctx.TalosConfig = configs

		return nil
	})
	if err != nil {
		return fmt.Errorf("choose talos network: %w", err)
	}

	return nil
}
