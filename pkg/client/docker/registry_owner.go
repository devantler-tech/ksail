package docker

import (
	"context"
	"strings"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/filters"
	k3dtypes "github.com/k3d-io/k3d/v5/pkg/types"
)

// PublishedRegistry is a running registry container that serves a port of this machine.
type PublishedRegistry struct {
	// Name is the container name, such as "dev-local-registry".
	Name string
	// VolumeName is the volume that holds its images, or empty when it is not known.
	VolumeName string
}

// FindRegistryByHostPort returns the registry that KSail, or K3d for KSail, created with a name that
// ends in nameSuffix, and that serves the host port. It returns nil when there is none: something
// else may serve the port.
func (rm *RegistryManager) FindRegistryByHostPort(
	ctx context.Context,
	port int,
	nameSuffix string,
) (*PublishedRegistry, error) {
	filterArgs := filters.NewArgs()
	filterArgs.Add("name", nameSuffix+"$")

	containers, err := rm.listRegistryContainersByFilter(ctx, filterArgs)
	if err != nil {
		return nil, err
	}

	for _, summary := range containers {
		if !publishesRegistryPort(summary, port) || !createdAsRegistry(summary) {
			continue
		}

		for _, name := range summary.Names {
			name = strings.TrimPrefix(name, "/")
			if strings.HasSuffix(name, nameSuffix) {
				return &PublishedRegistry{Name: name, VolumeName: summaryDataVolume(summary)}, nil
			}
		}
	}

	return nil, nil //nolint:nilnil // No such registry is a normal answer, not an error.
}

func publishesRegistryPort(summary container.Summary, port int) bool {
	for _, published := range summary.Ports {
		if published.PrivatePort == DefaultRegistryPort && int(published.PublicPort) == port {
			return true
		}
	}

	return false
}

// createdAsRegistry reports whether KSail or K3d labelled the container as a registry. A container
// that only has a similar name belongs to the user.
func createdAsRegistry(summary container.Summary) bool {
	_, byKSail := summary.Labels[RegistryLabelKey]

	return byKSail || summary.Labels[k3dtypes.LabelRole] == string(k3dtypes.RegistryRole)
}

func summaryDataVolume(summary container.Summary) string {
	for _, mount := range summary.Mounts {
		if mount.Destination == RegistryDataPath {
			return mount.Name
		}
	}

	return ""
}
