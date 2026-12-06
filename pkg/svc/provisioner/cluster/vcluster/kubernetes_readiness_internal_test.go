package vclusterprovisioner

import (
	"context"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	kubernetesprovider "github.com/devantler-tech/ksail/v7/pkg/svc/provider/kubernetes"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
)

func TestDeleteRejectsHelmContextForDifferentHostBeforeAnyMutation(t *testing.T) {
	var calls atomic.Int32

	wrongHost := httptest.NewServer(
		http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
			calls.Add(1)
			http.Error(writer, "unused host", http.StatusBadRequest)
		}),
	)
	t.Cleanup(wrongHost.Close)

	path, contents := readinessHostKubeconfig(t)
	config, err := clientcmd.Load(contents)
	require.NoError(t, err)

	config.Clusters["host"].Server = wrongHost.URL
	require.NoError(t, clientcmd.WriteToFile(*config, path))
	t.Setenv("KUBECONFIG", path)

	host := fake.NewClientset()
	provider, err := kubernetesprovider.NewProvider(host, v1alpha1.OptionsKubernetes{})
	require.NoError(t, err)

	provisioner := &KubernetesProvisioner{
		clusterName:    "fixture",
		hostContext:    "host",
		kubeconfigPath: path,
		hostClientset:  host,
		k8sProvider:    provider,
		restConfig:     &rest.Config{Host: "https://expected-host.invalid"},
	}

	err = provisioner.Delete(t.Context(), "fixture")
	require.ErrorContains(t, err, "vCluster Helm context points to a different host")
	assert.Empty(t, host.Actions())
	assert.Zero(t, calls.Load())

	provisioner.restConfig.Host = wrongHost.URL
	helmFlags, err := provisioner.verifiedHelmDeleteFlags(t.Context(), "vcluster-fixture")
	require.NoError(t, err)
	assert.Equal(t, "host", helmFlags.Context)
	assert.Zero(t, calls.Load())
}

func TestMergeReadyVClusterKubeconfigDoesNotPublishUnreadyEndpoint(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	t.Cleanup(server.Close)

	path, original := readinessHostKubeconfig(t)
	config := readinessNestedKubeconfig(t, server.URL)

	err := mergeReadyVClusterKubeconfig(
		context.Background(),
		path,
		config,
		time.Millisecond,
		30*time.Millisecond,
	)
	require.Error(t, err, "creation must not publish an endpoint that never became ready")

	//nolint:gosec // G304: path is created by the test (temp directory).
	after, readErr := os.ReadFile(path)
	require.NoError(t, readErr)
	require.Equal(
		t,
		original,
		after,
		"a failed readiness check must not change the host kubeconfig",
	)
}

func TestMergeReadyVClusterKubeconfigRetriesRewrittenAuthenticatedEndpoint(t *testing.T) {
	t.Parallel()

	var calls atomic.Int32

	server := httptest.NewTLSServer(
		http.HandlerFunc(func(writer http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/readyz" || r.Header.Get("Authorization") != "Bearer fixture-token" {
				writer.WriteHeader(http.StatusUnauthorized)

				return
			}

			if calls.Add(1) == 1 {
				writer.WriteHeader(http.StatusServiceUnavailable)

				return
			}

			_, _ = writer.Write([]byte("ok\n"))
		}),
	)
	t.Cleanup(server.Close)

	path, _ := readinessHostKubeconfig(t)
	config := readinessNestedKubeconfig(t, server.URL)
	trusted, err := clientcmd.Load(config)
	require.NoError(t, err)

	trusted.Clusters["vcluster-ready-test"].CertificateAuthorityData = pem.EncodeToMemory(
		&pem.Block{
			Type: "CERTIFICATE", Bytes: server.Certificate().Raw,
		},
	)
	config, err = clientcmd.Write(*trusted)
	require.NoError(t, err)

	err = mergeReadyVClusterKubeconfig(
		context.Background(),
		path,
		config,
		time.Millisecond,
		time.Second,
	)
	require.NoError(t, err)
	require.GreaterOrEqual(t, calls.Load(), int32(2))

	saved, err := clientcmd.LoadFromFile(path)
	require.NoError(t, err)
	require.Equal(t, server.URL, saved.Clusters["vcluster-ready-test"].Server)
	require.Contains(
		t,
		saved.Contexts,
		"host",
		"the existing host context must survive publication",
	)
}

func TestMergeReadyVClusterKubeconfigRejectsInvalidResponse(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("not ready"))
	}))
	t.Cleanup(server.Close)

	path, original := readinessHostKubeconfig(t)
	err := mergeReadyVClusterKubeconfig(
		context.Background(),
		path,
		readinessNestedKubeconfig(t, server.URL),
		10*time.Millisecond,
		30*time.Millisecond,
	)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.ErrorIs(t, err, errUnexpectedReadyzResponse)
	require.ErrorContains(t, err, `"not ready"`)

	//nolint:gosec // G304: path is created by the test (temp directory).
	after, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, original, after)
}

func TestMergeReadyVClusterKubeconfigRejectsRefusedConnection(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.NotFoundHandler())
	endpoint := server.URL
	server.Close()

	path, original := readinessHostKubeconfig(t)
	err := mergeReadyVClusterKubeconfig(
		context.Background(),
		path,
		readinessNestedKubeconfig(t, endpoint),
		time.Millisecond,
		30*time.Millisecond,
	)
	require.ErrorIs(t, err, context.DeadlineExceeded)

	//nolint:gosec // G304: path is created by the test (temp directory).
	after, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, original, after)
}

func TestMergeReadyVClusterKubeconfigBoundsBlockedRequest(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}))
	t.Cleanup(server.Close)

	path, original := readinessHostKubeconfig(t)
	err := mergeReadyVClusterKubeconfig(
		context.Background(),
		path,
		readinessNestedKubeconfig(t, server.URL),
		time.Millisecond,
		30*time.Millisecond,
	)
	require.ErrorIs(t, err, context.DeadlineExceeded)

	//nolint:gosec // G304: path is created by the test (temp directory).
	after, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, original, after)
}

func TestMergeReadyVClusterKubeconfigHonorsCancellation(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("ok"))
	}))
	t.Cleanup(server.Close)

	path, original := readinessHostKubeconfig(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	err := mergeReadyVClusterKubeconfig(
		ctx,
		path,
		readinessNestedKubeconfig(t, server.URL),
		time.Millisecond,
		time.Second,
	)
	require.ErrorIs(t, err, context.Canceled)

	//nolint:gosec // G304: path is created by the test (temp directory).
	after, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, original, after)
}

func TestMergeReadyVClusterKubeconfigChecksReadinessWithoutOutputPath(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	t.Cleanup(server.Close)

	err := mergeReadyVClusterKubeconfig(
		context.Background(),
		"",
		readinessNestedKubeconfig(t, server.URL),
		time.Millisecond,
		30*time.Millisecond,
	)
	require.ErrorIs(t, err, context.DeadlineExceeded)
}

func TestMergeReadyVClusterKubeconfigRejectsInvalidConfig(t *testing.T) {
	t.Parallel()

	path, original := readinessHostKubeconfig(t)
	err := mergeReadyVClusterKubeconfig(
		context.Background(),
		path,
		[]byte("invalid"),
		time.Millisecond,
		time.Second,
	)
	require.Error(t, err)

	//nolint:gosec // G304: path is created by the test (temp directory).
	after, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, original, after)
}

func readinessHostKubeconfig(t *testing.T) (string, []byte) {
	t.Helper()

	config := clientcmdapi.NewConfig()
	config.Clusters["host"] = &clientcmdapi.Cluster{Server: "https://host.invalid"}
	config.AuthInfos["host"] = &clientcmdapi.AuthInfo{}
	config.Contexts["host"] = &clientcmdapi.Context{Cluster: "host", AuthInfo: "host"}
	config.CurrentContext = "host"
	data, err := clientcmd.Write(*config)
	require.NoError(t, err)

	path := filepath.Join(t.TempDir(), "kubeconfig")
	require.NoError(t, os.WriteFile(path, data, 0o600))

	return path, data
}

func readinessNestedKubeconfig(t *testing.T, endpoint string) []byte {
	t.Helper()

	config := clientcmdapi.NewConfig()
	config.Clusters["original"] = &clientcmdapi.Cluster{Server: "https://secret-endpoint.invalid"}
	config.AuthInfos["original"] = &clientcmdapi.AuthInfo{Token: "fixture-token"}
	config.Contexts["original"] = &clientcmdapi.Context{Cluster: "original", AuthInfo: "original"}
	config.CurrentContext = "original"
	data, err := clientcmd.Write(*config)
	require.NoError(t, err)

	rewritten, err := rewriteVClusterKubeconfig(data, endpoint, "ready-test")
	require.NoError(t, err)

	return rewritten
}
