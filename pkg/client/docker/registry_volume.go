package docker

import (
	"context"
	"errors"
	"fmt"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/network"
)

// SharedRegistryVolumeName is the volume in which earlier versions kept the images of the local
// registries of all projects. It may hold images of other projects, so it is never deleted.
const SharedRegistryVolumeName = "local-registry"

// ErrRegistryVolumeMismatch is returned when a registry that a cluster may use holds the images of
// another project, of this project in another folder, or of an earlier version.
var ErrRegistryVolumeMismatch = errors.New("existing registry holds images of another cluster")

// keepsVolume reports whether an existing registry container stores its data in the volume of the
// config. If not, it removes the container and keeps its volume, so that a new cluster does not start
// with images of another project. A container that a cluster may use is not removed; that is an error.
func (rm *RegistryManager) keepsVolume(
	ctx context.Context,
	existing container.Summary,
	config RegistryConfig,
) (bool, error) {
	// Mirrors only cache public images, and share them on purpose.
	if config.UpstreamURL != "" || config.VolumeName == "" {
		return true, nil
	}

	inspect, err := inspectContainer(ctx, rm.client, existing.ID)
	if err != nil {
		return false, err
	}

	volume := registryDataVolume(inspect)
	inUse := onClusterNetwork(inspect)

	// A running cluster of an earlier version keeps its registry until it is created again.
	if volume == rm.resolveVolumeName(config) || (inUse && volume == SharedRegistryVolumeName) {
		return true, nil
	}

	if inUse {
		return false, fmt.Errorf(
			"%w: %s\n"+
				"- delete the cluster it belongs to with 'ksail cluster delete', or give this "+
				"cluster another name\n"+
				"- if that cluster is gone, run 'docker rm -f %s'; this keeps the images",
			ErrRegistryVolumeMismatch, config.Name, config.Name,
		)
	}

	err = rm.client.ContainerRemove(ctx, existing.ID, container.RemoveOptions{Force: true})
	if err != nil && !cerrdefs.IsNotFound(err) {
		return false, fmt.Errorf("failed to replace registry %s: %w", config.Name, err)
	}

	return false, nil
}

// registryDataVolume returns the name of the volume that holds the data of a registry container.
func registryDataVolume(inspect container.InspectResponse) string {
	for _, mount := range inspect.Mounts {
		if mount.Destination == RegistryDataPath {
			return mount.Name
		}
	}

	return ""
}

// onClusterNetwork reports whether the container is on a network other than Docker's own. KSail
// connects a registry to the network of its cluster.
func onClusterNetwork(inspect container.InspectResponse) bool {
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
