package docker_test

import (
	"context"
	"errors"
	"testing"

	docker "github.com/devantler-tech/ksail/v7/pkg/client/docker"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/volume"
	"github.com/docker/go-connections/nat"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

const (
	localRegistryName = "demo-local-registry"
	leftoverID        = "leftover-id"
	replacementID     = "replacement-id"
)

// errPortAllocated is the text Docker 29 returned for a taken port.
var errPortAllocated = errors.New(
	"Error response from daemon: failed to set up container networking: driver failed programming " +
		"external connectivity on endpoint demo-local-registry (c8255d9c): " +
		"Bind for 127.0.0.1:5051 failed: port is already allocated",
)

func localRegistryConfig(port int) docker.RegistryConfig {
	return docker.RegistryConfig{
		Name:        localRegistryName,
		Port:        port,
		ClusterName: "demo",
		VolumeName:  "local-registry",
	}
}

func hostPorts(port string) nat.PortMap {
	return nat.PortMap{
		docker.RegistryContainerPort: {{HostIP: docker.RegistryHostIP, HostPort: port}},
	}
}

// localRegistryInspect describes a registry created with the configured port. An empty published
// port means that Docker does not publish it.
func localRegistryInspect(
	running bool,
	configured, published string,
	networks ...string,
) container.InspectResponse {
	inspect := newInspectResponse(networks...)
	inspect.State = &container.State{Running: running}
	inspect.HostConfig = &container.HostConfig{PortBindings: hostPorts(configured)}
	inspect.Mounts = []container.MountPoint{
		{Destination: docker.RegistryDataPath, Name: "local-registry"},
	}

	if published != "" {
		inspect.NetworkSettings.Ports = hostPorts(published)
	}

	return inspect
}

func expectForceRemove(mockClient *docker.MockAPIClient, containerID string, returnErr error) {
	mockClient.EXPECT().
		ContainerRemove(
			mock.MatchedBy(func(ctx context.Context) bool { return ctx.Err() == nil }),
			containerID,
			mock.MatchedBy(func(opts container.RemoveOptions) bool {
				return opts.Force && !opts.RemoveVolumes
			}),
		).
		Return(returnErr).
		Once()
}

func expectLocalRegistryStart(
	mockClient *docker.MockAPIClient,
	containerID, hostPort string,
	startErr error,
) {
	mockClient.EXPECT().
		VolumeInspect(mock.Anything, "local-registry").
		Return(volume.Volume{}, nil).
		Once()
	mockClient.EXPECT().
		ContainerCreate(
			mock.Anything,
			mock.Anything,
			mock.MatchedBy(func(config *container.HostConfig) bool {
				bindings := config.PortBindings[docker.RegistryContainerPort]

				return len(bindings) == 1 && bindings[0].HostPort == hostPort
			}),
			mock.Anything,
			mock.Anything,
			localRegistryName,
		).
		Return(container.CreateResponse{ID: containerID}, nil).
		Once()
	mockClient.EXPECT().
		ContainerStart(mock.Anything, containerID, mock.Anything).
		Return(startErr).
		Once()
}

// TestCreateRegistry_PortTakenThenAnotherPort covers the way back for a user whose port is taken:
// the first try names the port and leaves nothing behind, and the next try with another port works.
func TestCreateRegistry_PortTakenThenAnotherPort(t *testing.T) {
	t.Parallel()

	mockClient, manager, ctx := setupTestRegistryManager(t)

	mockRegistryNotExists(ctx, mockClient)
	mockImageExists(ctx, mockClient)
	expectLocalRegistryStart(mockClient, "first-id", "5051", errPortAllocated)
	mockClient.EXPECT().
		ContainerInspect(mock.Anything, "first-id").
		Return(localRegistryInspect(false, "5051", ""), nil).
		Once()
	expectForceRemove(mockClient, "first-id", nil)

	err := manager.CreateRegistry(ctx, localRegistryConfig(5051))

	require.ErrorIs(t, err, docker.ErrRegistryPortInUse)
	require.ErrorIs(t, err, errPortAllocated)
	require.ErrorContains(t, err, "uses port 5051")
	require.ErrorContains(t, err, "spec.cluster.localRegistry.registry (as localhost:<port>)")

	mockRegistryNotExists(ctx, mockClient)
	mockImageExists(ctx, mockClient)
	expectLocalRegistryStart(mockClient, replacementID, "5052", nil)

	require.NoError(t, manager.CreateRegistry(ctx, localRegistryConfig(5052)))
}

func TestCreateRegistry_FailedStartIsCleanedUpAfterCancel(t *testing.T) {
	t.Parallel()

	mockClient, manager, _ := setupTestRegistryManager(t)
	ctx, cancel := context.WithCancel(t.Context())

	mockRegistryNotExists(ctx, mockClient)
	mockImageExists(ctx, mockClient)
	expectLocalRegistryStart(mockClient, "first-id", "5051", context.Canceled)
	// expectForceRemove accepts only a context that is still alive.
	expectForceRemove(mockClient, "first-id", errRemoveFailed)
	cancel()

	err := manager.CreateRegistry(ctx, localRegistryConfig(5051))

	require.ErrorIs(t, err, context.Canceled)
	require.ErrorIs(t, err, errRemoveFailed, "a failed cleanup must be reported too")
	require.NotErrorIs(t, err, docker.ErrRegistryPortInUse)
}

type existingRegistryCase struct {
	name    string
	inspect container.InspectResponse
	replace bool
	wantErr error
	// wantText is the part of the message that tells the cases apart.
	wantText string
}

// usableRegistryCases are registries that are reused or replaced.
func usableRegistryCases() []existingRegistryCase {
	return []existingRegistryCase{
		{
			name:    "running on the requested port is reused",
			inspect: localRegistryInspect(true, "5052", "5052", "bridge", "kind"),
		},
		{
			name:    "stopped with the requested port is reused",
			inspect: localRegistryInspect(false, "5052", "", "bridge", "kind"),
		},
		{
			name:    "never started with another port is replaced",
			inspect: localRegistryInspect(false, "5051", ""),
			replace: true,
		},
		{
			name:    "never started with the requested port and without a cluster is replaced",
			inspect: localRegistryInspect(false, "5052", ""),
			replace: true,
		},
		{
			// Docker runs a container like this on the second start after a port conflict.
			name:    "running without its port and without a network is replaced",
			inspect: localRegistryInspect(true, "5052", ""),
			replace: true,
		},
		{
			name:    "running on another port without a cluster is replaced",
			inspect: localRegistryInspect(true, "5051", "5051", "bridge"),
			replace: true,
		},
		{
			name:    "another port on Docker's host network is replaced",
			inspect: localRegistryInspect(true, "5051", "", "host"),
			replace: true,
		},
		{
			name:    "another port on Docker's none network is replaced",
			inspect: localRegistryInspect(true, "5051", "", "none"),
			replace: true,
		},
	}
}

// clusterRegistryCases are registries that a cluster still uses.
func clusterRegistryCases() []existingRegistryCase {
	return []existingRegistryCase{
		{
			name:     "another port on a cluster network is kept and reported",
			inspect:  localRegistryInspect(true, "5051", "5051", "bridge", "kind"),
			wantErr:  docker.ErrRegistryPortMismatch,
			wantText: "uses port 5051, but the configuration asks for port 5052",
		},
		{
			name:     "stopped with another port on a cluster network is kept and reported",
			inspect:  localRegistryInspect(false, "5051", "", "demo"),
			wantErr:  docker.ErrRegistryPortMismatch,
			wantText: "uses port 5051, but the configuration asks for port 5052",
		},
		{
			name:     "without its port on a cluster network is kept and does not ask for another port",
			inspect:  localRegistryInspect(true, "5052", "", "kind"),
			wantErr:  docker.ErrRegistryPortMismatch,
			wantText: "Docker does not publish its port 5052",
		},
	}
}

func TestCreateRegistry_ExistingLocalRegistry(t *testing.T) {
	t.Parallel()

	for _, testCase := range append(usableRegistryCases(), clusterRegistryCases()...) {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			mockClient, manager, ctx := setupTestRegistryManager(t)
			mockContainerListOnce(ctx, mockClient, []container.Summary{
				mockRegistryContainer(leftoverID, localRegistryName, "", "running"),
			})
			mockClient.EXPECT().
				ContainerInspect(mock.Anything, leftoverID).
				Return(testCase.inspect, nil).
				Once()

			if testCase.replace {
				expectForceRemove(mockClient, leftoverID, nil)
				mockImageExists(ctx, mockClient)
				expectLocalRegistryStart(mockClient, replacementID, "5052", nil)
			}

			err := manager.CreateRegistry(ctx, localRegistryConfig(5052))

			if testCase.wantErr == nil {
				require.NoError(t, err)

				return
			}

			require.ErrorIs(t, err, testCase.wantErr)
			require.ErrorContains(t, err, testCase.wantText)
			mockClient.AssertNotCalled(
				t,
				"ContainerRemove",
				mock.Anything,
				mock.Anything,
				mock.Anything,
			)
		})
	}
}

// A mirror has no host port of its own, so an existing one is reused without a look at its port.
func TestCreateRegistry_ExistingMirrorIsReused(t *testing.T) {
	t.Parallel()

	mockClient, manager, ctx := setupTestRegistryManager(t)
	config := newTestRegistryConfig()

	mockContainerListOnce(ctx, mockClient, []container.Summary{
		mockRegistryContainer(leftoverID, config.Name, "", "running"),
	})

	// The mock fails on any other call, such as an inspect or a removal.
	require.NoError(t, manager.CreateRegistry(ctx, config))
}

func TestCreateRegistry_RemovalOfLeftover(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		removeErr error
		wantErr   error
	}{
		"a failed removal stops the create": {
			removeErr: errRemoveFailed,
			wantErr:   errRemoveFailed,
		},
		"a container that is gone is no error": {removeErr: testNotFoundError{}},
	}

	for name, testCase := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			mockClient, manager, ctx := setupTestRegistryManager(t)
			mockContainerListOnce(ctx, mockClient, []container.Summary{
				mockRegistryContainer(leftoverID, localRegistryName, "", "created"),
			})
			mockClient.EXPECT().
				ContainerInspect(mock.Anything, leftoverID).
				Return(localRegistryInspect(false, "5051", ""), nil).
				Once()
			expectForceRemove(mockClient, leftoverID, testCase.removeErr)

			if testCase.wantErr == nil {
				mockImageExists(ctx, mockClient)
				expectLocalRegistryStart(mockClient, replacementID, "5052", nil)
			}

			err := manager.CreateRegistry(ctx, localRegistryConfig(5052))

			require.ErrorIs(t, err, testCase.wantErr)
		})
	}
}

// A container that KSail did not create has no KSail label, so the lookup must ask for the label
// and the name conflict must not lead to a removal.
func TestCreateRegistry_ForeignContainerWithSameNameIsKept(t *testing.T) {
	t.Parallel()

	mockClient, manager, ctx := setupTestRegistryManager(t)

	mockClient.EXPECT().
		ContainerList(ctx, mock.MatchedBy(func(opts container.ListOptions) bool {
			return opts.Filters.ExactMatch(
				"label", docker.RegistryLabelKey+"="+localRegistryName,
			) && opts.Filters.Contains("label")
		})).
		Return([]container.Summary{}, nil).
		Once()
	mockImageExists(ctx, mockClient)
	mockClient.EXPECT().
		VolumeInspect(mock.Anything, "local-registry").
		Return(volume.Volume{}, nil).
		Once()
	mockClient.EXPECT().
		ContainerCreate(
			mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, localRegistryName,
		).
		Return(container.CreateResponse{}, errContainerCreateFailed).
		Once()

	err := manager.CreateRegistry(ctx, localRegistryConfig(5051))

	require.ErrorIs(t, err, errContainerCreateFailed)
	mockClient.AssertNotCalled(t, "ContainerRemove", mock.Anything, mock.Anything, mock.Anything)
}

func TestStartRegistryContainer_RecognizesTakenPort(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		message string
		taken   bool
	}{
		"docker engine": {
			message: "Bind for 127.0.0.1:5051 failed: port is already allocated",
			taken:   true,
		},
		"another program": {
			message: "listen tcp4 127.0.0.1:5051: bind: address already in use", taken: true,
		},
		"docker desktop": {
			message: "Ports are not available: exposing port TCP 127.0.0.1:5051", taken: true,
		},
		"other error": {message: "no space left on device"},
	}

	for name, testCase := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			mockClient, _, ctx := setupTestRegistryManager(t)
			startErr := errors.New(testCase.message) //nolint:err113 // the text is what is tested

			mockClient.EXPECT().ContainerStart(ctx, "id", mock.Anything).Return(startErr).Once()

			if testCase.taken {
				mockClient.EXPECT().
					ContainerInspect(ctx, "id").
					Return(container.InspectResponse{}, errNotFound).
					Once()
			}

			err := docker.StartRegistryContainer(ctx, mockClient, "id")

			require.ErrorIs(t, err, startErr)
			assert.Equal(t, testCase.taken, errors.Is(err, docker.ErrRegistryPortInUse))
		})
	}
}
