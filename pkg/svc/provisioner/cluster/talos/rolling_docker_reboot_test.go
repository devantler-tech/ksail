package talosprovisioner_test

import (
	"context"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/client/docker"
	talosprovisioner "github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/talos"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/filters"
	"github.com/docker/docker/api/types/network"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func TestRestartDockerNodeStartsInventoriedContainerAfterCancellation(t *testing.T) {
	t.Parallel()

	const clusterName, containerID = "reboot-test", "control-plane-id"

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	client := docker.NewMockAPIClient(t)
	client.EXPECT().ContainerList(ctx, container.ListOptions{
		All: true,
		Filters: filters.NewArgs(
			filters.Arg("label", talosprovisioner.LabelTalosClusterName+"="+clusterName),
		),
	}).Return([]container.Summary{{
		ID:    containerID,
		Names: []string{"/reboot-test-control-plane-1"},
		NetworkSettings: &container.NetworkSettingsSummary{
			Networks: map[string]*network.EndpointSettings{clusterName: {IPAddress: "192.0.2.1"}},
		},
	}}, nil).Once()
	inspect := client.EXPECT().ContainerInspect(ctx, containerID).Return(container.InspectResponse{
		ContainerJSONBase: &container.ContainerJSONBase{ID: containerID},
	}, nil).Once()
	stop := client.EXPECT().ContainerStop(mock.Anything, containerID, mock.Anything).
		Run(func(stopCtx context.Context, _ string, options container.StopOptions) {
			require.NotNil(t, options.Timeout)
			assert.Positive(t, *options.Timeout)
			cancel()
			assert.NoError(t, stopCtx.Err())
		}).Return(nil).Once().NotBefore(inspect)
	client.EXPECT().ContainerStart(mock.Anything, containerID, container.StartOptions{}).
		Run(func(startCtx context.Context, _ string, _ container.StartOptions) {
			assert.NoError(t, startCtx.Err(), "restore the node before returning the cancellation")
			_, bounded := startCtx.Deadline()
			assert.True(t, bounded)
		}).Return(nil).Once().NotBefore(stop)

	provisioner := talosprovisioner.NewProvisioner(nil, nil).WithDockerClient(client)
	nodes, err := talosprovisioner.DockerNodesByRoleForTest(provisioner, ctx, clusterName)
	require.NoError(t, err)
	require.Len(t, nodes, 1)
	assert.Equal(t, containerID, nodes[0].DockerContainerID)

	err = talosprovisioner.RestartDockerNodeForTest(provisioner, ctx, nodes[0])
	require.ErrorIs(t, err, context.Canceled)
}

func TestRestartDockerNodeRejectsDifferentContainer(t *testing.T) {
	t.Parallel()

	const containerID = "inventoried-id"

	client := docker.NewMockAPIClient(t)
	client.EXPECT().ContainerInspect(t.Context(), containerID).Return(container.InspectResponse{
		ContainerJSONBase: &container.ContainerJSONBase{ID: "different-id"},
	}, nil).Once()

	provisioner := talosprovisioner.NewProvisioner(nil, nil).WithDockerClient(client)
	err := talosprovisioner.RestartDockerNodeForTest(
		provisioner, t.Context(), talosprovisioner.NodeWithRoleForTest{DockerContainerID: containerID},
	)
	require.ErrorContains(t, err, "Docker inspect did not return that ID")
}

func TestRestartDockerNodeDoesNotStartAfterStopError(t *testing.T) {
	t.Parallel()

	const containerID = "inventoried-id"

	client := docker.NewMockAPIClient(t)
	client.EXPECT().ContainerInspect(t.Context(), containerID).Return(container.InspectResponse{
		ContainerJSONBase: &container.ContainerJSONBase{ID: containerID},
	}, nil).Once()
	client.EXPECT().ContainerStop(mock.Anything, containerID, mock.Anything).
		Return(context.DeadlineExceeded).Once()

	provisioner := talosprovisioner.NewProvisioner(nil, nil).WithDockerClient(client)
	err := talosprovisioner.RestartDockerNodeForTest(
		provisioner, t.Context(), talosprovisioner.NodeWithRoleForTest{DockerContainerID: containerID},
	)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.ErrorContains(t, err, "stop Docker Talos node for restart")
}
