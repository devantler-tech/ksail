//nolint:testpackage // Shares the test helpers of this package.
package mirrorregistry

import (
	"bytes"
	"context"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	dockerclient "github.com/devantler-tech/ksail/v7/pkg/client/docker"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/network"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

const keptVolumeRegistry = "local-local-registry"

// registryBeingDeleted is a Docker with one registry that stores its images in volume.
func registryBeingDeleted(t *testing.T, volume string) *dockerclient.MockAPIClient {
	t.Helper()

	client := dockerclient.NewMockAPIClient(t)
	client.EXPECT().ContainerList(mock.Anything, mock.Anything).Return([]container.Summary{{
		ID: "id", Names: []string{"/" + keptVolumeRegistry},
		Labels: map[string]string{dockerclient.RegistryLabelKey: keptVolumeRegistry},
	}}, nil)
	client.EXPECT().ContainerInspect(mock.Anything, "id").Return(container.InspectResponse{
		ContainerJSONBase: &container.ContainerJSONBase{ID: "id"},
		Mounts: []container.MountPoint{
			{Destination: dockerclient.RegistryDataPath, Name: volume},
		},
		NetworkSettings: &container.NetworkSettings{
			Networks: map[string]*network.EndpointSettings{"kind": {}},
		},
	}, nil)
	client.EXPECT().ContainerStop(mock.Anything, "id", mock.Anything).Return(nil).Once()
	client.EXPECT().ContainerRemove(mock.Anything, "id", mock.Anything).Return(nil).Once()

	return client
}

// A cluster of an earlier version stores its images in a volume that all projects shared. Deleting
// it with its storage must keep that volume, and say so.
func TestDeletingAClusterOfAnEarlierVersionKeepsTheSharedVolume(t *testing.T) {
	t.Parallel()

	for name, test := range map[string]struct {
		volume        string
		deleteStorage bool
		removed       bool
		reported      bool
	}{
		"shared volume": {
			volume: dockerclient.SharedRegistryVolumeName, deleteStorage: true, reported: true,
		},
		"shared volume, storage not asked for": {volume: dockerclient.SharedRegistryVolumeName},
		"own volume": {
			volume: keptVolumeRegistry + "-0123456789ab", deleteStorage: true, removed: true,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			client := registryBeingDeleted(t, test.volume)

			// The mock fails on a removal that is not expected here.
			if test.removed {
				client.EXPECT().VolumeRemove(mock.Anything, test.volume, false).Return(nil).Once()
			}

			var out bytes.Buffer

			cmd := &cobra.Command{}
			cmd.SetContext(context.Background())
			cmd.SetOut(&out)

			err := CleanupRegistriesByNetwork(
				cmd, nil, v1alpha1.DistributionVanilla, "local", test.deleteStorage, nil,
				CleanupDependencies{
					DockerInvoker: func(_ *cobra.Command, run func(dockerclient.Client) error) error {
						return run(client)
					},
				},
			)
			require.NoError(t, err)
			assert.Contains(t, out.String(), keptVolumeRegistry)

			if test.reported {
				assert.Contains(t, out.String(), "docker volume rm local-registry")
			} else {
				assert.NotContains(t, out.String(), "docker volume rm")
			}
		})
	}
}
