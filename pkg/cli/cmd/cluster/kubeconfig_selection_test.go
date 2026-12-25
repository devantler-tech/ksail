package cluster_test

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/devantler-tech/ksail/v7/pkg/cli/cmd/cluster"
	"github.com/devantler-tech/ksail/v7/pkg/cli/setup/localregistry"
	talosconfigmanager "github.com/devantler-tech/ksail/v7/pkg/fsutil/configmanager/talos"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
)

// TestRefreshAndVerifyKubeconfig_ChecksTheManagedCluster covers a ksail.yaml that names no
// context: another selected cluster with valid credentials must not hide expired ones here.
//
//nolint:paralleltest // Mutates the global isKubeconfigStaleFunc.
func TestRefreshAndVerifyKubeconfig_ChecksTheManagedCluster(t *testing.T) {
	var checked string

	restore := cluster.ExportSetIsKubeconfigStaleFunc(func(_, kubeContext string) bool {
		checked = kubeContext

		return true
	})
	defer restore()

	cfg := offlineEndpointClusterCfg(t, false)
	cfg.Spec.Cluster.Connection.Context = ""

	require.NoError(t, cluster.ExportRefreshAndVerifyKubeconfig(
		newTestCmd(t), &mockKubeconfigRefresher{}, cfg, "test-cluster",
	))
	assert.Equal(t, "admin@test-cluster", checked)
}

// TestBuildComponentDetector_ReadsTheManagedCluster covers a ksail.yaml that names no
// context: update compares the detected components with the configuration, so components of
// whichever cluster the kubeconfig has selected would give a wrong plan.
func TestBuildComponentDetector_ReadsTheManagedCluster(t *testing.T) {
	t.Parallel()

	countingServer := func() (string, *atomic.Int32) {
		requests := &atomic.Int32{}
		server := httptest.NewServer(http.HandlerFunc(
			func(writer http.ResponseWriter, _ *http.Request) {
				requests.Add(1)
				writer.WriteHeader(http.StatusForbidden)
			},
		))
		t.Cleanup(server.Close)

		return server.URL, requests
	}

	managed, managedRequests := countingServer()
	other, otherRequests := countingServer()

	kubeconfig := clientcmdapi.NewConfig()
	kubeconfig.AuthInfos["user"] = &clientcmdapi.AuthInfo{}

	for name, server := range map[string]string{"admin@managed": managed, "other": other} {
		kubeconfig.Clusters[name] = &clientcmdapi.Cluster{Server: server}
		kubeconfig.Contexts[name] = &clientcmdapi.Context{Cluster: name, AuthInfo: "user"}
	}

	kubeconfig.CurrentContext = "other"
	path := filepath.Join(t.TempDir(), "config")
	require.NoError(t, clientcmd.WriteToFile(*kubeconfig, path))

	cfg := &v1alpha1.Cluster{}
	cfg.Spec.Cluster.Distribution = v1alpha1.DistributionTalos
	cfg.Spec.Cluster.Provider = v1alpha1.ProviderHetzner
	cfg.Spec.Cluster.Connection.Kubeconfig = path

	detector := cluster.ExportBuildComponentDetector(newTestCmd(t), &localregistry.Context{
		ClusterCfg:  cfg,
		TalosConfig: &talosconfigmanager.Configs{Name: "managed"},
	})
	require.NotNil(t, detector)

	// The servers refuse every request; only which of them is asked matters.
	_, _ = detector.DetectComponents(
		t.Context(), cfg.Spec.Cluster.Distribution, cfg.Spec.Cluster.Provider,
	)

	assert.Positive(t, managedRequests.Load(), "the managed cluster must be read")
	assert.Zero(t, otherRequests.Load(), "the selected cluster must not be read")
	assert.Empty(t, cfg.Spec.Cluster.Connection.Context, "the configuration must stay as it is")
}
