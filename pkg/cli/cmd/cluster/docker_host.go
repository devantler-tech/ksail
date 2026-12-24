package cluster

import (
	"fmt"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/devantler-tech/ksail/v7/pkg/cli/setup/localregistry"
	dockerclient "github.com/devantler-tech/ksail/v7/pkg/client/docker"
	talosprovisioner "github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/talos"
	"github.com/spf13/cobra"
)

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
