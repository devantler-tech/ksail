package docker_test

import (
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/client/docker"
	"github.com/docker/docker/api/types/container"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

const (
	leftoverRegistry = "local-local-registry"
	ownVolume        = "local-local-registry-0123456789ab"
)

// registryWithVolume is a registry container on port 5050 that stores its data in volume.
func registryWithVolume(volume string, networks ...string) container.InspectResponse {
	inspect := localRegistryInspect(true, "5050", "5050", networks...)
	inspect.Mounts[0].Name = volume

	return inspect
}

func onPort5051(inspect container.InspectResponse) container.InspectResponse {
	inspect.HostConfig.PortBindings = hostPorts("5051")
	inspect.NetworkSettings.Ports = hostPorts("5051")

	return inspect
}

// A registry that stayed behind must not give its images to a new cluster of another project.
func TestCreateRegistryChecksTheVolumeOfAnExistingRegistry(t *testing.T) {
	t.Parallel()

	for name, test := range map[string]struct {
		existing container.InspectResponse
		replaced bool
		wantErr  error
	}{
		"own volume":            {existing: registryWithVolume(ownVolume, "kind")},
		"old shared volume":     {existing: registryWithVolume("local-registry", "bridge"), replaced: true},
		"volume of another one": {existing: registryWithVolume("other"), replaced: true},
		"old shared volume on a cluster network": {
			existing: registryWithVolume("local-registry", "bridge", "kind"),
			wantErr:  docker.ErrRegistryVolumeMismatch,
		},
		"own volume on another port of a cluster": {
			existing: onPort5051(registryWithVolume(ownVolume, "bridge", "kind")),
			wantErr:  docker.ErrRegistryPortMismatch,
		},
		"another volume and port of a cluster": {
			existing: onPort5051(registryWithVolume("other", "bridge", "kind")),
			wantErr:  docker.ErrRegistryVolumeMismatch,
		},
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
