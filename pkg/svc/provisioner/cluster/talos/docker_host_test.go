package talosprovisioner_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/client/docker"
	talosconfigmanager "github.com/devantler-tech/ksail/v7/pkg/fsutil/configmanager/talos"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/clusterupdate"
	talosprovisioner "github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/talos"
	"github.com/docker/docker/api/types"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/system"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

var errInfoUnavailable = errors.New("info unavailable")

func TestNodeImage(t *testing.T) {
	t.Parallel()

	assert.Equal(t, talosconfigmanager.DefaultTalosImage, talosprovisioner.NodeImage(" "))
	assert.Equal(t, "ghcr.io/siderolabs/talos:v1.13.10", talosprovisioner.NodeImage("v1.13.10"))
	assert.Equal(t, "ghcr.io/siderolabs/talos:v1.13.10", talosprovisioner.NodeImage(" 1.13.10 "))
}

func TestCheckDockerHostKernel(t *testing.T) {
	t.Parallel()

	const newImage = "ghcr.io/siderolabs/talos:v1.14.0"

	for name, testCase := range map[string]struct {
		image, kernel string
		refused       bool
	}{
		"Ubuntu 24.04":              {newImage, "6.8.0-117-generic", true},
		"Debian 13":                 {newImage, "6.12.48+deb13-amd64", true},
		"last kernel that fails":    {newImage, "6.14.11", true},
		"older major version":       {newImage, "5.19.0", true},
		"image with a digest":       {newImage + "@sha256:abc", "6.8.0", true},
		"default image":             {talosconfigmanager.DefaultTalosImage, "6.8.0", true},
		"image without a version":   {"localhost:5000/talos", "6.8.0", true},
		"first kernel that works":   {newImage, "6.15.0", false},
		"release candidate":         {newImage, "6.15-rc1", false},
		"next major version":        {newImage, "7.0.3", false},
		"Docker Desktop":            {newImage, "6.17.8-linuxkit", false},
		"unreadable kernel version": {newImage, "unknown", false},
		"Docker reports no version": {newImage, "", false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			client := docker.NewMockAPIClient(t)
			client.EXPECT().Info(mock.Anything).
				Return(system.Info{KernelVersion: testCase.kernel}, nil)

			err := talosprovisioner.CheckDockerHostKernel(
				context.Background(), client, testCase.image, io.Discard,
			)
			if !testCase.refused {
				require.NoError(t, err)

				return
			}

			require.ErrorIs(t, err, talosprovisioner.ErrDockerHostKernelTooOld)
			require.ErrorContains(t, err, "need Linux 6.15 or newer")
			require.ErrorContains(t, err, "runs on Linux "+testCase.kernel+";")
		})
	}
}

// Talos 1.13 starts on older kernels, so the host is not even asked.
func TestCheckDockerHostKernelAcceptsOlderTalos(t *testing.T) {
	t.Parallel()

	err := talosprovisioner.CheckDockerHostKernel(
		context.Background(),
		docker.NewMockAPIClient(t),
		"ghcr.io/siderolabs/talos:v1.13.10",
		io.Discard,
	)

	require.NoError(t, err)
}

func TestCheckDockerHostKernelOnlyWarnsWhenTheVersionIsUnknown(t *testing.T) {
	t.Parallel()

	for name, answer := range map[string]struct {
		info system.Info
		err  error
	}{
		"failed request":     {system.Info{}, errInfoUnavailable},
		"unreadable version": {system.Info{KernelVersion: "unknown"}, nil},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			client := docker.NewMockAPIClient(t)
			client.EXPECT().Info(mock.Anything).Return(answer.info, answer.err)

			var output bytes.Buffer

			err := talosprovisioner.CheckDockerHostKernel(
				context.Background(), client, "ghcr.io/siderolabs/talos:v1.14.0", &output,
			)

			require.NoError(t, err)
			assert.Contains(t, output.String(), "Talos 1.14 and newer need Linux 6.15 or newer")
		})
	}
}

// refusingHost is a Docker host with an old kernel and no nodes. Any request that pulls an
// image or creates something fails the test.
func refusingHost(t *testing.T) *docker.MockAPIClient {
	t.Helper()

	client := docker.NewMockAPIClient(t)
	client.EXPECT().Info(mock.Anything).Return(system.Info{KernelVersion: "6.8.0"}, nil)

	return client
}

func TestProvisionerCreateStopsWhenTheKernelIsTooOld(t *testing.T) {
	t.Parallel()

	client := refusingHost(t)
	client.EXPECT().Ping(mock.Anything).Return(types.Ping{}, nil)
	client.EXPECT().ContainerList(mock.Anything, mock.Anything).Return(nil, nil)

	err := talosprovisioner.NewProvisioner(createTestTalosConfigs(t, "test"), nil).
		WithDockerClient(client).
		WithLogWriter(io.Discard).
		WithKernelModuleLoaderForTest(noopKernelModuleLoader).
		Create(context.Background(), "test")

	require.ErrorIs(t, err, talosprovisioner.ErrDockerHostKernelTooOld)
}

func TestAddingNodesStopsWhenTheKernelIsTooOld(t *testing.T) {
	t.Parallel()

	client := refusingHost(t)
	client.EXPECT().ContainerList(mock.Anything, mock.Anything).Return(nil, nil)

	err := talosprovisioner.NewProvisioner(createTestTalosConfigs(t, "test"), nil).
		WithDockerClient(client).
		WithLogWriter(io.Discard).
		AddDockerNodesForTest(
			context.Background(), "test", talosprovisioner.RoleWorker, 1,
			clusterupdate.NewEmptyUpdateResult(),
		)

	require.ErrorIs(t, err, talosprovisioner.ErrDockerHostKernelTooOld)
}

// After a skipped upgrade, the configured version is not the one that the cluster runs.
func TestAddedNodesRunTheTalosVersionOfTheCluster(t *testing.T) {
	t.Parallel()

	const running = "ghcr.io/siderolabs/talos:v1.13.9"

	// It does not ask for the kernel: every supported host can run Talos 1.13.
	client := docker.NewMockAPIClient(t)
	client.EXPECT().ContainerList(mock.Anything, mock.Anything).Return(
		[]container.Summary{{Names: []string{"/test-control-plane-1"}, Image: running}}, nil,
	)
	client.EXPECT().ContainerCreate(
		mock.Anything,
		mock.MatchedBy(func(config *container.Config) bool { return config.Image == running }),
		mock.Anything, mock.Anything, mock.Anything, mock.Anything,
	).Return(container.CreateResponse{}, errDockerDaemonUnavailable)

	err := talosprovisioner.NewProvisioner(
		createTestTalosConfigs(t, "test"),
		talosprovisioner.NewOptions().WithTalosImage("ghcr.io/siderolabs/talos:v1.14.9"),
	).
		WithDockerClient(client).
		WithLogWriter(io.Discard).
		AddDockerNodesForTest(
			t.Context(), "test", talosprovisioner.RoleWorker, 1,
			clusterupdate.NewEmptyUpdateResult(),
		)

	require.ErrorIs(t, err, errDockerDaemonUnavailable)
}

// Talos 1.13 and older stop during boot unless these folders are volumes. Newer versions
// mount them themselves, so they must not get them.
func TestOlderTalosNodesGetTheFoldersTheyExpect(t *testing.T) {
	t.Parallel()

	legacy := []string{"/etc/cni", "/etc/kubernetes", "/usr/libexec/kubernetes"}

	for name, nodeTargets := range map[string]func(t *testing.T, image string) []string{
		"created with the cluster": createdNodeMountTargetsForTest,
		"added later":              addedNodeMountTargetsForTest,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			assert.Subset(t, nodeTargets(t, "ghcr.io/siderolabs/talos:v1.13.10"), legacy)

			for _, path := range legacy {
				assert.NotContains(t, nodeTargets(t, "ghcr.io/siderolabs/talos:v1.14.0"), path)
			}
		})
	}
}

func addedNodeMountTargetsForTest(_ *testing.T, image string) []string {
	return talosprovisioner.AddedNodeMountTargetsForTest(image)
}

func createdNodeMountTargetsForTest(t *testing.T, image string) []string {
	t.Helper()

	options := talosprovisioner.NewOptions().
		WithTalosImage(image).
		WithControlPlaneNodes(1).
		WithWorkerNodes(1)

	nodes, err := talosprovisioner.CreatedNodeMountTargetsForTest(
		talosprovisioner.NewProvisioner(createTestTalosConfigs(t, "test"), options),
	)
	require.NoError(t, err)
	require.Len(t, nodes, 2)
	require.Equal(t, nodes[0], nodes[1], "control planes and workers need the same folders")

	return nodes[0]
}
