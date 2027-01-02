package talosprovisioner

import (
	"context"
	"errors"
	"fmt"
	"path"
	"time"

	"github.com/devantler-tech/ksail/v7/pkg/k8s/readiness"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/clustererr"
	"github.com/docker/docker/api/types/container"
	talosclient "github.com/siderolabs/talos/pkg/machinery/client"
	talosconfig "github.com/siderolabs/talos/pkg/machinery/config"
	"github.com/siderolabs/talos/pkg/machinery/config/configloader"
	"github.com/siderolabs/talos/pkg/machinery/constants"
)

const (
	dockerNodeRestartRequestTimeout = time.Minute
	dockerStagedConfigTimeout       = 30 * time.Second
)

var errDockerRestartUnverifiedContainer = errors.New(
	"could not verify the inventoried Docker container for rolling reboot",
)

// Docker stops the container independently of Talos. Wait until Talos has
// persisted the staged config on its STATE volume before interrupting it.
func waitForDockerStagedConfig(
	ctx context.Context,
	client *talosclient.Client,
	staged talosconfig.Provider,
) error {
	if staged == nil {
		return nil
	}

	err := readiness.PollForReadiness(
		ctx,
		dockerStagedConfigTimeout,
		func(ctx context.Context) (bool, error) {
			data, err := readTalosFile(
				ctx,
				client,
				path.Join(constants.StateMountPoint, constants.ConfigFilename),
			)
			if err != nil {
				return false, nil //nolint:nilerr // Talos may still be writing the staged configuration.
			}

			persisted, err := configloader.NewFromBytes(data)
			if err != nil {
				return false, nil //nolint:nilerr // Do not expose host configuration in parse errors.
			}

			diff, err := machineConfigDiff(persisted, staged)

			return err == nil && diff == "", nil
		},
	)
	if err != nil {
		return fmt.Errorf("wait for Talos to persist the staged Docker configuration: %w", err)
	}

	return nil
}

// restartDockerNode restarts the existing container so its STATE volume survives.
// Talos does not support the machine Reboot RPC in container mode.
func (p *Provisioner) restartDockerNode(ctx context.Context, node nodeWithRole) error {
	if p.dockerClient == nil {
		return clustererr.ErrDockerClientNotConfigured
	}

	containerID := node.DockerContainerID
	if containerID == "" {
		return fmt.Errorf("%w: inventory has no container ID", errDockerRestartUnverifiedContainer)
	}

	inspect, err := p.dockerClient.ContainerInspect(ctx, containerID)
	if err != nil {
		return fmt.Errorf("inspect Docker Talos node before restart: %w", err)
	}

	if inspect.ContainerJSONBase == nil || inspect.ID != containerID {
		return fmt.Errorf(
			"%w: Docker inspect did not return that ID", errDockerRestartUnverifiedContainer,
		)
	}

	err = ctx.Err()
	if err != nil {
		return fmt.Errorf("before stopping Docker Talos node: %w", err)
	}

	// Docker can continue a stop after its caller cancels. Once committed, give
	// both requests their own deadline so cancellation cannot strand the node
	// between an acknowledged stop and the start request.
	restartCtx := context.WithoutCancel(ctx)
	stopCtx, cancelStop := context.WithTimeout(restartCtx, dockerNodeRestartRequestTimeout)
	stopTimeout := containerStopTimeout
	stopErr := p.dockerClient.ContainerStop(
		stopCtx,
		containerID,
		container.StopOptions{Timeout: &stopTimeout},
	)

	cancelStop()

	if stopErr != nil {
		return fmt.Errorf("stop Docker Talos node for restart: %w", stopErr)
	}

	startCtx, cancelStart := context.WithTimeout(restartCtx, dockerNodeRestartRequestTimeout)
	defer cancelStart()

	err = p.dockerClient.ContainerStart(startCtx, containerID, container.StartOptions{})
	if err != nil {
		return fmt.Errorf("start Docker Talos node after stop: %w", err)
	}

	err = ctx.Err()
	if err != nil {
		return fmt.Errorf("after restarting Docker Talos node: %w", err)
	}

	return nil
}
