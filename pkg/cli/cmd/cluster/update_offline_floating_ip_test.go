package cluster_test

import (
	"net"
	"os"
	"path/filepath"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/devantler-tech/ksail/v7/pkg/cli/cmd/cluster"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
)

// offlineEndpointClusterCfg returns a Hetzner cluster whose saved kubeconfig names an
// address that refuses connections, as a floating IP does that no node claims.
func offlineEndpointClusterCfg(t *testing.T, floatingIP bool) *v1alpha1.Cluster {
	t.Helper()

	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)

	address := listener.Addr().String()
	require.NoError(t, listener.Close())

	kubeconfig := clientcmdapi.NewConfig()
	kubeconfig.Clusters["test"] = &clientcmdapi.Cluster{Server: "https://" + address}
	kubeconfig.AuthInfos["test"] = &clientcmdapi.AuthInfo{}
	kubeconfig.Contexts["test-context"] = &clientcmdapi.Context{Cluster: "test", AuthInfo: "test"}

	path := filepath.Join(t.TempDir(), "config")
	require.NoError(t, clientcmd.WriteToFile(*kubeconfig, path))

	cfg := newTestClusterCfg(path)
	cfg.Spec.Cluster.Distribution = v1alpha1.DistributionTalos
	cfg.Spec.Cluster.Provider = v1alpha1.ProviderHetzner
	cfg.Spec.Provider.Hetzner.FloatingIPEnabled = floatingIP

	return cfg
}

// TestRefreshAndVerifyKubeconfig_OfflineFloatingIPRefreshes pins ksail#8890: once the
// floating IP is offline, for example because its Hetzner token was revoked, the update
// must reach the Kubernetes API through a node. It otherwise fails on its first read and
// never gets to send the new token that would bring the address back.
//
//nolint:paralleltest // replaces the shared staleness check
func TestRefreshAndVerifyKubeconfig_OfflineFloatingIPRefreshes(t *testing.T) {
	refresher := &mockKubeconfigRefresher{}

	require.NoError(t, cluster.ExportRefreshAndVerifyKubeconfig(
		newTestCmd(t), refresher, offlineEndpointClusterCfg(t, true), "test-cluster",
	))
	assert.True(t, refresher.called,
		"a kubeconfig that names an offline floating IP must be refreshed")
}

// TestRefreshAndVerifyKubeconfig_OfflineFloatingIPKeepsKubeconfigWhenRefreshFails checks
// that a failed refresh stays a warning: the saved kubeconfig may work again later.
//
//nolint:paralleltest // replaces the shared staleness check
func TestRefreshAndVerifyKubeconfig_OfflineFloatingIPKeepsKubeconfigWhenRefreshFails(
	t *testing.T,
) {
	cfg := offlineEndpointClusterCfg(t, true)
	before, err := os.ReadFile(cfg.Spec.Cluster.Connection.Kubeconfig)
	require.NoError(t, err)

	refresher := &mockKubeconfigRefresher{err: errClusterPureTalosConfigEmpty}

	require.NoError(t, cluster.ExportRefreshAndVerifyKubeconfig(
		newTestCmd(t), refresher, cfg, "test-cluster",
	))
	assert.True(t, refresher.called)

	after, err := os.ReadFile(cfg.Spec.Cluster.Connection.Kubeconfig)
	require.NoError(t, err)
	assert.Equal(t, string(before), string(after))
}

// TestRefreshAndVerifyKubeconfig_OfflineWithoutFloatingIPSkipsRefresh keeps the
// behaviour of every other cluster: its endpoint has no other address to fall back to.
//
//nolint:paralleltest // replaces the shared staleness check
func TestRefreshAndVerifyKubeconfig_OfflineWithoutFloatingIPSkipsRefresh(t *testing.T) {
	refresher := &mockKubeconfigRefresher{}

	require.NoError(t, cluster.ExportRefreshAndVerifyKubeconfig(
		newTestCmd(t), refresher, offlineEndpointClusterCfg(t, false), "test-cluster",
	))
	assert.False(t, refresher.called)
}
