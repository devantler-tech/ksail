package kindprovisioner_test

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/svc/provider"
	kindprovisioner "github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/kind"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/client-go/tools/clientcmd"
	"sigs.k8s.io/kind/pkg/apis/config/v1alpha4"
)

var errKubeconfigUnavailable = errors.New("node is not running")

const demoKindKubeconfig = `apiVersion: v1
kind: Config
clusters:
- name: kind-demo
  cluster: {server: "https://127.0.0.1:6443"}
contexts:
- name: kind-demo
  context: {cluster: kind-demo, user: kind-demo}
users:
- name: kind-demo
  user: {token: new}
current-context: kind-demo
`

const sharedKubeconfig = `apiVersion: v1
kind: Config
clusters:
- name: other
  cluster: {server: "https://other.invalid"}
contexts:
- name: other
  context: {cluster: other, user: other}
users:
- name: other
  user: {token: kept}
current-context: other
`

func refreshKubeconfig(t *testing.T, path, data string, kindErr error) error {
	t.Helper()

	kindProvider := kindprovisioner.NewMockProvider(t)
	kindProvider.EXPECT().KubeConfig("demo", false).Return(data, kindErr).Once()

	provisioner := kindprovisioner.NewProvisioner(
		&v1alpha4.Cluster{Name: "demo"}, path, kindProvider, provider.NewMockProvider(),
	)

	//nolint:wrapcheck // The test asserts on the provisioner's own error.
	return provisioner.RefreshKubeconfig(t.Context(), "")
}

func TestRefreshKubeconfig_WritesMissingFile(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "missing", "config")

	require.NoError(t, refreshKubeconfig(t, path, demoKindKubeconfig, nil))

	config, err := clientcmd.LoadFromFile(path)
	require.NoError(t, err)
	assert.Equal(t, "kind-demo", config.CurrentContext)
	assert.Equal(t, "https://127.0.0.1:6443", config.Clusters["kind-demo"].Server)
}

func TestRefreshKubeconfig_KeepsOtherEntriesAndSelection(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "config")
	require.NoError(t, os.WriteFile(path, []byte(sharedKubeconfig), 0o600))

	require.NoError(t, refreshKubeconfig(t, path, demoKindKubeconfig, nil))

	config, err := clientcmd.LoadFromFile(path)
	require.NoError(t, err)
	assert.Equal(t, "other", config.CurrentContext)
	assert.Equal(t, "kept", config.AuthInfos["other"].Token)
	assert.Equal(t, "https://other.invalid", config.Clusters["other"].Server)
	assert.Contains(t, config.Contexts, "kind-demo")
}

func TestRefreshKubeconfig_LeavesFileWhenClusterDoesNotAnswer(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "config")
	require.NoError(t, os.WriteFile(path, []byte(sharedKubeconfig), 0o600))

	err := refreshKubeconfig(t, path, "", errKubeconfigUnavailable)
	require.ErrorIs(t, err, errKubeconfigUnavailable)

	//nolint:gosec // The path is this test's own temporary file.
	content, readErr := os.ReadFile(path)
	require.NoError(t, readErr)
	assert.Equal(t, sharedKubeconfig, string(content))
}
