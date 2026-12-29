package talosprovisioner_test

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"sync/atomic"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/devantler-tech/ksail/v7/pkg/client/docker"
	talosconfigmanager "github.com/devantler-tech/ksail/v7/pkg/fsutil/configmanager/talos"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/clusterupdate"
	talosprovisioner "github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/talos"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/network"
	"github.com/docker/docker/api/types/system"
	talosconfig "github.com/siderolabs/talos/pkg/machinery/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

const talosImage = "ghcr.io/siderolabs/talos:"

// clusterRunning is a Docker host with one control plane for every image.
func clusterRunning(t *testing.T, images ...string) *docker.MockAPIClient {
	t.Helper()

	nodes := make([]container.Summary, 0, len(images))
	for index, image := range images {
		nodes = append(nodes, container.Summary{
			Names:  []string{fmt.Sprintf("/test-control-plane-%d", index+1)},
			Image:  image,
			Labels: map[string]string{"talos.type": "controlplane"},
			NetworkSettings: &container.NetworkSettingsSummary{
				Networks: map[string]*network.EndpointSettings{"test": {IPAddress: "192.0.2.1"}},
			},
		})
	}

	client := docker.NewMockAPIClient(t)
	client.EXPECT().ContainerList(mock.Anything, mock.Anything).Return(nodes, nil)

	return client
}

// After a skipped upgrade, the configured version is not the one that the cluster runs.
func TestAddedNodesRunTheTalosVersionOfTheCluster(t *testing.T) {
	t.Parallel()

	const digest = "@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

	for name, test := range map[string]struct {
		running []string
		want    string
	}{
		"one version": {
			running: []string{talosImage + "v1.13.9"}, want: talosImage + "v1.13.9",
		},
		"the lowest of two versions": {
			running: []string{talosImage + "v1.13.10", talosImage + "v1.13.9"},
			want:    talosImage + "v1.13.9",
		},
		"another registry and a digest": {
			running: []string{"registry.example.com:5000/talos:v1.13.9" + digest},
			want:    "registry.example.com:5000/talos:v1.13.9" + digest,
		},
		"an image without a name": {
			running: []string{"sha256:0123456789ab", talosImage + "v1.13.9"},
			want:    talosImage + "v1.13.9",
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			client := clusterRunning(t, test.running...)
			expectNetworks(client, nil)
			client.EXPECT().ContainerCreate(
				mock.Anything,
				mock.MatchedBy(func(config *container.Config) bool {
					return config.Image == test.want
				}),
				mock.Anything, mock.Anything, mock.Anything, mock.Anything,
			).Return(container.CreateResponse{}, errDockerDaemonUnavailable)

			err := talosprovisioner.NewProvisioner(
				createTestTalosConfigs(t, "test"),
				talosprovisioner.NewOptions().WithTalosImage(talosImage+"v1.14.9"),
			).
				WithDockerClient(client).
				WithLogWriter(io.Discard).
				AddDockerNodesForTest(
					t.Context(), "test", talosprovisioner.RoleWorker, 1,
					clusterupdate.NewEmptyUpdateResult(),
				)

			require.ErrorIs(t, err, errDockerDaemonUnavailable)
		})
	}
}

func TestUnreadableTalosVersionIsReported(t *testing.T) {
	t.Parallel()

	var log bytes.Buffer

	client := clusterRunning(t, "sha256:0123456789ab")
	client.EXPECT().Info(mock.Anything).Return(system.Info{KernelVersion: "6.8.0"}, nil)

	err := talosprovisioner.NewProvisioner(createTestTalosConfigs(t, "test"), nil).
		WithDockerClient(client).
		WithLogWriter(&log).
		AddDockerNodesForTest(
			t.Context(), "test", talosprovisioner.RoleWorker, 1,
			clusterupdate.NewEmptyUpdateResult(),
		)

	require.ErrorIs(t, err, talosprovisioner.ErrDockerHostKernelTooOld)
	assert.Contains(
		t,
		log.String(),
		`Cannot read the Talos version of test-control-plane-1 from its image "sha256:0123456789ab"`,
	)
}

// Talos 1.13 cannot read the configuration of Talos 1.14. Update must stop before it sends it to
// a node or creates a node with it.
func TestUpdateStopsWhenTheClusterCannotReadTheConfig(t *testing.T) {
	t.Parallel()

	for name, test := range map[string]struct {
		pinned, running string
		stops           bool
	}{
		"1.14 on 1.13":    {pinned: "v1.14.9", running: "v1.13.9", stops: true},
		"1.14 on 1.14":    {pinned: "v1.14.9", running: "v1.14.0"},
		"1.13 on 1.13":    {pinned: "v1.13.10", running: "v1.13.9"},
		"no pin, on 1.13": {running: "v1.13.9"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			contract, err := talosconfigmanager.ParseVersionContract(test.pinned)
			require.NoError(t, err)

			configs, err := talosconfigmanager.NewDefaultConfigsWithVersionContractAndName(
				"", "test", contract,
			)
			require.NoError(t, err)

			diff := clusterupdate.NewEmptyUpdateResult()
			diff.InPlaceChanges = []clusterupdate.Change{{Field: "cluster.workers"}}

			err = talosprovisioner.NewProvisioner(configs, nil).
				WithDockerClient(clusterRunning(t, talosImage+test.running)).
				WithNodeConfigFetcherForTest(
					func(context.Context, string) (talosconfig.Provider, error) {
						return nil, errDockerDaemonUnavailable
					},
				).
				SyncSecretsFromClusterForTest(
					t.Context(), "test",
					&v1alpha1.ClusterSpec{ControlPlanes: 1},
					&v1alpha1.ClusterSpec{ControlPlanes: 1, Workers: 1},
					diff,
				)

			if test.stops {
				require.ErrorContains(t, err, "it runs v1.13.9. "+
					"Set spec.cluster.talos.version to v1.13.9, then try again")
			} else {
				require.ErrorIs(t, err, errDockerDaemonUnavailable)
			}
		})
	}
}

// The dry run lists what DiffConfig returns, so it must stop there too, but only when the
// upgrade that would solve the problem is skipped.
func TestDiffStopsWhenTheUpgradeToTheConfigIsSkipped(t *testing.T) {
	t.Parallel()

	contract, err := talosconfigmanager.ParseVersionContract("v1.14.0")
	require.NoError(t, err)

	for name, test := range map[string]struct {
		kernel string
		stops  bool
	}{
		"old kernel": {kernel: "6.8.0", stops: true},
		"new kernel": {kernel: "6.15.0"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			configs, err := talosconfigmanager.NewDefaultConfigsWithVersionContractAndName(
				"", "test", contract,
			)
			require.NoError(t, err)

			client := clusterRunning(t, talosImage+"v1.13.9")
			client.EXPECT().Info(mock.Anything).Return(
				system.Info{KernelVersion: test.kernel}, nil,
			)

			talosOptions := v1alpha1.OptionsTalos{Version: "v1.14.0"}
			spec := &v1alpha1.ClusterSpec{ControlPlanes: 1, Talos: talosOptions}

			_, err = talosprovisioner.NewProvisioner(
				configs, talosprovisioner.NewOptions().WithTalosImage(talosImage+"v1.14.0"),
			).
				WithTalosOptions(talosOptions).
				WithDockerClient(client).
				WithLogWriter(io.Discard).
				WithNodeConfigFetcherForTest(
					func(context.Context, string) (talosconfig.Provider, error) {
						return nil, errDockerDaemonUnavailable
					},
				).
				DiffConfig(t.Context(), "test", spec, spec)

			if test.stops {
				require.ErrorContains(t, err, "it runs v1.13.9")
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestDiffRendersUnpinnedDockerConfigForRunningTalos(t *testing.T) {
	t.Parallel()

	const olderRelease = "v1.13.9"

	patches := []talosconfigmanager.Patch{{
		Path:    "cni.yaml",
		Scope:   talosconfigmanager.PatchScopeCluster,
		Content: []byte("cluster:\n  network:\n    cni:\n      name: none\n"),
	}}
	cluster := v1alpha1.NewCluster()
	cluster.Spec.Cluster.Distribution = v1alpha1.DistributionTalos
	cluster.Spec.Cluster.Provider = v1alpha1.ProviderDocker
	cluster.Spec.Cluster.ControlPlanes = 1

	createContract, err := talosconfigmanager.ResolveClusterVersionContract(cluster)
	require.NoError(t, err)
	olderContract, err := talosconfigmanager.ParseVersionContract(olderRelease)
	require.NoError(t, err)
	require.True(t, createContract.MultidocKubernetesConfigSupported())
	require.False(t, olderContract.MultidocKubernetesConfigSupported())

	desired, err := talosconfigmanager.NewDefaultConfigsWithVersionContractAndPatches(
		"",
		createContract,
		patches,
	)
	require.NoError(t, err)
	running, err := talosconfigmanager.NewDefaultConfigsWithVersionContractAndPatches(
		"",
		olderContract,
		patches,
	)
	require.NoError(t, err)

	var fetched atomic.Bool

	provisioner := talosprovisioner.NewProvisioner(desired, nil).
		WithDockerClient(clusterRunning(t, talosImage+olderRelease)).
		WithLogWriter(io.Discard).
		WithNodeConfigFetcherForTest(func(context.Context, string) (talosconfig.Provider, error) {
			fetched.Store(true)

			return running.ControlPlane(), nil
		})

	// The operator passes the original spec, where the Docker provider can be omitted.
	spec := cluster.Spec.Cluster
	spec.Provider = ""

	result, err := provisioner.DiffConfig(t.Context(), "test", &spec, &spec)
	require.NoError(t, err)
	require.True(t, fetched.Load(), "the running config was compared")
	require.NotNil(t, result)
	assert.Empty(t, result.InPlaceChanges)
}
