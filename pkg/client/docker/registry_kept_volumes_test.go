package docker_test

import (
	"errors"
	"testing"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/devantler-tech/ksail/v7/pkg/client/docker"
	"github.com/docker/docker/api/types/container"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

var errDocker = errors.New("docker is out of order")

// The registry is gone after the deletion, so its volume must be named now or never.
func TestDeletingStorageReportsTheVolumeThatStays(t *testing.T) {
	t.Parallel()

	for name, test := range map[string]struct {
		knownVolume string
		inspectErr  error
		removeErr   error
		wantVolume  string
		wantInUse   bool
		kept        bool
	}{
		"removed":       {},
		"already gone":  {removeErr: cerrdefs.ErrNotFound},
		"removal fails": {removeErr: errDocker, kept: true, wantVolume: ownVolume},
		"used by another container": {
			removeErr: cerrdefs.ErrConflict, kept: true, wantVolume: ownVolume, wantInUse: true,
		},
		"inspection fails, volume known":   {inspectErr: errDocker, knownVolume: ownVolume},
		"inspection fails, volume unknown": {inspectErr: errDocker, kept: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			mockClient, manager, ctx := setupTestRegistryManager(t)

			mockClient.EXPECT().
				ContainerInspect(ctx, "leftover").
				Return(registryWithVolume(ownVolume), test.inspectErr).
				Once()
			mockClient.EXPECT().ContainerStop(ctx, "leftover", mock.Anything).Return(nil).Once()
			mockClient.EXPECT().ContainerRemove(ctx, "leftover", mock.Anything).Return(nil).Once()

			if test.inspectErr == nil || test.knownVolume != "" {
				mockClient.EXPECT().
					VolumeRemove(ctx, ownVolume, false).
					Return(test.removeErr).
					Once()
			}

			deleted, err := manager.DeleteRegistriesByInfo(ctx, []docker.RegistryInfo{
				{Name: leftoverRegistry, ID: "leftover", VolumeName: test.knownVolume},
			}, true)
			assert.Equal(t, []string{leftoverRegistry}, deleted)

			if !test.kept {
				require.NoError(t, err)

				return
			}

			var keptErr *docker.KeptVolumesError

			require.ErrorAs(t, err, &keptErr)
			require.Len(t, keptErr.Volumes, 1)
			assert.Equal(t, leftoverRegistry, keptErr.Volumes[0].Registry)
			assert.Equal(t, test.wantVolume, keptErr.Volumes[0].Volume)
			assert.Equal(t, test.wantInUse, keptErr.Volumes[0].InUse())
			require.ErrorContains(t, err, leftoverRegistry)
		})
	}
}

// One volume that stays must not keep the other registries from being deleted.
func TestDeletingStorageGoesOnAfterAVolumeThatStays(t *testing.T) {
	t.Parallel()

	mockClient, manager, ctx := setupTestRegistryManager(t)

	registries := []docker.RegistryInfo{{Name: "first", ID: "1"}, {Name: "second", ID: "2"}}
	for _, registry := range registries {
		mockClient.EXPECT().
			ContainerInspect(ctx, registry.ID).
			Return(registryWithVolume(registry.Name), nil).
			Once()
		mockClient.EXPECT().ContainerStop(ctx, registry.ID, mock.Anything).Return(nil).Once()
		mockClient.EXPECT().
			ContainerRemove(ctx, registry.ID, container.RemoveOptions{}).
			Return(nil).
			Once()
	}

	mockClient.EXPECT().VolumeRemove(ctx, "first", false).Return(errDocker).Once()
	mockClient.EXPECT().VolumeRemove(ctx, "second", false).Return(nil).Once()

	deleted, err := manager.DeleteRegistriesByInfo(ctx, registries, true)
	require.Error(t, err)
	assert.Equal(t, []string{"first", "second"}, deleted)
	assert.NotContains(t, err.Error(), "second")
}

// K3d deletes the registry it made together with the cluster, so it is gone when KSail comes to it.
func TestDeletingARegistryThatIsAlreadyGoneSucceeds(t *testing.T) {
	t.Parallel()

	for name, test := range map[string]struct {
		stopErr   error
		removeErr error
	}{
		"before it is stopped": {stopErr: cerrdefs.ErrNotFound, removeErr: cerrdefs.ErrNotFound},
		"after it is stopped":  {removeErr: cerrdefs.ErrNotFound},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			mockClient, manager, ctx := setupTestRegistryManager(t)

			mockClient.EXPECT().
				ContainerInspect(ctx, "gone").
				Return(container.InspectResponse{}, cerrdefs.ErrNotFound).
				Once()
			mockClient.EXPECT().
				ContainerStop(ctx, "gone", mock.Anything).
				Return(test.stopErr).
				Once()
			mockClient.EXPECT().
				ContainerRemove(ctx, "gone", mock.Anything).
				Return(test.removeErr).
				Once()
			mockClient.EXPECT().VolumeRemove(ctx, ownVolume, false).Return(nil).Once()

			deleted, err := manager.DeleteRegistriesByInfo(ctx, []docker.RegistryInfo{
				{Name: leftoverRegistry, ID: "gone", VolumeName: ownVolume},
			}, true)

			require.NoError(t, err)
			assert.Equal(t, []string{leftoverRegistry}, deleted)
		})
	}
}
