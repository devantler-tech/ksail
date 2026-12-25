package docker_test

import (
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/client/docker"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/network"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

const (
	leftoverRegistry = "local-local-registry"
	ownVolume        = "local-local-registry-0123456789ab"
)

// registryWithVolume is a registry container that stores its data in volume.
func registryWithVolume(volume string, networks ...string) container.InspectResponse {
	settings := &container.NetworkSettings{Networks: map[string]*network.EndpointSettings{}}
	for _, name := range networks {
		settings.Networks[name] = &network.EndpointSettings{}
	}

	return container.InspectResponse{
		ContainerJSONBase: &container.ContainerJSONBase{ID: "leftover"},
		Mounts: []container.MountPoint{
			{Destination: docker.RegistryDataPath, Name: volume},
		},
		NetworkSettings: settings,
	}
}

// A registry that stayed behind must not give its images to a new cluster of another project.
func TestCreateRegistryChecksTheVolumeOfAnExistingRegistry(t *testing.T) {
	t.Parallel()

	for name, test := range map[string]struct {
		existing container.InspectResponse
		replaced bool
		wantErr  error
	}{
		"own volume":                    {existing: registryWithVolume(ownVolume, "kind")},
		"cluster of an earlier version": {existing: registryWithVolume("local-registry", "bridge", "kind")},
		"old shared volume":             {existing: registryWithVolume("local-registry", "bridge"), replaced: true},
		"volume of another one":         {existing: registryWithVolume("other"), replaced: true},
		"used by a cluster": {
			existing: registryWithVolume("other", "bridge", "kind"),
			wantErr:  docker.ErrRegistryVolumeMismatch,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			mockClient, manager, ctx := setupTestRegistryManager(t)

			mockClient.EXPECT().
				ContainerList(ctx, mock.Anything).
				Return([]container.Summary{{ID: "leftover"}}, nil).
				Once()
			mockClient.EXPECT().ContainerInspect(ctx, "leftover").Return(test.existing, nil).Once()

			if test.replaced {
				// The mock fails on any other call, such as removing the old volume.
				mockClient.EXPECT().
					ContainerRemove(ctx, "leftover", container.RemoveOptions{Force: true}).
					Return(nil).
					Once()
				mockImagePullSequence(ctx, mockClient)
				mockVolumeCreateSequence(ctx, mockClient, ownVolume)
				mockContainerCreateStart(ctx, mockClient, leftoverRegistry, "new")
			}

			err := manager.CreateRegistry(ctx, docker.RegistryConfig{
				Name: leftoverRegistry, Port: 5050, ClusterName: "local", VolumeName: ownVolume,
			})
			require.ErrorIs(t, err, test.wantErr)
		})
	}
}

// The volume that all projects shared may hold images of other projects.
func TestDeletingStorageKeepsTheOldSharedVolume(t *testing.T) {
	t.Parallel()

	mockClient, manager, ctx := setupTestRegistryManager(t)

	mockClient.EXPECT().
		ContainerInspect(ctx, "leftover").
		Return(registryWithVolume(docker.SharedRegistryVolumeName), nil).
		Once()
	mockClient.EXPECT().ContainerStop(ctx, "leftover", mock.Anything).Return(nil).Once()
	mockClient.EXPECT().ContainerRemove(ctx, "leftover", mock.Anything).Return(nil).Once()

	deleted, err := manager.DeleteRegistriesByInfo(
		ctx, []docker.RegistryInfo{{Name: leftoverRegistry, ID: "leftover"}}, true,
	)
	require.NoError(t, err)
	assert.Equal(t, []string{leftoverRegistry}, deleted)
	mockClient.AssertNotCalled(t, "VolumeRemove", mock.Anything, mock.Anything, mock.Anything)
}
