package docker

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/devantler-tech/ksail/v7/pkg/client/netretry"
	"github.com/devantler-tech/ksail/v7/pkg/envvar"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/filters"
	"github.com/docker/docker/api/types/mount"
	"github.com/docker/docker/api/types/network"
	"github.com/docker/docker/api/types/volume"
	"github.com/docker/go-connections/nat"
)

// Query operations for registry containers.

// IsRegistryInUse checks if a registry is being used by any clusters.
// A registry is considered in use if it exists and is running.
func (rm *RegistryManager) IsRegistryInUse(ctx context.Context, name string) (bool, error) {
	containers, err := rm.listRegistryContainers(ctx, name)
	if err != nil {
		return false, fmt.Errorf("failed to list registry containers: %w", err)
	}

	if len(containers) == 0 {
		return false, nil
	}

	// Check if container is running
	return containers[0].State == container.StateRunning, nil
}

// GetRegistryPort returns the host port for a registry.
// Returns ErrRegistryPortNotFound if the registry has no host port binding (e.g., mirror registries).
func (rm *RegistryManager) GetRegistryPort(ctx context.Context, name string) (int, error) {
	containers, err := rm.listRegistryContainers(ctx, name)
	if err != nil {
		return 0, fmt.Errorf("failed to list registry containers: %w", err)
	}

	if len(containers) == 0 {
		return 0, ErrRegistryNotFound
	}

	// Get port from container ports - look for a valid host port binding
	for _, port := range containers[0].Ports {
		if port.PrivatePort == DefaultRegistryPort && port.PublicPort > 0 {
			return int(port.PublicPort), nil
		}
	}

	return 0, ErrRegistryPortNotFound
}

// IsContainerRunning checks if a container with the given exact name is running.
// Unlike IsRegistryInUse, this method does not require KSail labels, making it
// suitable for detecting K3d-managed registries.
func (rm *RegistryManager) IsContainerRunning(ctx context.Context, name string) (bool, error) {
	found, exists, err := rm.containerByName(ctx, name)
	if err != nil {
		return false, err
	}

	if !exists {
		return false, nil
	}

	return found.State == container.StateRunning, nil
}

// GetContainerPort returns the host port for a container with the given exact name.
// Unlike GetRegistryPort, this method does not require KSail labels, making it
// suitable for detecting K3d-managed registries.
func (rm *RegistryManager) GetContainerPort(
	ctx context.Context,
	name string,
	privatePort uint16,
) (int, error) {
	found, exists, err := rm.containerByName(ctx, name)
	if err != nil {
		return 0, err
	}

	if !exists {
		return 0, ErrRegistryNotFound
	}

	for _, port := range found.Ports {
		if port.PrivatePort == privatePort {
			return int(port.PublicPort), nil
		}
	}

	return 0, ErrRegistryPortNotFound
}

// IsContainerRunningOnNetwork reports whether a container with the given exact name runs and is
// attached to the network. Like GetContainerPort, it does not require KSail labels.
func (rm *RegistryManager) IsContainerRunningOnNetwork(
	ctx context.Context,
	name, networkName string,
) (bool, error) {
	found, exists, err := rm.containerByName(ctx, name)
	if err != nil || !exists || found.State != container.StateRunning ||
		found.NetworkSettings == nil {
		return false, err
	}

	_, attached := found.NetworkSettings.Networks[networkName]

	return attached, nil
}

// RunForeignContainerOnNetwork starts the container with the given exact name and attaches it to the
// network, and reports whether there is one. It leaves out a container with the labels of KSail,
// because CreateRegistry handles that one and also checks its settings.
func (rm *RegistryManager) RunForeignContainerOnNetwork(
	ctx context.Context,
	name, networkName string,
) (bool, error) {
	found, exists, err := rm.containerByName(ctx, name)
	if err != nil {
		return false, err
	}

	if !exists || found.Labels[RegistryLabelKey] != "" {
		return false, nil
	}

	if found.State != container.StateRunning {
		err = StartRegistryContainer(ctx, rm.client, found.ID)
		if err != nil {
			return true, err
		}
	}

	if found.NetworkSettings != nil {
		if _, attached := found.NetworkSettings.Networks[networkName]; attached {
			return true, nil
		}
	}

	err = rm.client.NetworkConnect(ctx, networkName, found.ID, &network.EndpointSettings{})
	if err != nil {
		return true, fmt.Errorf("failed to connect %s to network %s: %w", name, networkName, err)
	}

	return true, nil
}

// Container management helpers.

// listRegistryContainersByFilter lists all containers (running and stopped) matching
// the given filters. It centralizes the ContainerList call and error wrapping shared
// by the registry container-listing helpers.
func (rm *RegistryManager) listRegistryContainersByFilter(
	ctx context.Context,
	filterArgs filters.Args,
) ([]container.Summary, error) {
	containers, err := rm.client.ContainerList(ctx, container.ListOptions{
		All:     true,
		Filters: filterArgs,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to list registry containers: %w", err)
	}

	return containers, nil
}

// listRegistryContainers lists all containers matching the given registry name.
func (rm *RegistryManager) listRegistryContainers(
	ctx context.Context,
	name string,
) ([]container.Summary, error) {
	filterArgs := filters.NewArgs()
	filterArgs.Add("name", name)
	filterArgs.Add("label", fmt.Sprintf("%s=%s", RegistryLabelKey, name))

	return rm.listRegistryContainersByFilter(ctx, filterArgs)
}

// listContainersByNameOnly lists containers matching the given name without requiring KSail labels.
// This is used for detecting K3d-managed registries which don't have KSail labels.
func (rm *RegistryManager) listContainersByNameOnly(
	ctx context.Context,
	name string,
) ([]container.Summary, error) {
	filterArgs := filters.NewArgs()
	// Use exact name match with regex anchor to avoid partial matches
	filterArgs.Add("name", "^/"+name+"$")

	return rm.listRegistryContainersByFilter(ctx, filterArgs)
}

// containerByName gives the container with the given exact name, and whether there is one.
func (rm *RegistryManager) containerByName(
	ctx context.Context,
	name string,
) (container.Summary, bool, error) {
	containers, err := rm.listContainersByNameOnly(ctx, name)
	if err != nil {
		return container.Summary{}, false, fmt.Errorf("failed to list containers: %w", err)
	}

	if len(containers) == 0 {
		return container.Summary{}, false, nil
	}

	return containers[0], true, nil
}

// listAllRegistryContainers lists all ksail-managed registry containers.
func (rm *RegistryManager) listAllRegistryContainers(
	ctx context.Context,
) ([]container.Summary, error) {
	filterArgs := filters.NewArgs()
	filterArgs.Add("label", RegistryLabelKey)

	containers, err := rm.client.ContainerList(ctx, container.ListOptions{
		All:     true,
		Filters: filterArgs,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to list all registry containers: %w", err)
	}

	return containers, nil
}

// stopRegistryContainer stops a registry container if it's running.
func (rm *RegistryManager) stopRegistryContainer(
	ctx context.Context,
	registry container.Summary,
) error {
	if !strings.EqualFold(registry.State, "running") {
		return nil
	}

	err := rm.client.ContainerStop(ctx, registry.ID, container.StopOptions{})
	if err != nil {
		return fmt.Errorf("failed to stop registry container: %w", err)
	}

	return nil
}

// Image management.

// ensureRegistryImage pulls the registry image if not already present locally.
// Retries transient network errors (e.g., Docker Hub 502) with exponential backoff.
func (rm *RegistryManager) ensureRegistryImage(ctx context.Context) error {
	// Check if image exists
	_, err := rm.client.ImageInspect(ctx, RegistryImageName)
	if err == nil {
		return nil
	}

	pullErr := netretry.Do(
		ctx,
		imagePullMaxRetries,
		imagePullRetryBaseWait,
		imagePullRetryMaxWait,
		func() error {
			return rm.pullRegistryImage(ctx)
		},
		netretry.WithCancelError(func(ctxErr error) error {
			return fmt.Errorf("registry image pull cancelled: %w", ctxErr)
		}),
	)
	if pullErr == nil {
		return nil
	}

	if netretry.IsCancelled(pullErr) {
		return pullErr //nolint:wrapcheck // return the netretry cancellation error unwrapped (already context-tagged)
	}

	return fmt.Errorf("failed to pull registry image: %w", pullErr)
}

// pullRegistryImage performs a single attempt to pull the registry image.
func (rm *RegistryManager) pullRegistryImage(ctx context.Context) error {
	return PullImage(ctx, rm.client, RegistryImageName)
}

// Volume management.

// createVolume creates a Docker volume if it doesn't already exist.
func (rm *RegistryManager) createVolume(
	ctx context.Context,
	volumeName string,
) error {
	// Check if volume already exists
	_, err := rm.client.VolumeInspect(ctx, volumeName)
	if err == nil {
		return nil // Volume already exists
	}

	// Create volume
	_, err = rm.client.VolumeCreate(ctx, volume.CreateOptions{
		Name: volumeName,
	})
	if err != nil {
		return fmt.Errorf("failed to create volume: %w", err)
	}

	return nil
}

// prepareRegistryResources creates the volume for a registry.
func (rm *RegistryManager) prepareRegistryResources(
	ctx context.Context,
	config RegistryConfig,
) (string, error) {
	// Create volume for registry data using a distribution-agnostic name for reuse
	volumeName := rm.resolveVolumeName(config)
	if volumeName == "" {
		volumeName = config.Name
	}

	err := rm.createVolume(ctx, volumeName)
	if err != nil {
		return "", fmt.Errorf("failed to create registry volume: %w", err)
	}

	return volumeName, nil
}

// Container creation.

// createAndStartContainer creates and starts a registry container.
func (rm *RegistryManager) createAndStartContainer(
	ctx context.Context,
	config RegistryConfig,
	volumeName string,
) error {
	// Prepare container configuration
	containerConfig, err := rm.buildContainerConfig(config)
	if err != nil {
		return fmt.Errorf("failed to build container config: %w", err)
	}

	hostConfig := rm.buildHostConfig(config, volumeName)
	networkConfig := rm.buildNetworkConfig(config)

	// Create container
	resp, err := rm.client.ContainerCreate(
		ctx,
		containerConfig,
		hostConfig,
		networkConfig,
		nil,
		config.Name,
	)
	if err != nil {
		return fmt.Errorf("failed to create registry container: %w", err)
	}

	// Start container
	err = StartRegistryContainer(ctx, rm.client, resp.ID)
	if err != nil {
		return errors.Join(err, rm.removeFailedRegistry(ctx, resp.ID))
	}

	return nil
}

// Configuration builders.

// buildProxyCredentialsEnv builds environment variables for proxy authentication.
// If credentials are provided, they are expanded from environment variables
// and set as REGISTRY_PROXY_USERNAME and REGISTRY_PROXY_PASSWORD.
// Returns ErrRegistryPartialCredentials if only one of username/password is provided.
func (rm *RegistryManager) buildProxyCredentialsEnv(
	username string,
	password string,
) ([]string, error) {
	expandedUsername := envvar.Expand(username)
	expandedPassword := envvar.Expand(password)

	hasUsername := expandedUsername != ""
	hasPassword := expandedPassword != ""

	// Both empty is valid (no auth); both present is valid; one without the other is an error
	if hasUsername != hasPassword {
		return nil, ErrRegistryPartialCredentials
	}

	if !hasUsername {
		return nil, nil
	}

	return []string{
		"REGISTRY_PROXY_USERNAME=" + expandedUsername,
		"REGISTRY_PROXY_PASSWORD=" + expandedPassword,
	}, nil
}

// buildContainerConfig builds the container configuration for a registry.
// If an upstream URL is provided, environment variables are set to configure
// the registry as a pull-through cache (proxy) to that upstream.
func (rm *RegistryManager) buildContainerConfig(
	config RegistryConfig,
) (*container.Config, error) {
	labels := map[string]string{}
	if config.Name != "" {
		labels[RegistryLabelKey] = config.Name
	}

	if config.ClusterName != "" {
		labels[RegistryClusterLabelKey] = config.ClusterName
	}

	// Build environment variables for proxy configuration
	var env []string

	if config.UpstreamURL != "" {
		env = append(env, "REGISTRY_PROXY_REMOTEURL="+config.UpstreamURL)

		if config.Username != "" || config.Password != "" {
			credEnv, err := rm.buildProxyCredentialsEnv(config.Username, config.Password)
			if err != nil {
				return nil, fmt.Errorf("proxy credentials for %s: %w", config.Name, err)
			}

			env = append(env, credEnv...)
		}
	}

	return &container.Config{
		Image: RegistryImageName,
		ExposedPorts: nat.PortSet{
			RegistryContainerPort: struct{}{},
		},
		Labels:      labels,
		Env:         env,
		Healthcheck: buildHealthcheck(),
	}, nil
}

// buildHealthcheck returns a Docker-native health check configuration for registry containers.
// Docker periodically runs this check and marks the container as unhealthy after consecutive
// failures, providing visibility into registry mirror issues via `docker ps` and `docker inspect`.
// Uses wget (available in the Alpine-based registry image via BusyBox) to check the /v2/ endpoint,
// which is the standard Docker Distribution health check endpoint.
func buildHealthcheck() *container.HealthConfig {
	return &container.HealthConfig{
		Test: []string{
			"CMD-SHELL",
			fmt.Sprintf(
				"wget -q --spider http://localhost:%d/v2/",
				DefaultRegistryPort,
			),
		},
		Interval:    registryHealthcheckInterval,
		Timeout:     registryHealthcheckTimeout,
		StartPeriod: registryHealthcheckStartPeriod,
		Retries:     registryHealthcheckRetries,
	}
}

// buildHostConfig builds the host configuration including port bindings and mounts.
// Mirror registries (those with UpstreamURL set) do not need host port bindings
// since they are accessed via Docker network by cluster nodes, not from the host.
func (rm *RegistryManager) buildHostConfig(
	config RegistryConfig,
	volumeName string,
) *container.HostConfig {
	portBindings := nat.PortMap{}
	// Only bind to host port for local registries (not mirrors)
	// Mirrors are accessed via Docker network, not from the host
	if config.Port > 0 && config.UpstreamURL == "" {
		portBindings[RegistryContainerPort] = []nat.PortBinding{
			{
				HostIP:   RegistryHostIP,
				HostPort: strconv.Itoa(config.Port),
			},
		}
	}

	mounts := []mount.Mount{
		{
			Type:   mount.TypeVolume,
			Source: volumeName,
			Target: RegistryDataPath,
		},
	}

	return &container.HostConfig{
		PortBindings: portBindings,
		RestartPolicy: container.RestartPolicy{
			Name: RegistryRestartPolicy,
		},
		Mounts: mounts,
	}
}

// buildNetworkConfig builds the network configuration for connecting to a cluster network.
func (rm *RegistryManager) buildNetworkConfig(config RegistryConfig) *network.NetworkingConfig {
	if config.NetworkName == "" {
		return nil
	}

	return &network.NetworkingConfig{
		EndpointsConfig: map[string]*network.EndpointSettings{
			config.NetworkName: {},
		},
	}
}

// resolveVolumeName determines the volume name to use for the registry.
func (rm *RegistryManager) resolveVolumeName(config RegistryConfig) string {
	if config.VolumeName != "" {
		return config.VolumeName
	}

	return NormalizeVolumeName(config.Name)
}

// GetUsedHostPorts returns a map of all host ports currently in use by running containers.
// This is useful for avoiding port conflicts when creating new registry containers.
func (rm *RegistryManager) GetUsedHostPorts(ctx context.Context) (map[int]struct{}, error) {
	containers, err := rm.client.ContainerList(ctx, container.ListOptions{
		All: false, // Only running containers
	})
	if err != nil {
		return nil, fmt.Errorf("failed to list containers: %w", err)
	}

	usedPorts := make(map[int]struct{})

	for _, c := range containers {
		for _, port := range c.Ports {
			if port.PublicPort > 0 {
				usedPorts[int(port.PublicPort)] = struct{}{}
			}
		}
	}

	return usedPorts, nil
}
