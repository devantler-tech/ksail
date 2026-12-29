package docker

import (
	"context"
	"fmt"
	"strings"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/filters"
)

// CreateRegistry creates a registry container with the given configuration.
// An existing registry is reused. A local registry that holds the images of another cluster or does
// not serve the requested host port is replaced when no cluster uses it. Otherwise it is reported as
// ErrRegistryVolumeMismatch or ErrRegistryPortMismatch.
func (rm *RegistryManager) CreateRegistry(ctx context.Context, config RegistryConfig) error {
	// Check if registry already exists
	existing, err := rm.listRegistryContainers(ctx, config.Name)
	if err != nil {
		return fmt.Errorf("failed to check if registry exists: %w", err)
	}

	if len(existing) > 0 {
		reuse, reuseErr := rm.reuseRegistry(ctx, existing[0], config)
		if reuseErr != nil || reuse {
			return reuseErr
		}
	}

	// Pull registry image if not present
	err = rm.ensureRegistryImage(ctx)
	if err != nil {
		return fmt.Errorf("failed to ensure registry image: %w", err)
	}

	// Prepare registry resources (volume)
	volumeName, err := rm.prepareRegistryResources(ctx, config)
	if err != nil {
		return fmt.Errorf("failed to prepare registry resources: %w", err)
	}

	// Create and start the container
	return rm.createAndStartContainer(ctx, config, volumeName)
}

// DeleteRegistry removes a registry container and optionally its volume.
// If deleteVolume is true, the associated volume will be removed.
// If the registry is still in use by other clusters, it returns an error.
func (rm *RegistryManager) DeleteRegistry(
	ctx context.Context,
	name, _ string,
	deleteVolume bool,
	networkName string,
	volumeName string,
) error {
	containers, err := rm.listRegistryContainers(ctx, name)
	if err != nil {
		return fmt.Errorf("failed to list registry containers: %w", err)
	}

	if len(containers) == 0 {
		if deleteVolume {
			orphanErr := cleanupOrphanedRegistryVolume(ctx, rm.client, volumeName, name)
			if orphanErr != nil {
				return orphanErr
			}
		}

		return ErrRegistryNotFound
	}

	registryContainer := containers[0]

	trimmedNetwork := strings.TrimSpace(networkName)

	inspect, err := inspectContainer(ctx, rm.client, registryContainer.ID)
	if err != nil {
		return err
	}

	inspect, err = disconnectRegistryNetwork(
		ctx,
		rm.client,
		registryContainer.ID,
		name,
		trimmedNetwork,
		inspect,
	)
	if err != nil {
		return err
	}

	if registryAttachedToOtherClusters(inspect, trimmedNetwork) {
		return nil
	}

	stopErr := rm.stopRegistryContainer(ctx, registryContainer)
	if stopErr != nil {
		return stopErr
	}

	removeErr := rm.client.ContainerRemove(ctx, registryContainer.ID, container.RemoveOptions{})
	if removeErr != nil {
		return fmt.Errorf("failed to remove registry container: %w", removeErr)
	}

	return cleanupRegistryVolume(ctx, rm.client, registryContainer, volumeName, name, deleteVolume)
}

// ListRegistries returns a list of all ksail registry containers.
func (rm *RegistryManager) ListRegistries(ctx context.Context) ([]string, error) {
	containers, err := rm.listAllRegistryContainers(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to list registry containers: %w", err)
	}

	registries := make([]string, 0, len(containers))

	seen := make(map[string]struct{}, len(containers))
	for _, c := range containers {
		name := c.Labels[RegistryLabelKey]
		if name == "" {
			for _, rawName := range c.Names {
				trimmed := strings.TrimPrefix(rawName, "/")
				if trimmed != "" {
					name = trimmed

					break
				}
			}
		}

		if name == "" {
			continue
		}

		if _, exists := seen[name]; exists {
			continue
		}

		seen[name] = struct{}{}
		registries = append(registries, name)
	}

	return registries, nil
}

// DisconnectFromNetwork disconnects a registry container from a specific network.
// This allows the network to be removed without affecting the registry container.
// The registry will continue running and can be reconnected to a network later.
func (rm *RegistryManager) DisconnectFromNetwork(
	ctx context.Context,
	name string,
	networkName string,
) error {
	trimmedNetwork := strings.TrimSpace(networkName)
	if trimmedNetwork == "" {
		return nil // No network specified, nothing to disconnect
	}

	containers, err := rm.listRegistryContainers(ctx, name)
	if err != nil {
		return fmt.Errorf("failed to list registry containers: %w", err)
	}

	if len(containers) == 0 {
		return nil // Registry doesn't exist, nothing to disconnect
	}

	registryContainer := containers[0]

	inspect, err := inspectContainer(ctx, rm.client, registryContainer.ID)
	if err != nil {
		return err
	}

	_, err = disconnectRegistryNetwork(
		ctx,
		rm.client,
		registryContainer.ID,
		name,
		trimmedNetwork,
		inspect,
	)

	return err
}

// DisconnectAllFromNetwork disconnects all KSail registry containers from a specific network.
// This is useful for cleaning up network connections before deleting a cluster network.
// Returns the number of containers that were disconnected.
func (rm *RegistryManager) DisconnectAllFromNetwork(
	ctx context.Context,
	networkName string,
) (int, error) {
	trimmedNetwork := strings.TrimSpace(networkName)
	if trimmedNetwork == "" {
		return 0, nil
	}

	// List all KSail registry containers
	containers, err := rm.listAllRegistryContainers(ctx)
	if err != nil {
		return 0, fmt.Errorf("failed to list registry containers: %w", err)
	}

	if len(containers) == 0 {
		return 0, nil
	}

	disconnectedCount := 0

	for _, registryContainer := range containers {
		inspect, inspectErr := inspectContainer(ctx, rm.client, registryContainer.ID)
		if inspectErr != nil {
			// Container may have been removed, skip it
			continue
		}

		// Check if container is connected to the target network
		if _, connected := inspect.NetworkSettings.Networks[trimmedNetwork]; !connected {
			continue
		}

		// Get container name for the disconnect operation
		containerName := ""
		if label, ok := registryContainer.Labels[RegistryLabelKey]; ok {
			containerName = label
		} else if len(registryContainer.Names) > 0 {
			containerName = strings.TrimPrefix(registryContainer.Names[0], "/")
		}

		_, disconnectErr := disconnectRegistryNetwork(
			ctx,
			rm.client,
			registryContainer.ID,
			containerName,
			trimmedNetwork,
			inspect,
		)
		if disconnectErr != nil {
			return disconnectedCount, fmt.Errorf(
				"failed to disconnect container %s from network: %w",
				containerName,
				disconnectErr,
			)
		}

		disconnectedCount++
	}

	return disconnectedCount, nil
}

// RegistryInfo contains basic information about a registry container.
type RegistryInfo struct {
	Name         string
	ID           string
	IsKSailOwned bool
	// ClusterName is the owning cluster from RegistryClusterLabelKey, or empty for containers
	// created without it (older KSail versions and registries KSail does not manage).
	ClusterName string
	// FoundByLabel is true when the registry was found by that label and not on the cluster's
	// network. It may then serve a cluster of another distribution with the same name.
	FoundByLabel bool
	// VolumeName is the volume that holds the registry's data, or empty when it is not known.
	VolumeName string
}

// ListRegistriesOnNetwork returns all registry containers connected to a specific network.
// This includes both KSail-managed and non-KSail registries (like K3d-managed ones).
// It identifies registries by the "registry" image ancestor.
func (rm *RegistryManager) ListRegistriesOnNetwork(
	ctx context.Context,
	networkName string,
) ([]RegistryInfo, error) {
	trimmedNetwork := strings.TrimSpace(networkName)
	if trimmedNetwork == "" {
		return nil, nil
	}

	// List all containers with registry image (includes non-KSail registries)
	containers, err := rm.listAllRegistryImageContainers(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to list registry containers: %w", err)
	}

	registries := make([]RegistryInfo, 0, len(containers))

	for _, containerInfo := range containers {
		regInfo, ok := rm.extractRegistryInfoIfOnNetwork(ctx, containerInfo, trimmedNetwork)
		if ok {
			registries = append(registries, regInfo)
		}
	}

	return registries, nil
}

// ListRegistriesOfCluster returns the registry containers KSail created for the given cluster, on any
// network or on none. It goes only by KSail's own labels, never by the container's name.
func (rm *RegistryManager) ListRegistriesOfCluster(
	ctx context.Context,
	clusterName string,
) ([]RegistryInfo, error) {
	if clusterName == "" {
		return nil, nil
	}

	containers, err := rm.listAllRegistryImageContainers(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to list registry containers: %w", err)
	}

	registries := make([]RegistryInfo, 0, len(containers))

	for _, summary := range containers {
		_, isKSailOwned := summary.Labels[RegistryLabelKey]
		if !isKSailOwned || summary.Labels[RegistryClusterLabelKey] != clusterName ||
			len(summary.Names) == 0 {
			continue
		}

		registries = append(registries, RegistryInfo{
			Name:         strings.TrimPrefix(summary.Names[0], "/"),
			ID:           summary.ID,
			IsKSailOwned: true,
			ClusterName:  clusterName,
			FoundByLabel: true,
			VolumeName:   dataVolume(summary.Mounts),
		})
	}

	return registries, nil
}

// extractRegistryInfoIfOnNetwork checks if a container is on the target network and returns its info.
func (rm *RegistryManager) extractRegistryInfoIfOnNetwork(
	ctx context.Context,
	containerSummary container.Summary,
	networkName string,
) (RegistryInfo, bool) {
	inspect, inspectErr := inspectContainer(ctx, rm.client, containerSummary.ID)
	if inspectErr != nil {
		return RegistryInfo{}, false
	}

	// Check if container is connected to the target network
	if _, connected := inspect.NetworkSettings.Networks[networkName]; !connected {
		return RegistryInfo{}, false
	}

	// Get container name
	containerName := ""
	if len(containerSummary.Names) > 0 {
		containerName = strings.TrimPrefix(containerSummary.Names[0], "/")
	}

	// Check if KSail-managed
	_, isKSailOwned := containerSummary.Labels[RegistryLabelKey]

	return RegistryInfo{
		Name:         containerName,
		ID:           containerSummary.ID,
		IsKSailOwned: isKSailOwned,
		ClusterName:  containerSummary.Labels[RegistryClusterLabelKey],
		VolumeName:   registryDataVolume(inspect),
	}, true
}

// DeleteRegistriesOnNetwork deletes all registry containers connected to a specific network.
// This is used for cleaning up registries when deleting non-scaffolded clusters.
// If deleteVolumes is true, associated volumes will also be deleted. Like DeleteRegistriesByInfo, it
// returns a KeptVolumesError for the ones that stayed.
func (rm *RegistryManager) DeleteRegistriesOnNetwork(
	ctx context.Context,
	networkName string,
	deleteVolumes bool,
) ([]string, error) {
	registries, err := rm.ListRegistriesOnNetwork(ctx, networkName)
	if err != nil {
		return nil, err
	}

	var kept []KeptRegistryVolume

	deletedNames := make([]string, 0, len(registries))

	for _, reg := range registries {
		// Disconnect from network first
		disconnectErr := rm.DisconnectFromNetwork(ctx, reg.Name, networkName)
		if disconnectErr != nil {
			// Log disconnect failure but continue - the registry may already be disconnected
			// or we may still be able to delete it. This prevents cleanup from failing entirely
			// when a single registry has network issues.
			continue
		}

		deleted, volume := rm.deleteRegistryContainer(ctx, reg, deleteVolumes)
		if deleted {
			deletedNames = append(deletedNames, reg.Name)
		}

		if volume != nil {
			kept = append(kept, *volume)
		}
	}

	return deletedNames, keptVolumesError(kept)
}

// deleteRegistryContainer stops, removes a registry container, and optionally its volume.
// Returns true if the container was successfully deleted, and the volume if that one stayed.
func (rm *RegistryManager) deleteRegistryContainer(
	ctx context.Context,
	reg RegistryInfo,
	deleteVolumes bool,
) (bool, *KeptRegistryVolume) {
	var (
		volumeName string
		volumeErr  error
	)

	// Only the container knows its volume, so ask before it is gone.
	if deleteVolumes {
		volumeName, volumeErr = rm.registryVolumeName(ctx, reg)
	}

	// Stop container
	stopErr := rm.client.ContainerStop(ctx, reg.ID, container.StopOptions{})
	if stopErr != nil {
		return false, nil
	}

	// Remove container
	removeErr := rm.client.ContainerRemove(ctx, reg.ID, container.RemoveOptions{})
	if removeErr != nil {
		return false, nil
	}

	// Without a request to delete it, the name is empty.
	if volumeErr == nil {
		_, volumeErr = removeRegistryVolume(ctx, rm.client, volumeName)
	}

	if volumeErr != nil {
		return true, &KeptRegistryVolume{Registry: reg.Name, Volume: volumeName, Err: volumeErr}
	}

	return true, nil
}

// registryVolumeName returns the volume that holds a registry's data, or "" when it has none. When
// Docker cannot say so now, the volume that was seen when the registry was found counts.
func (rm *RegistryManager) registryVolumeName(
	ctx context.Context,
	reg RegistryInfo,
) (string, error) {
	inspect, err := inspectContainer(ctx, rm.client, reg.ID)
	if err == nil {
		return registryDataVolume(inspect), nil
	}

	if reg.VolumeName != "" {
		return reg.VolumeName, nil
	}

	return "", err
}

// listAllRegistryImageContainers lists all containers using the registry image (any registry).
func (rm *RegistryManager) listAllRegistryImageContainers(
	ctx context.Context,
) ([]container.Summary, error) {
	filterArgs := filters.NewArgs()
	filterArgs.Add("ancestor", RegistryImageName)

	return rm.listRegistryContainersByFilter(ctx, filterArgs)
}

// DeleteRegistriesByInfo deletes registry containers using pre-discovered registry information.
// This is used when registries need to be discovered before cluster deletion (e.g., Talos)
// but deleted afterward, as the network may no longer exist. It returns the names of the deleted
// registries also with a KeptVolumesError, which lists the storage that stayed.
func (rm *RegistryManager) DeleteRegistriesByInfo(
	ctx context.Context,
	registries []RegistryInfo,
	deleteVolumes bool,
) ([]string, error) {
	var kept []KeptRegistryVolume

	deletedNames := make([]string, 0, len(registries))

	for _, reg := range registries {
		deleted, volume := rm.deleteRegistryContainer(ctx, reg, deleteVolumes)
		if deleted {
			deletedNames = append(deletedNames, reg.Name)
		}

		if volume != nil {
			kept = append(kept, *volume)
		}
	}

	return deletedNames, keptVolumesError(kept)
}
