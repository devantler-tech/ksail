//nolint:testpackage // Test needs package access for internal helpers.
package mirrorregistry

import (
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	k3dconfigmanager "github.com/devantler-tech/ksail/v7/pkg/fsutil/configmanager/k3d"
	talosconfigmanager "github.com/devantler-tech/ksail/v7/pkg/fsutil/configmanager/talos"
	k3dprovisioner "github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/k3d"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/registry"
	"github.com/k3d-io/k3d/v5/pkg/config/v1alpha5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/kind/pkg/apis/config/v1alpha4"
)

func clusterWithRegistry(distribution v1alpha1.Distribution, address string) *v1alpha1.Cluster {
	return &v1alpha1.Cluster{Spec: v1alpha1.Spec{Cluster: v1alpha1.ClusterSpec{
		Distribution:  distribution,
		LocalRegistry: v1alpha1.LocalRegistry{Registry: address},
	}}}
}

// The nodes need the address that the user pushes to. A registry on the internet needs no entry.
func TestLocalRegistryAddressIsTheOneTheUserPushesTo(t *testing.T) {
	t.Parallel()

	for spec, want := range map[string]string{
		"":                       "",
		"localhost:5050":         "localhost:5050",
		"localhost:5051/project": "localhost:5051",
		"localhost":              "localhost:5050",
		"127.0.0.1:5050":         "127.0.0.1:5050",
		"ghcr.io/devantler-tech": "",
	} {
		t.Run(spec, func(t *testing.T) {
			t.Parallel()

			address := localRegistryAddress(clusterWithRegistry(v1alpha1.DistributionVanilla, spec))
			assert.Equal(t, want, address)
		})
	}
}

// Kind and vCluster nodes get the entry when they run, also when the user turned the mirrors off.
// Without mirrors, the stages before that have nothing to do.
func TestLocalRegistryReachesTheNodesWithoutMirrors(t *testing.T) {
	t.Parallel()

	for _, distribution := range []v1alpha1.Distribution{
		v1alpha1.DistributionVanilla, v1alpha1.DistributionVCluster,
	} {
		t.Run(string(distribution), func(t *testing.T) {
			t.Parallel()

			prepares := func(address string, role Role) bool {
				stageCtx := &Context{
					ClusterCfg: clusterWithRegistry(distribution, address),
					KindConfig: &v1alpha4.Cluster{},
				}

				return newRegistryHandlers(stageCtx, role, noopActionMap())[distribution].Prepare()
			}

			assert.True(t, prepares("localhost:5050", RolePostClusterConnect))
			assert.False(t, prepares("localhost:5050", RoleRegistry))
			assert.False(t, prepares("ghcr.io/devantler-tech", RolePostClusterConnect))
			assert.False(t, prepares("", RolePostClusterConnect))
		})
	}
}

// The stages run one after the other on the same config. The entry of the local registry must not
// look like the mirror of a public registry then, or KSail starts a container for it.
func TestLocalRegistryOnK3dIsNoMirror(t *testing.T) {
	t.Parallel()

	clusterCfg := clusterWithRegistry(v1alpha1.DistributionK3s, "localhost:5051")
	k3dConfig := &v1alpha5.SimpleConfig{}
	k3dConfig.Name = "shop"
	specs := []registry.MirrorSpec{{Host: "docker.io", Remote: "https://registry-1.docker.io"}}

	for range 2 {
		require.True(t, PrepareK3dConfigWithMirrors(clusterCfg, k3dConfig, specs))

		entries := k3dconfigmanager.ParseRegistryConfig(k3dConfig.Registries.Config)
		assert.Equal(t, []string{"http://shop-local-registry:5000"}, entries["localhost:5051"])

		infos := k3dprovisioner.ExtractRegistriesFromConfig(k3dConfig, "shop")
		require.Len(t, infos, 1)
		assert.Equal(t, "docker.io", infos[0].Host)
	}
}

func TestRegistryOnTheInternetGetsNoEntryOnK3d(t *testing.T) {
	t.Parallel()

	clusterCfg := clusterWithRegistry(v1alpha1.DistributionK3s, "ghcr.io/devantler-tech")
	k3dConfig := &v1alpha5.SimpleConfig{}
	k3dConfig.Name = "shop"

	require.True(t, PrepareK3dConfigWithMirrors(clusterCfg, k3dConfig, nil))
	assert.NotContains(t, k3dConfig.Registries.Config, "ghcr.io")
}

func TestLocalRegistryOnTalosIsNoMirror(t *testing.T) {
	t.Parallel()

	clusterCfg := clusterWithRegistry(v1alpha1.DistributionTalos, "localhost:5050")
	clusterCfg.Spec.Cluster.Vanilla.MirrorsDir = t.TempDir()

	configs, err := talosconfigmanager.NewDefaultConfigsWithPatches(nil)
	require.NoError(t, err)

	assert.False(t, PrepareTalosConfigWithMirrors(clusterCfg, configs, nil, "shop"))

	assert.Contains(t, configs.ControlPlane().RegistryMirrorConfigs(), "localhost:5050")

	worker := configs.Worker().RegistryMirrorConfigs()
	require.Contains(t, worker, "localhost:5050")
	require.Len(t, worker["localhost:5050"].Endpoints(), 1)
	assert.Equal(
		t, "http://shop-local-registry:5000", worker["localhost:5050"].Endpoints()[0].Endpoint(),
	)

	specs, err := collectExistingMirrorSpecs(clusterCfg, configs)
	require.NoError(t, err)
	assert.Empty(t, specs)
}
