package cluster

import (
	"context"
	"errors"
	"fmt"
	"time"

	v1alpha1 "github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/devantler-tech/ksail/v7/pkg/cli/setup/localregistry"
	dockerclient "github.com/devantler-tech/ksail/v7/pkg/client/docker"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/clustererr"
	docker "github.com/docker/docker/client"
	"github.com/spf13/cobra"
)

// dockerPingTimeout keeps a Docker that accepts the connection but never answers from holding back
// the error the user waits for.
const dockerPingTimeout = 5 * time.Second

// dockerOffOr returns err, or why the local Docker cannot be reached when that is the reason. Some
// distributions' own tools do not say so, and KWOK's then even reports that no cluster exists.
//
// Call it only after something failed: those tools can also find a Docker that KSail does not see,
// for example through a Docker context.
func dockerOffOr(
	cmd *cobra.Command,
	clusterCfg *v1alpha1.Cluster,
	localDeps localregistry.Dependencies,
	err error,
) error {
	if docker.IsErrConnectionFailed(err) || !clusterCfg.Spec.Cluster.Provider.NeedsLocalDocker() {
		return err
	}

	ctx, cancel := context.WithTimeout(cmd.Context(), dockerPingTimeout)
	defer cancel()

	dockerErr := localDeps.DockerInvoker(cmd, func(dockerClient dockerclient.Client) error {
		_, pingErr := dockerClient.Ping(ctx)

		return pingErr //nolint:wrapcheck // wrapped below, with every other error of the invoker.
	})
	if !docker.IsErrConnectionFailed(dockerErr) {
		return err
	}

	if errors.Is(err, clustererr.ErrClusterDoesNotExist) && dockerclient.CLIHasServer(ctx) {
		return err
	}

	// Only one error is wrapped, so that the command can print that reason first.
	return fmt.Errorf("%s: %w", err.Error(), dockerErr)
}
