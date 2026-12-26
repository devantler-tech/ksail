package docker

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/network"
	"github.com/docker/go-connections/nat"
)

// failedRegistryCleanupTimeout bounds the removal of a registry container that could not start.
const failedRegistryCleanupTimeout = 30 * time.Second

var (
	// ErrRegistryPortInUse is returned when the host port of a registry is already taken.
	ErrRegistryPortInUse = errors.New("registry port is already in use")
	// ErrRegistryPortMismatch is returned when a registry that a cluster uses is not published on
	// the requested host port.
	ErrRegistryPortMismatch = errors.New(
		"registry of an existing cluster does not serve the requested port",
	)
)

// StartRegistryContainer starts a registry container. When Docker refuses because the host port is
// taken, the error names the port and says what to do.
func StartRegistryContainer(ctx context.Context, dockerClient Client, containerID string) error {
	err := dockerClient.ContainerStart(ctx, containerID, container.StartOptions{})
	if err == nil {
		return nil
	}

	if !isPortInUseError(err) {
		return fmt.Errorf("failed to start registry container: %w", err)
	}

	port := "the configured port"

	inspect, inspectErr := inspectContainer(ctx, dockerClient, containerID)
	if inspectErr == nil {
		if configured := configuredRegistryPort(inspect); configured > 0 {
			port = "port " + strconv.Itoa(configured)
		}
	}

	return fmt.Errorf(
		"%w: another program or container uses %s\n"+
			"- stop what uses it, or set another port in spec.cluster.localRegistry.registry "+
			"(as localhost:<port>)\n"+
			"- details: %w",
		ErrRegistryPortInUse, port, err,
	)
}

// isPortInUseError reports whether Docker refused to start a container because of a taken host port.
// Docker returns these as plain server errors, so only the text tells them apart.
func isPortInUseError(err error) bool {
	message := strings.ToLower(err.Error())

	return strings.Contains(message, "port is already allocated") ||
		strings.Contains(message, "address already in use") ||
		strings.Contains(message, "ports are not available")
}

// removeFailedRegistry removes a registry container that this run created but could not start. It
// must not stay: Docker starts it on the next attempt without a network and without its port.
// The volume is kept. The cleanup also runs when the command was cancelled.
func (rm *RegistryManager) removeFailedRegistry(ctx context.Context, containerID string) error {
	cleanupCtx, cancel := context.WithTimeout(
		context.WithoutCancel(ctx),
		failedRegistryCleanupTimeout,
	)
	defer cancel()

	return rm.forceRemoveRegistry(cleanupCtx, containerID)
}

// forceRemoveRegistry removes a registry container in any state and keeps its volume.
func (rm *RegistryManager) forceRemoveRegistry(ctx context.Context, containerID string) error {
	err := rm.client.ContainerRemove(ctx, containerID, container.RemoveOptions{Force: true})
	if err != nil && !cerrdefs.IsNotFound(err) {
		return fmt.Errorf("failed to remove registry container: %w", err)
	}

	return nil
}

// reuseRegistry decides whether the existing KSail registry container serves the config. It returns
// false after removing a container that holds other images or does not serve the requested host port,
// and that no cluster uses. A container that a cluster uses is never removed; that case is an error.
func (rm *RegistryManager) reuseRegistry(
	ctx context.Context,
	existing container.Summary,
	config RegistryConfig,
) (bool, error) {
	// Mirrors have no host port. They only cache public images, and share them on purpose.
	if config.UpstreamURL != "" || (config.Port <= 0 && config.VolumeName == "") {
		return true, nil
	}

	inspect, err := inspectContainer(ctx, rm.client, existing.ID)
	if err != nil {
		return false, err
	}

	holdsVolume := rm.holdsVolume(inspect, config)
	if holdsVolume && servesHostPort(inspect, config.Port) {
		return true, nil
	}

	if attachedToUserNetwork(inspect) {
		if !holdsVolume {
			return false, registryVolumeMismatchError(config)
		}

		return false, registryPortMismatchError(config, configuredRegistryPort(inspect))
	}

	err = rm.forceRemoveRegistry(ctx, existing.ID)
	if err != nil {
		return false, fmt.Errorf("failed to replace registry %s: %w", config.Name, err)
	}

	return false, nil
}

// registryPortMismatchError explains why a registry that a cluster uses does not serve the port.
// Restarting the container is no advice: Docker does not give a registry its lost networks back.
func registryPortMismatchError(config RegistryConfig, configured int) error {
	if configured == config.Port {
		return fmt.Errorf(
			"%w: %s runs, but Docker does not publish its port %d\n"+
				"- delete the cluster with 'ksail cluster delete' and create it again",
			ErrRegistryPortMismatch, config.Name, config.Port,
		)
	}

	return fmt.Errorf(
		"%w: %s uses port %d, but the configuration asks for port %d\n"+
			"- set the port back in spec.cluster.localRegistry.registry, or delete the cluster "+
			"first with 'ksail cluster delete'",
		ErrRegistryPortMismatch, config.Name, configured, config.Port,
	)
}

// servesHostPort reports whether the container publishes the port, or will once it is started. No
// port to serve is fine.
// Docker starts a container that once failed on a taken port without a network and without its port,
// even when the port is free again. So a container that does not run must be on a cluster network.
func servesHostPort(inspect container.InspectResponse, port int) bool {
	if port <= 0 {
		return true
	}

	if inspect.ContainerJSONBase != nil && inspect.State != nil && inspect.State.Running {
		return inspect.NetworkSettings != nil &&
			registryHostPort(inspect.NetworkSettings.Ports) == port
	}

	return attachedToUserNetwork(inspect) && configuredRegistryPort(inspect) == port
}

// configuredRegistryPort returns the host port the container was created with, or 0.
func configuredRegistryPort(inspect container.InspectResponse) int {
	if inspect.ContainerJSONBase == nil || inspect.HostConfig == nil {
		return 0
	}

	return registryHostPort(inspect.HostConfig.PortBindings)
}

func registryHostPort(ports nat.PortMap) int {
	for _, binding := range ports[RegistryContainerPort] {
		port, err := strconv.Atoi(binding.HostPort)
		if err == nil && port > 0 {
			return port
		}
	}

	return 0
}

// attachedToUserNetwork reports whether the container is on a network other than Docker's own.
// KSail connects a registry to the network of its cluster, so such a container may be in use.
func attachedToUserNetwork(inspect container.InspectResponse) bool {
	if inspect.NetworkSettings == nil {
		return false
	}

	for name := range inspect.NetworkSettings.Networks {
		switch name {
		case network.NetworkBridge,
			network.NetworkDefault,
			network.NetworkNone,
			network.NetworkHost:
		default:
			return true
		}
	}

	return false
}
