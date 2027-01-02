package talosprovisioner_test

import (
	"io"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/devantler-tech/ksail/v7/pkg/client/docker"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/clusterupdate"
	talosprovisioner "github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/talos"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/system"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func TestMixedDockerScalingRefusesBeforeRemovingNodes(t *testing.T) {
	t.Parallel()

	client := docker.NewMockAPIClient(t)
	client.EXPECT().ContainerList(mock.Anything, mock.Anything).
		Return([]container.Summary{{
			Names: []string{"/test-control-plane-1"},
			Image: talosprovisioner.NodeImage("v1.14.0"),
		}}, nil).Once()
	client.EXPECT().Info(mock.Anything).
		Return(system.Info{KernelVersion: "6.8.0"}, nil).Once()

	options := talosprovisioner.NewOptions().WithTalosImage(talosprovisioner.NodeImage("v1.13.10"))
	provisioner := talosprovisioner.NewProvisioner(nil, options).
		WithDockerClient(client).
		WithLogWriter(io.Discard)
	diff := clusterupdate.NewEmptyUpdateResult()
	result, err := provisioner.ApplyUpdateChangesForTest(
		t.Context(), "test",
		&v1alpha1.ClusterSpec{ControlPlanes: 3, Workers: 1},
		&v1alpha1.ClusterSpec{ControlPlanes: 1, Workers: 2},
		diff, clusterupdate.NewEmptyUpdateResult(), clusterupdate.UpdateOptions{},
	)

	require.ErrorIs(t, err, talosprovisioner.ErrDockerHostKernelTooOld)
	assert.Empty(t, result.AppliedChanges)
	assert.Empty(t, result.FailedChanges)
}
