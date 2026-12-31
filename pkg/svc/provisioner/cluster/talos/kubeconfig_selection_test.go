package talosprovisioner_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	talosprovisioner "github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/talos"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
)

// writeKubeconfigSelecting writes a kubeconfig with one context per server, and selects one.
func writeKubeconfigSelecting(t *testing.T, selected string, servers map[string]string) string {
	t.Helper()

	kubeconfig := clientcmdapi.NewConfig()
	for name, server := range servers {
		kubeconfig.Clusters[name] = &clientcmdapi.Cluster{Server: server}
		kubeconfig.AuthInfos[name] = &clientcmdapi.AuthInfo{}
		kubeconfig.Contexts[name] = &clientcmdapi.Context{Cluster: name, AuthInfo: name}
	}

	kubeconfig.CurrentContext = selected
	path := filepath.Join(t.TempDir(), "kubeconfig")
	require.NoError(t, clientcmd.WriteToFile(*kubeconfig, path))

	return path
}

// TestRefreshedKubeconfigKeepsSelectedCluster covers the refresh every Talos cluster outside
// Omni uses: new credentials for one cluster must not send kubectl to it.
func TestRefreshedKubeconfigKeepsSelectedCluster(t *testing.T) {
	t.Parallel()

	path := writeKubeconfigSelecting(t, "other", map[string]string{
		"other": "https://203.0.113.9:6443",
	})
	provisioner := talosprovisioner.NewProvisioner(
		createTestTalosConfigs(t, "managed"),
		talosprovisioner.NewOptions().WithKubeconfigPath(path),
	).
		WithHetznerOptions(v1alpha1.OptionsHetzner{}).
		WithLogWriter(io.Discard).
		WithTalosClientFactoryForTest(
			func(context.Context, string) (talosprovisioner.KubeconfigFetcherForTest, error) {
				return &mockKubeconfigFetcher{kubeconfig: minimalKubeconfigBytes()}, nil
			},
		)

	require.NoError(t, provisioner.FetchAndWriteKubeconfigForCPForTest(
		t.Context(), "203.0.113.5", "https://203.0.113.5:6443",
	))

	refreshed, err := clientcmd.LoadFromFile(path)
	require.NoError(t, err)
	assert.Equal(t, "other", refreshed.CurrentContext)
	assert.Len(t, refreshed.Contexts, 2, "the refreshed cluster must be in the file")
}

// TestAutoscalerSecretsGoToTheManagedCluster covers a ksail.yaml that names no context: the
// Secrets hold this cluster's Hetzner token and join configuration, so they must not go to
// whichever cluster the kubeconfig has selected.
func TestAutoscalerSecretsGoToTheManagedCluster(t *testing.T) {
	t.Parallel()

	countingServer := func() (*httptest.Server, *atomic.Int32) {
		requests := &atomic.Int32{}
		server := httptest.NewServer(http.HandlerFunc(
			func(writer http.ResponseWriter, _ *http.Request) {
				requests.Add(1)
				writer.WriteHeader(http.StatusForbidden)
			},
		))
		t.Cleanup(server.Close)

		return server, requests
	}

	managed, managedRequests := countingServer()
	other, otherRequests := countingServer()
	path := writeKubeconfigSelecting(t, "other", map[string]string{
		"admin@managed": managed.URL,
		"other":         other.URL,
	})
	provisioner := talosprovisioner.NewProvisioner(
		createTestTalosConfigs(t, "managed"),
		talosprovisioner.NewOptions().WithKubeconfigPath(path),
	).WithLogWriter(io.Discard)

	_, err := provisioner.ReadAutoscalerConfigSecretForTest(t.Context())

	require.Error(t, err, "both servers refuse the request")
	assert.Positive(t, managedRequests.Load(), "the managed cluster must be asked")
	assert.Zero(t, otherRequests.Load(), "the selected cluster must not be asked")
}
