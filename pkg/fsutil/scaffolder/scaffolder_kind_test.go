package scaffolder_test

import (
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/devantler-tech/ksail/v7/pkg/fsutil/scaffolder"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/kind/pkg/apis/config/v1alpha4"
	"sigs.k8s.io/yaml"
)

// TestScaffoldKindKeepsNodeSettings reproduces #9547: "ksail project init" always sets a node count,
// and the nodes made for it replaced the ones with the OIDC and metrics-server settings.
func TestScaffoldKindKeepsNodeSettings(t *testing.T) {
	t.Parallel()

	cluster := v1alpha1.Cluster{}
	cluster.Spec.Cluster.Distribution = v1alpha1.DistributionVanilla
	cluster.Spec.Cluster.DistributionConfig = scaffolder.KindConfigFile
	cluster.Spec.Cluster.ControlPlanes = 1
	cluster.Spec.Cluster.Workers = 1
	cluster.Spec.Cluster.MetricsServer = v1alpha1.MetricsServerEnabled
	cluster.Spec.Cluster.OIDC = v1alpha1.OIDCSpec{
		IssuerURL: "https://dex.example.com", ClientID: "kubectl",
	}

	dir := t.TempDir()
	require.NoError(t, scaffolder.NewScaffolder(cluster, io.Discard, nil).Scaffold(dir, false))

	//nolint:gosec // the test wrote this file itself
	content, err := os.ReadFile(filepath.Join(dir, scaffolder.KindConfigFile))
	require.NoError(t, err)

	var config v1alpha4.Cluster

	require.NoError(t, yaml.Unmarshal(content, &config))
	require.Len(t, config.Nodes, 2)
	require.Len(t, config.Nodes[0].KubeadmConfigPatches, 2)
	assert.Contains(t, config.Nodes[0].KubeadmConfigPatches[0], "serverTLSBootstrap: true")
	assert.Contains(
		t,
		config.Nodes[0].KubeadmConfigPatches[1],
		"value: \"https://dex.example.com\"",
	)
	require.Len(t, config.Nodes[1].KubeadmConfigPatches, 1, "a worker runs no API server")
}
