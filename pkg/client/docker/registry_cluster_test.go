package docker_test

import (
	"context"
	"testing"

	docker "github.com/devantler-tech/ksail/v7/pkg/client/docker"
	"github.com/docker/docker/api/types/container"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

// TestListRegistriesOfCluster checks that only KSail's own labels decide, and that the volume is
// known, so that a delete can tell the user when it keeps one that all projects shared.
func TestListRegistriesOfCluster(t *testing.T) {
	t.Parallel()

	summary := func(name string, labels map[string]string) container.Summary {
		return container.Summary{
			ID: name + "-id", Names: []string{"/" + name}, Image: docker.RegistryImageName,
			Labels: labels,
			Mounts: []container.MountPoint{
				{Destination: docker.RegistryDataPath, Name: name + "-data"},
			},
		}
	}

	client := docker.NewMockAPIClient(t)
	client.EXPECT().ContainerList(mock.Anything, mock.Anything).Return([]container.Summary{
		summary("demo-docker.io", map[string]string{
			docker.RegistryLabelKey:        "demo-docker.io",
			docker.RegistryClusterLabelKey: "demo",
		}),
		summary("demo-two-docker.io", map[string]string{
			docker.RegistryLabelKey:        "demo-two-docker.io",
			docker.RegistryClusterLabelKey: "demo-two",
		}),
		summary("demo-mine", nil),
	}, nil)

	manager, err := docker.NewRegistryManager(client)
	require.NoError(t, err)

	registries, err := manager.ListRegistriesOfCluster(context.Background(), "demo")
	require.NoError(t, err)
	assert.Equal(t, []docker.RegistryInfo{{
		Name: "demo-docker.io", ID: "demo-docker.io-id", IsKSailOwned: true, ClusterName: "demo",
		FoundByLabel: true, VolumeName: "demo-docker.io-data",
	}}, registries)
}
