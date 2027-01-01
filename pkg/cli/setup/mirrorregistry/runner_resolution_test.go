package mirrorregistry_test

import (
	"bytes"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/devantler-tech/ksail/v7/pkg/cli/setup/mirrorregistry"
	talosconfigmanager "github.com/devantler-tech/ksail/v7/pkg/fsutil/configmanager/talos"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/registry"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestResolveMirrorSpecs_VanillaProject(t *testing.T) {
	t.Parallel()

	clusterCfg := &v1alpha1.Cluster{}
	clusterCfg.Spec.Cluster.Distribution = v1alpha1.DistributionVanilla
	clusterCfg.Spec.Cluster.Provider = v1alpha1.ProviderDocker
	clusterCfg.Spec.Cluster.Vanilla.MirrorsDir = t.TempDir()

	mirrors, err := registry.NewHostsDirectoryManager(clusterCfg.Spec.Cluster.Vanilla.MirrorsDir)
	require.NoError(t, err)

	_, err = mirrors.WriteAllHostsToml([]registry.MirrorEntry{
		{Host: "docker.io", Endpoint: "http://docker-io:5000"},
		{Host: "ghcr.io", Endpoint: "http://ghcr-io:5000"},
	})
	require.NoError(t, err)

	checkProjectMirrorResolution(t, clusterCfg, nil)
}

func TestResolveMirrorSpecs_TalosProject(t *testing.T) {
	t.Parallel()

	clusterCfg := &v1alpha1.Cluster{}
	clusterCfg.Spec.Cluster.Distribution = v1alpha1.DistributionTalos
	clusterCfg.Spec.Cluster.Provider = v1alpha1.ProviderDocker
	clusterCfg.Spec.Cluster.Vanilla.MirrorsDir = t.TempDir()
	clusterCfg.Spec.Cluster.LocalRegistry.Registry = "localhost:5050"

	configs, err := talosconfigmanager.NewDefaultConfigsWithPatches([]talosconfigmanager.Patch{
		{
			Path:  "mirror-registries",
			Scope: talosconfigmanager.PatchScopeCluster,
			Content: []byte(`machine:
  registries:
    mirrors:
      docker.io:
        endpoints: [http://docker-io:5000]
      ghcr.io:
        endpoints: [http://ghcr-io:5000]
      "localhost:5050":
        endpoints: [http://local-registry:5000]
`),
		},
	})
	require.NoError(t, err)

	checkProjectMirrorResolution(t, clusterCfg, configs)
}

func checkProjectMirrorResolution(
	t *testing.T,
	clusterCfg *v1alpha1.Cluster,
	talosConfig *talosconfigmanager.Configs,
) {
	t.Helper()

	docker := registry.MirrorSpec{Host: "docker.io", Remote: "https://registry-1.docker.io"}
	ghcr := registry.MirrorSpec{Host: "ghcr.io", Remote: "https://ghcr.io"}
	quay := registry.MirrorSpec{Host: "quay.io", Remote: "https://quay.io"}
	flagDocker := registry.MirrorSpec{Host: "docker.io", Remote: "https://docker.example.com"}
	tests := []struct {
		name        string
		args        []string
		wantSpecs   []registry.MirrorSpec
		wantWarning bool
	}{
		{
			name:      "omitted flag",
			wantSpecs: []registry.MirrorSpec{docker, ghcr, quay},
		},
		{
			name:        "empty flag",
			args:        []string{"--mirror-registry", ""},
			wantSpecs:   []registry.MirrorSpec{docker, ghcr},
			wantWarning: true,
		},
		{
			name:        "subset flag",
			args:        []string{"--mirror-registry", "docker.io=https://docker.example.com"},
			wantSpecs:   []registry.MirrorSpec{flagDocker, ghcr},
			wantWarning: true,
		},
		{
			name: "inclusive flag",
			args: []string{
				"--mirror-registry",
				"docker.io=https://docker.example.com,ghcr.io",
			},
			wantSpecs: []registry.MirrorSpec{flagDocker, ghcr},
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			specs, warning := resolveProjectMirrorSpecs(t, clusterCfg, talosConfig, testCase.args)
			assert.ElementsMatch(t, testCase.wantSpecs, specs)
			assertProjectMirrorWarning(t, warning, testCase.wantWarning)
		})
	}
}

func resolveProjectMirrorSpecs(
	t *testing.T,
	clusterCfg *v1alpha1.Cluster,
	talosConfig *talosconfigmanager.Configs,
	args []string,
) ([]registry.MirrorSpec, string) {
	t.Helper()

	cmd, cfgManager := newTestCmdWithConfig()
	cfgManager.Viper.Set(mirrorregistry.MirrorRegistryFlag, []string{"quay.io"})
	require.NoError(t, cmd.ParseFlags(args))

	var stdout, stderr bytes.Buffer
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)

	specs, err := mirrorregistry.ResolveMirrorSpecs(cmd, cfgManager, clusterCfg, talosConfig)
	require.NoError(t, err)
	assert.Empty(t, stdout.String())

	return specs, stderr.String()
}

func assertProjectMirrorWarning(t *testing.T, warning string, wantWarning bool) {
	t.Helper()

	if !wantWarning {
		assert.Empty(t, warning)

		return
	}

	assert.Contains(
		t,
		warning,
		"--mirror-registry keeps additional mirrors from project configuration",
	)
	assert.NotContains(t, warning, "docker.io")
	assert.NotContains(t, warning, "ghcr.io")
	assert.NotContains(t, warning, "://")
}
