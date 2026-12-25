package docker

import (
	"errors"
	"fmt"

	"github.com/docker/docker/api/types/container"
)

// SharedRegistryVolumeName is the volume in which earlier versions kept the images of the local
// registries of all projects. It may hold images of other projects, so it is never deleted.
const SharedRegistryVolumeName = "local-registry"

// ErrRegistryVolumeMismatch is returned when a registry that a cluster may use holds the images of
// another project, of this project in another folder, or of an earlier version.
var ErrRegistryVolumeMismatch = errors.New("existing registry holds images of another cluster")

// holdsVolume reports whether a registry container stores its data in the volume of the config, so
// that a new cluster does not start with images of another project. A running cluster of an earlier
// version keeps its registry until it is created again.
func (rm *RegistryManager) holdsVolume(
	inspect container.InspectResponse,
	config RegistryConfig,
) bool {
	if config.VolumeName == "" {
		return true
	}

	volume := registryDataVolume(inspect)

	return volume == rm.resolveVolumeName(config) ||
		(volume == SharedRegistryVolumeName && attachedToUserNetwork(inspect))
}

// registryVolumeMismatchError says what to do about a registry with the images of another cluster.
func registryVolumeMismatchError(config RegistryConfig) error {
	return fmt.Errorf(
		"%w: %s\n"+
			"- delete the cluster it belongs to with 'ksail cluster delete', or give this "+
			"cluster another name\n"+
			"- if that cluster is gone, run 'docker rm -f %s'; this keeps the images",
		ErrRegistryVolumeMismatch, config.Name, config.Name,
	)
}

// registryDataVolume returns the name of the volume that holds the data of a registry container.
func registryDataVolume(inspect container.InspectResponse) string {
	return dataVolume(inspect.Mounts)
}

// dataVolume returns the name of the volume that is mounted where a registry keeps its data.
func dataVolume(mounts []container.MountPoint) string {
	for _, mount := range mounts {
		if mount.Destination == RegistryDataPath {
			return mount.Name
		}
	}

	return ""
}
