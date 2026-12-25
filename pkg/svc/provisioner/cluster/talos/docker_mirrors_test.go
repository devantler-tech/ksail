package talosprovisioner_test

import (
	"context"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/devantler-tech/ksail/v7/pkg/client/docker"
	talosconfigmanager "github.com/devantler-tech/ksail/v7/pkg/fsutil/configmanager/talos"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/clusterupdate"
	talosprovisioner "github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/talos"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/network"
	talosconfig "github.com/siderolabs/talos/pkg/machinery/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

// Create puts the cluster name in front of the mirror names. The project files do not have it,
// so a node added later must take the mirrors from the running cluster.
func TestAddedDockerNodeUsesTheMirrorsOfTheCluster(t *testing.T) {
	t.Parallel()

	const (
		clusterName = "mirrored"
		mirror      = "http://mirrored-ghcr.io:5000"
	)

	running := createTestTalosConfigs(t, clusterName)
	require.NoError(t, running.ApplyMirrorRegistries([]talosconfigmanager.MirrorRegistry{
		{Host: "ghcr.io", Endpoints: []string{mirror}, Username: "user", Password: "secret"},
	}))

	project := createTestTalosConfigs(t, clusterName)
	require.NoError(t, project.ApplyMirrorRegistries([]talosconfigmanager.MirrorRegistry{
		{Host: "ghcr.io", Endpoints: []string{"http://ghcr.io:5000"}},
	}))

	client := docker.NewMockAPIClient(t)
	client.EXPECT().ContainerList(mock.Anything, mock.Anything).Return(
		[]container.Summary{
			{
				Names:  []string{"/mirrored-control-plane-1"},
				Labels: map[string]string{"talos.type": "controlplane"},
				NetworkSettings: &container.NetworkSettingsSummary{
					Networks: map[string]*network.EndpointSettings{
						clusterName: {IPAddress: "192.0.2.1"},
					},
				},
			},
		}, nil,
	)

	provisioner := talosprovisioner.NewProvisioner(project, nil).
		WithDockerClient(client).
		WithNodeConfigFetcherForTest(
			func(context.Context, string) (talosconfig.Provider, error) {
				return running.ControlPlane(), nil
			},
		)

	diff := clusterupdate.NewEmptyUpdateResult()
	diff.InPlaceChanges = append(diff.InPlaceChanges, clusterupdate.Change{
		Field: "cluster.workers", Category: clusterupdate.ChangeCategoryInPlace,
	})

	require.NoError(t, provisioner.SyncSecretsFromClusterForTest(
		t.Context(),
		clusterName,
		&v1alpha1.ClusterSpec{
			ControlPlanes: 1,
		},
		&v1alpha1.ClusterSpec{ControlPlanes: 1, Workers: 1},
		diff,
	))

	for _, role := range []string{talosprovisioner.RoleWorker, talosprovisioner.RoleControlPlane} {
		config := provisioner.ConfigForRoleForTest(role)
		require.NotNil(t, config)

		//nolint:staticcheck // MachineRegistries is deprecated but still functional in Talos v1.x
		registries := config.RawV1Alpha1().MachineConfig.MachineRegistries
		require.Contains(t, registries.RegistryMirrors, "ghcr.io")
		assert.Equal(t, []string{mirror}, registries.RegistryMirrors["ghcr.io"].MirrorEndpoints)
		assert.Equal(t, "user", registries.RegistryConfig["ghcr.io"].RegistryAuth.RegistryUsername)
	}
}
