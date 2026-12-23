package mirrorregistry_test

import (
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/devantler-tech/ksail/v7/pkg/cli/setup/mirrorregistry"
	k3dprovisioner "github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/k3d"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/registry"
	"github.com/k3d-io/k3d/v5/pkg/config/v1alpha5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

//nolint:funlen // Table-driven tests with comprehensive test cases.
func TestPrepareK3dConfigWithMirrors(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		clusterCfg  *v1alpha1.Cluster
		k3dConfig   *v1alpha5.SimpleConfig
		mirrorSpecs []registry.MirrorSpec
		expected    bool
		checkConfig func(*testing.T, *v1alpha5.SimpleConfig)
	}{
		{
			name: "returns true and configures mirrors for K3s distribution",
			clusterCfg: &v1alpha1.Cluster{
				Spec: v1alpha1.Spec{
					Cluster: v1alpha1.ClusterSpec{
						Distribution: v1alpha1.DistributionK3s,
					},
				},
			},
			k3dConfig: &v1alpha5.SimpleConfig{
				Name: "test-cluster",
			},
			mirrorSpecs: []registry.MirrorSpec{
				{Host: "docker.io", Remote: "https://registry-1.docker.io"},
			},
			expected: true,
			checkConfig: func(t *testing.T, cfg *v1alpha5.SimpleConfig) {
				t.Helper()
				assert.NotEmpty(t, cfg.Registries.Config, "registries config should be set")
			},
		},
		{
			name: "returns false for non-K3s distribution",
			clusterCfg: &v1alpha1.Cluster{
				Spec: v1alpha1.Spec{
					Cluster: v1alpha1.ClusterSpec{
						Distribution: v1alpha1.DistributionVanilla,
					},
				},
			},
			k3dConfig: &v1alpha5.SimpleConfig{
				Name: "test-cluster",
			},
			mirrorSpecs: []registry.MirrorSpec{
				{Host: "docker.io", Remote: "https://registry-1.docker.io"},
			},
			expected: false,
		},
		{
			name: "returns false when k3dConfig is nil",
			clusterCfg: &v1alpha1.Cluster{
				Spec: v1alpha1.Spec{
					Cluster: v1alpha1.ClusterSpec{
						Distribution: v1alpha1.DistributionK3s,
					},
				},
			},
			k3dConfig: nil,
			mirrorSpecs: []registry.MirrorSpec{
				{Host: "docker.io", Remote: "https://registry-1.docker.io"},
			},
			expected: false,
		},
		{
			name: "returns false when mirrorSpecs is empty",
			clusterCfg: &v1alpha1.Cluster{
				Spec: v1alpha1.Spec{
					Cluster: v1alpha1.ClusterSpec{
						Distribution: v1alpha1.DistributionK3s,
					},
				},
			},
			k3dConfig: &v1alpha5.SimpleConfig{
				Name: "test-cluster",
			},
			mirrorSpecs: []registry.MirrorSpec{},
			expected:    false,
		},
		{
			name: "returns true with multiple mirror specs",
			clusterCfg: &v1alpha1.Cluster{
				Spec: v1alpha1.Spec{
					Cluster: v1alpha1.ClusterSpec{
						Distribution: v1alpha1.DistributionK3s,
					},
				},
			},
			k3dConfig: &v1alpha5.SimpleConfig{
				Name: "test-cluster",
			},
			mirrorSpecs: []registry.MirrorSpec{
				{Host: "docker.io", Remote: "https://registry-1.docker.io"},
				{Host: "ghcr.io", Remote: "https://ghcr.io"},
			},
			expected: true,
			checkConfig: func(t *testing.T, cfg *v1alpha5.SimpleConfig) {
				t.Helper()
				assert.Contains(t, cfg.Registries.Config, "docker.io")
				assert.Contains(t, cfg.Registries.Config, "ghcr.io")
			},
		},
		{
			name: "configures local registry when enabled",
			clusterCfg: &v1alpha1.Cluster{
				Spec: v1alpha1.Spec{
					Cluster: v1alpha1.ClusterSpec{
						Distribution: v1alpha1.DistributionK3s,
						LocalRegistry: v1alpha1.LocalRegistry{
							Registry: "localhost:5000", // Non-empty means enabled
						},
					},
				},
			},
			k3dConfig: &v1alpha5.SimpleConfig{
				Name: "test-cluster",
			},
			mirrorSpecs: []registry.MirrorSpec{
				{Host: "docker.io", Remote: "https://registry-1.docker.io"},
			},
			expected: true,
			checkConfig: func(t *testing.T, cfg *v1alpha5.SimpleConfig) {
				t.Helper()
				assert.NotNil(
					t,
					cfg.Registries.Create,
					"local registry create config should be set",
				)
				assert.Contains(t, cfg.Registries.Create.Name, "local-registry")
			},
		},
		{
			name: "does not configure local registry when disabled",
			clusterCfg: &v1alpha1.Cluster{
				Spec: v1alpha1.Spec{
					Cluster: v1alpha1.ClusterSpec{
						Distribution: v1alpha1.DistributionK3s,
						LocalRegistry: v1alpha1.LocalRegistry{
							Registry: "", // Empty means disabled
						},
					},
				},
			},
			k3dConfig: &v1alpha5.SimpleConfig{
				Name: "test-cluster",
			},
			mirrorSpecs: []registry.MirrorSpec{
				{Host: "docker.io", Remote: "https://registry-1.docker.io"},
			},
			expected: true,
			checkConfig: func(t *testing.T, cfg *v1alpha5.SimpleConfig) {
				t.Helper()
				assert.Nil(
					t,
					cfg.Registries.Create,
					"local registry should not be created when disabled",
				)
			},
		},
		{
			name: "returns false for Talos distribution",
			clusterCfg: &v1alpha1.Cluster{
				Spec: v1alpha1.Spec{
					Cluster: v1alpha1.ClusterSpec{
						Distribution: v1alpha1.DistributionTalos,
					},
				},
			},
			k3dConfig: &v1alpha5.SimpleConfig{
				Name: "test-cluster",
			},
			mirrorSpecs: []registry.MirrorSpec{
				{Host: "docker.io", Remote: "https://registry-1.docker.io"},
			},
			expected: false,
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			result := mirrorregistry.PrepareK3dConfigWithMirrors(
				testCase.clusterCfg,
				testCase.k3dConfig,
				testCase.mirrorSpecs,
			)

			assert.Equal(t, testCase.expected, result)

			if testCase.checkConfig != nil && testCase.k3dConfig != nil {
				testCase.checkConfig(t, testCase.k3dConfig)
			}
		})
	}
}

// A scaffolded k3d.yaml names the local registry after the cluster in the file. When --name
// gives the cluster another name, the old registry never exists, so nothing may mirror it.
func TestPrepareK3dConfigWithMirrorsForgetsTheLocalRegistryOfTheOldName(t *testing.T) {
	t.Parallel()

	k3dConfig := &v1alpha5.SimpleConfig{
		Name: "renamed",
		Registries: v1alpha5.SimpleConfigRegistries{
			Create: &v1alpha5.SimpleConfigRegistryCreateConfig{
				Name:     "k3d-default-local-registry",
				HostPort: "5050",
			},
			Config: registry.RenderK3dMirrorConfig(map[string][]string{
				"k3d-default-local-registry:5000": {"http://k3d-default-local-registry:5000"},
				"docker.io":                       {"https://registry-1.docker.io"},
			}),
		},
	}
	clusterCfg := &v1alpha1.Cluster{
		Spec: v1alpha1.Spec{
			Cluster: v1alpha1.ClusterSpec{
				Distribution:  v1alpha1.DistributionK3s,
				LocalRegistry: v1alpha1.LocalRegistry{Registry: "localhost:5050"},
			},
		},
	}

	require.True(t, mirrorregistry.PrepareK3dConfigWithMirrors(clusterCfg, k3dConfig, nil))

	assert.Equal(t, "renamed-local-registry", k3dConfig.Registries.Create.Name)
	assert.Contains(t, k3dConfig.Registries.Config, "renamed-local-registry:5000")

	infos := k3dprovisioner.ExtractRegistriesFromConfig(k3dConfig, "renamed")
	require.Len(t, infos, 1)
	assert.Equal(t, "docker.io", infos[0].Host)
}

// Mirrors in k3d.yaml carry the name of the cluster they were written for. A cluster with
// another name creates its own mirrors, so the nodes must be pointed at those.
func TestRenameK3dMirrorsPointsTheNodesAtTheMirrorsOfTheNewName(t *testing.T) {
	t.Parallel()

	k3dConfig := &v1alpha5.SimpleConfig{
		Registries: v1alpha5.SimpleConfigRegistries{
			Config: registry.RenderK3dMirrorConfig(map[string][]string{
				"ghcr.io":   {"http://first-ghcr.io:5000", "https://ghcr.io"},
				"docker.io": {"http://my-own-cache:5000", "https://registry-1.docker.io"},
				"quay.io":   {"https://first-quay.io:8443"},
			}),
		},
	}

	mirrorregistry.RenameK3dMirrors(k3dConfig, "first", "second")

	assert.Equal(t, registry.RenderK3dMirrorConfig(map[string][]string{
		"ghcr.io":   {"http://second-ghcr.io:5000", "https://ghcr.io"},
		"docker.io": {"http://my-own-cache:5000", "https://registry-1.docker.io"},
		"quay.io":   {"https://first-quay.io:8443"},
	}), k3dConfig.Registries.Config)
}

// Older versions of project init wrote the default name here, whatever the cluster was called.
func TestPrepareK3dConfigWithMirrorsCorrectsMirrorsOfTheDefaultName(t *testing.T) {
	t.Parallel()

	k3dConfig := &v1alpha5.SimpleConfig{
		Name: "named",
		Registries: v1alpha5.SimpleConfigRegistries{
			Config: registry.RenderK3dMirrorConfig(map[string][]string{
				"ghcr.io": {"http://k3d-default-ghcr.io:5000", "https://ghcr.io"},
			}),
		},
	}
	clusterCfg := &v1alpha1.Cluster{
		Spec: v1alpha1.Spec{
			Cluster: v1alpha1.ClusterSpec{Distribution: v1alpha1.DistributionK3s},
		},
	}
	specs := []registry.MirrorSpec{{Host: "ghcr.io", Remote: "https://ghcr.io"}}

	require.True(t, mirrorregistry.PrepareK3dConfigWithMirrors(clusterCfg, k3dConfig, specs))

	assert.Equal(t, registry.RenderK3dMirrorConfig(map[string][]string{
		"ghcr.io": {"http://named-ghcr.io:5000", "https://ghcr.io"},
	}), k3dConfig.Registries.Config)
}
