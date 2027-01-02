package cluster_test

import (
	"context"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/devantler-tech/ksail/v7/pkg/cli/cmd/cluster"
	"github.com/devantler-tech/ksail/v7/pkg/cli/lifecycle"
	clusterprovisioner "github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/client-go/tools/clientcmd"
)

type dockerRecoveryPreview struct {
	updatableUpgraderFake

	path, endpoint, savedServer string
	readBaseline                func(string)
}

func (p *dockerRecoveryPreview) KeepDockerAPIServer(server string) { p.savedServer = server }

func (p *dockerRecoveryPreview) DockerRecoveryEndpoints(context.Context, string) ([]string, error) {
	return []string{p.endpoint}, nil
}

func (p *dockerRecoveryPreview) GetCurrentConfig(
	context.Context, string,
) (*v1alpha1.ClusterSpec, *v1alpha1.ProviderSpec, error) {
	p.readBaseline(p.path)

	return nil, nil, errPreviewBaseline
}

type dockerRecoveryPreviewFactory struct{ provisioner *dockerRecoveryPreview }

func (f dockerRecoveryPreviewFactory) Create(
	_ context.Context, cfg *v1alpha1.Cluster,
) (clusterprovisioner.Provisioner, any, error) {
	f.provisioner.path = cfg.Spec.Cluster.Connection.Kubeconfig

	return f.provisioner, nil, nil
}

func dockerRecoveryTestPeer(t *testing.T, token string) (*httptest.Server, *atomic.Bool) {
	t.Helper()

	authenticated := new(atomic.Bool)
	survivor := httptest.NewTLSServer(
		http.HandlerFunc(func(writer http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/version" || r.Header.Get("Authorization") != "Bearer "+token {
				writer.WriteHeader(http.StatusUnauthorized)

				return
			}

			authenticated.Store(true)
			writer.Header().Set("Content-Type", "application/json")
			_, _ = writer.Write([]byte(`{"gitVersion":"v1.38.0"}`))
		}),
	)
	t.Cleanup(survivor.Close)

	return survivor, authenticated
}

//nolint:paralleltest // changes the working directory and replaces the provisioner factory
func TestUpdateDryRunUsesSurvivingDockerControlPlane(t *testing.T) {
	const token = "fixture-token"

	survivor, authenticated := dockerRecoveryTestPeer(t, token)

	path := offlineEndpointClusterCfg(t, false).Spec.Cluster.Connection.Kubeconfig
	t.Chdir(filepath.Dir(path))
	writeFile(t, filepath.Dir(path), "ksail.yaml", configHead+`metadata:
  name: test-cluster
spec:
  cluster:
    distribution: Talos
    provider: Docker
    metricsServer: Disabled
    localRegistry:
      enabled: false
    connection:
      kubeconfig: ./config
      context: test-context
`)
	config, err := clientcmd.LoadFromFile(path)
	require.NoError(t, err)

	config.AuthInfos["test"].Token = token
	config.Clusters["test"].CertificateAuthorityData = pem.EncodeToMemory(&pem.Block{
		Type: "CERTIFICATE", Bytes: survivor.Certificate().Raw,
	})
	require.NoError(t, clientcmd.WriteToFile(*config, path))

	lostServer := config.Clusters["test"].Server

	root, err := os.OpenRoot(filepath.Dir(path))
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, root.Close()) })

	filename := filepath.Base(path)
	before := readOfflinePreviewConfig(t, root, filename)
	provisioner := &dockerRecoveryPreview{
		endpoint: survivor.URL,
		readBaseline: func(previewPath string) {
			preview, loadErr := clientcmd.LoadFromFile(previewPath)
			require.NoError(t, loadErr)
			assert.True(t, authenticated.Load())
			assert.Equal(t, survivor.URL, preview.Clusters["test"].Server)
			assert.Equal(t, "127.0.0.1", preview.Clusters["test"].TLSServerName)
			assert.Equal(t, before, readOfflinePreviewConfig(t, root, filename))
		},
	}
	t.Cleanup(cluster.SetProvisionerFactoryForTests(dockerRecoveryPreviewFactory{provisioner}))
	t.Cleanup(cluster.ExportSetUpdateUnmanagedGuard(
		func(context.Context, *lifecycle.ResolvedClusterInfo) error { return nil },
	))

	cmd := cluster.NewUpdateCmd()
	cmd.SetArgs([]string{"--dry-run"})
	require.ErrorIs(t, cmd.ExecuteContext(t.Context()), errPreviewBaseline)
	assert.NotEmpty(t, provisioner.path)
	assert.NoFileExists(t, provisioner.path)
	assert.Zero(t, provisioner.updates)
	assert.Equal(t, lostServer, provisioner.savedServer, "the replacement takes over this address")
	assert.Equal(t, before, readOfflinePreviewConfig(t, root, filename))
}
