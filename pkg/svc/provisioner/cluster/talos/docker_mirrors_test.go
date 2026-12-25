package talosprovisioner_test

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/devantler-tech/ksail/v7/pkg/client/docker"
	talosconfigmanager "github.com/devantler-tech/ksail/v7/pkg/fsutil/configmanager/talos"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/clusterupdate"
	talosprovisioner "github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/talos"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/network"
	talosconfig "github.com/siderolabs/talos/pkg/machinery/config"
	v1alpha1talos "github.com/siderolabs/talos/pkg/machinery/config/types/v1alpha1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

// Create puts the cluster name in front of the mirror names. The project files do not have it,
// so a node added later must take those addresses from the running cluster. Registry settings
// that belong to one role stay with that role.
func TestAddedDockerNodeUsesTheMirrorsOfTheCluster(t *testing.T) {
	t.Parallel()

	const clusterName = "mirrored"

	running := createTestTalosConfigs(t, clusterName)
	require.NoError(t, running.ApplyMirrorRegistries([]talosconfigmanager.MirrorRegistry{
		{
			Host: "ghcr.io", Endpoints: []string{"http://mirrored-ghcr.io:5000"},
			Username: "control-plane-user", Password: "secret",
		},
		{Host: "quay.io", Endpoints: []string{"https://removed.example.com"}},
	}))

	project, err := talosconfigmanager.NewDefaultConfigsWithPatches([]talosconfigmanager.Patch{
		{Path: "mirrors", Scope: talosconfigmanager.PatchScopeCluster, Content: []byte(
			"machine: {registries: {mirrors: {ghcr.io: {endpoints: [\"http://ghcr.io:5000\"]}}}}",
		)},
		{Path: "login", Scope: talosconfigmanager.PatchScopeWorker, Content: []byte(
			"machine: {registries: {config: {registry.example.com: {auth: {username: worker-user}}}}}",
		)},
	})
	require.NoError(t, err)

	provisioner, output := syncWithRunning(t, clusterName, project, running)

	assert.NotContains(t, output, "has no container")

	worker := registriesOf(t, provisioner, talosprovisioner.RoleWorker)
	controlPlane := registriesOf(t, provisioner, talosprovisioner.RoleControlPlane)

	for _, registries := range []v1alpha1talos.RegistriesConfig{worker, controlPlane} {
		require.Contains(t, registries.RegistryMirrors, "ghcr.io")
		assert.Equal(t, []string{"http://mirrored-ghcr.io:5000"},
			registries.RegistryMirrors["ghcr.io"].MirrorEndpoints)
		assert.NotContains(t, registries.RegistryMirrors, "quay.io")
		assert.NotContains(t, registries.RegistryConfig, "ghcr.io")
	}

	require.Contains(t, worker.RegistryConfig, "registry.example.com")
	assert.Equal(t, "worker-user",
		worker.RegistryConfig["registry.example.com"].RegistryAuth.RegistryUsername)
	assert.NotContains(t, controlPlane.RegistryConfig, "registry.example.com")
}

// An older KSail gave the nodes it added an address without the name of the cluster, and that node
// can be the first control plane.
func TestAddedDockerNodeDoesNotGetABrokenMirrorFromTheCluster(t *testing.T) {
	t.Parallel()

	const clusterName = "mirrored"

	project, err := talosconfigmanager.NewDefaultConfigsWithPatches([]talosconfigmanager.Patch{
		{Path: "mirrors", Scope: talosconfigmanager.PatchScopeCluster, Content: []byte(
			"machine: {registries: {mirrors: {" +
				"ghcr.io: {endpoints: [\"http://ghcr.io:5000\"]}, " +
				"quay.io: {endpoints: [\"http://quay.io:5000\"]}, " +
				"docker.io: {endpoints: [\"https://mirror.example.com\"]}}}}",
		)},
	})
	require.NoError(t, err)

	provisioner, output := syncWithRunning(t, clusterName, project, project)
	mirrors := registriesOf(t, provisioner, talosprovisioner.RoleWorker).RegistryMirrors

	assert.Equal(t, []string{"http://mirrored-ghcr.io:5000"}, mirrors["ghcr.io"].MirrorEndpoints)
	assert.Equal(t, []string{"https://mirror.example.com"}, mirrors["docker.io"].MirrorEndpoints)
	assert.Contains(t, output, "The registry mirror for quay.io has no container")
	assert.Equal(t, 1, strings.Count(output, "has no container"))
}

// syncWithRunning reads the running cluster the way update does before it adds a worker, and
// returns the provisioner with the configs that new nodes get, and the output. The cluster has
// registry containers for docker.io and ghcr.io.
func syncWithRunning(
	t *testing.T, clusterName string, project, running *talosconfigmanager.Configs,
) (*talosprovisioner.Provisioner, string) {
	t.Helper()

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
	).Once()
	client.EXPECT().ContainerList(mock.Anything, mock.Anything).Return(
		[]container.Summary{
			{Names: []string{"/mirrored-docker.io"}},
			{Names: []string{"/mirrored-ghcr.io"}},
		}, nil,
	).Once()

	var output bytes.Buffer

	provisioner := talosprovisioner.NewProvisioner(project, nil).
		WithDockerClient(client).
		WithLogWriter(&output).
		WithNodeConfigFetcherForTest(
			func(context.Context, string) (talosconfig.Provider, error) {
				return running.ControlPlane(), nil
			},
		).
		WithAPIEndpointReachabilityCheckForTest(
			func(context.Context, string, time.Duration) error { return nil },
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

	return provisioner, output.String()
}

func registriesOf(
	t *testing.T, provisioner *talosprovisioner.Provisioner, role string,
) v1alpha1talos.RegistriesConfig {
	t.Helper()

	config := provisioner.ConfigForRoleForTest(role)
	require.NotNil(t, config)

	//nolint:staticcheck // MachineRegistries is deprecated but still functional in Talos v1.x
	return config.RawV1Alpha1().MachineConfig.MachineRegistries
}
