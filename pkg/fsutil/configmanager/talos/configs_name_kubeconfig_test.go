package talos_test

import (
	"bytes"
	"path/filepath"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/fsutil/configmanager/talos"
	"github.com/devantler-tech/ksail/v7/pkg/k8s"
	taloskubeconfig "github.com/siderolabs/talos/pkg/kubeconfig"
	talosconfig "github.com/siderolabs/talos/pkg/machinery/config"
	talosconfigconfig "github.com/siderolabs/talos/pkg/machinery/config/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/client-go/tools/clientcmd"
)

// TestConfigsWithNameKeepsNativeKubeconfigsSeparate reproduces a nested cluster
// inheriting its host's name patch, including later endpoint and SAN rewrites.
func TestConfigsWithNameKeepsNativeKubeconfigsSeparate(t *testing.T) {
	t.Parallel()

	for _, testCase := range []struct {
		name   string
		scopes []talos.PatchScope
	}{
		{name: "cluster patch", scopes: []talos.PatchScope{talos.PatchScopeCluster}},
		{name: "role patches", scopes: []talos.PatchScope{
			talos.PatchScopeControlPlane, talos.PatchScopeWorker,
		}},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			host := inheritedHostConfig(t, testCase.scopes)
			hostRaw := nativeAdminKubeconfig(t, host)

			nested, err := host.WithName("nested-talos")
			require.NoError(t, err)
			assert.Contains(
				t,
				nested.ControlPlane().Machine().Security().CertSANs(),
				"keep.example.test",
			)
			assert.Contains(t, nested.Worker().Machine().Security().CertSANs(), "keep.example.test")
			nested, err = nested.WithEndpoint("127.0.0.1")
			require.NoError(t, err)
			nested, err = nested.WithCertSANs([]string{"keep.example.test", "nested.example.test"})
			require.NoError(t, err)
			assert.Equal(t, "nested-talos", nested.Worker().K8sClusterConfig().ClusterName())

			for _, config := range []talosconfig.Provider{nested.ControlPlane(), nested.Worker()} {
				assert.Equal(t, "preserved",
					config.K8sNodeConfig().Labels()["inherited.example.test"])
			}

			nestedRaw := nativeAdminKubeconfig(t, nested)
			nestedConfig, err := clientcmd.Load(nestedRaw)
			require.NoError(t, err)
			require.Contains(t, nestedConfig.Clusters, "nested-talos")
			assert.NotContains(t, nestedConfig.Clusters, "host-fixture")
			assert.Equal(t, "admin@nested-talos", nestedConfig.CurrentContext)

			requireSeparateKubeconfigEntries(t, hostRaw, nestedRaw)
			assert.Equal(t, "host-fixture", host.ControlPlane().K8sClusterConfig().ClusterName())
			assert.Contains(
				t,
				host.ControlPlane().Machine().Security().CertSANs(),
				"keep.example.test",
			)
		})
	}
}

// requireSeparateKubeconfigEntries exercises the production merge and repoint
// steps, checking that the host survives the nested bootstrap-address rewrite.
func requireSeparateKubeconfigEntries(t *testing.T, hostRaw, nestedRaw []byte) {
	t.Helper()

	path := filepath.Join(t.TempDir(), "config")
	require.NoError(t, k8s.MergeKubeconfig(path, hostRaw))
	hostConfig, err := clientcmd.LoadFromFile(path)
	require.NoError(t, err)
	require.NoError(t, k8s.MergeKubeconfig(path, nestedRaw))
	require.NoError(t, k8s.ModifyKubeconfigCluster(
		path, "nested-talos", "https://nested.example.test:6443",
	))
	merged, err := clientcmd.LoadFromFile(path)
	require.NoError(t, err)
	require.Contains(t, hostConfig.Clusters, "host-fixture")
	require.Contains(t, merged.Clusters, "host-fixture")
	require.Contains(t, merged.Clusters, "nested-talos")
	assert.Equal(t, hostConfig.Clusters["host-fixture"], merged.Clusters["host-fixture"])
	assert.Equal(t, "https://nested.example.test:6443", merged.Clusters["nested-talos"].Server)

	require.NotEmpty(t, hostConfig.CurrentContext)
	require.Contains(t, hostConfig.Contexts, hostConfig.CurrentContext)
	hostContext := hostConfig.Contexts[hostConfig.CurrentContext]
	require.NotNil(t, hostContext)
	require.NotEmpty(t, hostContext.AuthInfo)
	require.Contains(t, hostConfig.AuthInfos, hostContext.AuthInfo)
	require.NotNil(t, hostConfig.AuthInfos[hostContext.AuthInfo])
	require.Contains(t, merged.Contexts, hostConfig.CurrentContext)
	require.Contains(t, merged.AuthInfos, hostContext.AuthInfo)
	assert.Equal(t, hostContext, merged.Contexts[hostConfig.CurrentContext])
	assert.Equal(t, hostConfig.AuthInfos[hostContext.AuthInfo],
		merged.AuthInfos[hostContext.AuthInfo])
}

// inheritedHostConfig models scaffolded host settings applied at either cluster
// scope or node-role scope, including an unrelated setting that must survive.
func inheritedHostConfig(t *testing.T, scopes []talos.PatchScope) *talos.Configs {
	t.Helper()

	patches := make([]talos.Patch, 0, len(scopes))
	for _, scope := range scopes {
		patches = append(patches, talos.Patch{
			Path: "inherited-host-config", Scope: scope,
			Content: []byte("cluster:\n  clusterName: host-fixture\n" +
				"machine:\n  certSANs: [keep.example.test]\n" +
				"  nodeLabels:\n    inherited.example.test: preserved\n"),
		})
	}

	base, err := talos.NewDefaultConfigsWithVersionContractAndPatches(
		talos.DefaultKubernetesVersion, talosconfig.TalosVersion1_14, patches,
	)
	require.NoError(t, err)
	host, err := base.WithName("host-fixture")
	require.NoError(t, err)

	return host
}

// TestConfigsWithNameRepairsAnInheritedNameEvenWhenMetadataMatches prevents the
// unchanged-name shortcut from retaining a conflicting machine-config patch.
func TestConfigsWithNameRepairsAnInheritedNameEvenWhenMetadataMatches(t *testing.T) {
	t.Parallel()

	base, err := talos.NewDefaultConfigsWithVersionContractAndPatches(
		talos.DefaultKubernetesVersion, talosconfig.TalosVersion1_14,
		[]talos.Patch{{
			Path: "inherited-name", Scope: talos.PatchScopeCluster,
			Content: []byte("cluster:\n  clusterName: inherited-host\n"),
		}},
	)
	require.NoError(t, err)
	repaired, err := base.WithName(base.Name)
	require.NoError(t, err)
	assert.Equal(t, base.Name, repaired.ControlPlane().K8sClusterConfig().ClusterName())
	assert.Equal(t, base.Name, repaired.Worker().K8sClusterConfig().ClusterName())
}

// TestConfigsWithNameKeepsGenerationOverridesPrivate protects external patch
// consumers while repeated naming and later exposure changes retain precedence.
func TestConfigsWithNameKeepsGenerationOverridesPrivate(t *testing.T) {
	t.Parallel()

	host := inheritedHostConfig(t, []talos.PatchScope{
		talos.PatchScopeControlPlane, talos.PatchScopeWorker,
	})
	originalPatches := host.Patches()
	nested, err := host.WithName("nested-talos")
	require.NoError(t, err)
	assert.Equal(t, originalPatches, nested.Patches())

	nested, err = nested.WithName("renamed-talos")
	require.NoError(t, err)
	assert.Equal(t, originalPatches, nested.Patches())
	nested, err = nested.WithEndpoint("127.0.0.1")
	require.NoError(t, err)
	assert.Equal(t, originalPatches, nested.Patches())
	nested, err = nested.WithCertSANs([]string{"renamed.example.test"})
	require.NoError(t, err)

	patches := nested.Patches()
	require.Greater(t, len(patches), len(originalPatches))
	assert.Equal(t, originalPatches, patches[:len(originalPatches)])

	for _, added := range patches[len(originalPatches):] {
		assert.Equal(t, "ksail-exposure-cert-sans", added.Path)
	}

	assert.Equal(t, "renamed-talos", nested.ControlPlane().K8sClusterConfig().ClusterName())
	assert.Equal(t, "renamed-talos", nested.Worker().K8sClusterConfig().ClusterName())
	assert.Equal(t, originalPatches, host.Patches())
}

// nativeAdminKubeconfig uses Talos's actual admin generator rather than assuming
// the cluster-entry name a control plane will publish.
func nativeAdminKubeconfig(t *testing.T, configs *talos.Configs) []byte {
	t.Helper()

	// Talos 1.14 splits the generator's inputs across documents; compose them the way
	// machined does for its own admin kubeconfig.
	controlPlane := configs.ControlPlane()

	var raw bytes.Buffer
	require.NoError(t, taloskubeconfig.GenerateAdmin(struct {
		talosconfigconfig.ClusterConfig
		talosconfigconfig.K8sAPIServerCAConfig
		talosconfigconfig.K8sClusterConfig
	}{
		ClusterConfig:        controlPlane.Cluster(),
		K8sAPIServerCAConfig: controlPlane.K8sAPIServerCAConfig(),
		K8sClusterConfig:     controlPlane.K8sClusterConfig(),
	}, &raw))

	return raw.Bytes()
}
