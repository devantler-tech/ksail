package cluster_test

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/devantler-tech/ksail/v7/pkg/cli/cmd/cluster"
	"github.com/devantler-tech/ksail/v7/pkg/cli/lifecycle"
	"github.com/devantler-tech/ksail/v7/pkg/cli/setup/localregistry"
	clusterprovisioner "github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
)

// offlineEndpointClusterCfg returns a Hetzner cluster whose saved kubeconfig names an
// address that refuses connections, as a floating IP does that no node claims.
func offlineEndpointClusterCfg(t *testing.T, floatingIP bool) *v1alpha1.Cluster {
	t.Helper()
	t.Cleanup(cluster.SetAPIProbeIntervalForTests(0))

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
//nolint:paralleltest // the kubeconfig staleness check is shared with tests that replace it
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
//nolint:paralleltest // the kubeconfig staleness check is shared with tests that replace it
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
//nolint:paralleltest // the kubeconfig staleness check is shared with tests that replace it
func TestRefreshAndVerifyKubeconfig_OfflineWithoutFloatingIPSkipsRefresh(t *testing.T) {
	refresher := &mockKubeconfigRefresher{}

	require.NoError(t, cluster.ExportRefreshAndVerifyKubeconfig(
		newTestCmd(t), refresher, offlineEndpointClusterCfg(t, false), "test-cluster",
	))
	assert.False(t, refresher.called)
}

// TestRefreshAndVerifyKubeconfig_OfflineFloatingIPWithoutContext covers a ksail.yaml that
// names no context. The check must then look at this cluster, not at whichever cluster the
// kubeconfig has selected.
//
//nolint:paralleltest // the kubeconfig staleness check is shared with tests that replace it
func TestRefreshAndVerifyKubeconfig_OfflineFloatingIPWithoutContext(t *testing.T) {
	answering := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(answering.Close)

	cfg := offlineEndpointClusterCfg(t, true)
	cfg.Spec.Cluster.Connection.Context = ""

	path := cfg.Spec.Cluster.Connection.Kubeconfig
	kubeconfig, err := clientcmd.LoadFromFile(path)
	require.NoError(t, err)

	kubeconfig.Contexts["admin@test-cluster"] = kubeconfig.Contexts["test-context"]
	kubeconfig.Clusters["other"] = &clientcmdapi.Cluster{Server: answering.URL}
	kubeconfig.Contexts["other"] = &clientcmdapi.Context{Cluster: "other", AuthInfo: "test"}
	kubeconfig.CurrentContext = "other"
	require.NoError(t, clientcmd.WriteToFile(*kubeconfig, path))

	refresher := &mockKubeconfigRefresher{}

	require.NoError(t, cluster.ExportRefreshAndVerifyKubeconfig(
		newTestCmd(t), refresher, cfg, "test-cluster",
	))
	assert.True(t, refresher.called, "another cluster that answers must not hide the offline one")
}

// TestUpdate_TurnsOffOfflineFloatingIP covers an update that turns off a floating IP which is
// already offline (ksail#9236). It must go through a node, and keep that node in the kubeconfig.
// Any other address that does not answer stays as it is.
//
//nolint:paralleltest // replaces the shared provisioner factory
func TestUpdate_TurnsOffOfflineFloatingIP(t *testing.T) {
	for name, test := range map[string]struct {
		provider  v1alpha1.Provider
		address   string
		err       error
		wantMoved bool
	}{
		"the address is the floating IP": {address: "127.0.0.1", wantMoved: true},
		"the address is another one":     {address: "192.0.2.10"},
		"the cluster has no floating IP": {},
		"the lookup fails":               {address: "127.0.0.1", err: errFloatingIPLookup},
		"another provider": {
			provider: v1alpha1.ProviderOmni, address: "127.0.0.1",
		},
	} {
		t.Run(name, func(t *testing.T) {
			cfg := offlineEndpointClusterCfg(t, false)
			if test.provider != "" {
				cfg.Spec.Cluster.Provider = test.provider
			}

			path := cfg.Spec.Cluster.Connection.Kubeconfig

			want := kubeconfigServer(t, path)
			if test.wantMoved {
				want = nodeServer
			}

			provisioner := &floatingIPProvisioner{
				t: t, kubeconfig: path, address: test.address, err: test.err,
			}
			t.Cleanup(cluster.SetProvisionerFactoryForTests(floatingIPFactory{provisioner}))

			_, restore, err := cluster.ExportCreateProvisionerKeepingFloatingIP(
				newTestCmd(t), &localregistry.Context{ClusterCfg: cfg}, "test-cluster",
			)
			require.NoError(t, err)
			assert.Equal(t, want, kubeconfigServer(t, path), "during the update")

			restore()
			assert.Equal(t, want, kubeconfigServer(t, path), "after the update")
		})
	}
}

var errPreviewBaseline = errors.New("could not read the preview baseline")

type previewFloatingIPProvisioner struct {
	floatingIPProvisioner
	clusterprovisioner.Updater
	node         string
	readBaseline func(string) error
}

func (p *previewFloatingIPProvisioner) RefreshKubeconfig(context.Context, string) error {
	setKubeconfigServer(p.t, p.kubeconfig, p.node)

	return nil
}

func (p *previewFloatingIPProvisioner) GetCurrentConfig(
	ctx context.Context,
	name string,
) (*v1alpha1.ClusterSpec, *v1alpha1.ProviderSpec, error) {
	err := p.readBaseline(p.kubeconfig)
	if err != nil {
		return nil, nil, err
	}

	clusterSpec, providerSpec, err := p.Updater.GetCurrentConfig(ctx, name)
	if err != nil {
		return clusterSpec, providerSpec, fmt.Errorf("read current config: %w", err)
	}

	return clusterSpec, providerSpec, nil
}

type previewFloatingIPFactory struct{ provisioner *previewFloatingIPProvisioner }

func (f previewFloatingIPFactory) Create(
	_ context.Context,
	cfg *v1alpha1.Cluster,
) (clusterprovisioner.Provisioner, any, error) {
	f.provisioner.kubeconfig = cfg.Spec.Cluster.Connection.Kubeconfig

	return f.provisioner, nil, nil
}

func setupOfflinePreviewProject(t *testing.T, path string) {
	t.Helper()

	dir := filepath.Dir(path)
	t.Chdir(dir)
	t.Setenv("TMPDIR", t.TempDir())
	t.Setenv("TMP", t.TempDir())

	writeFile(t, dir, "ksail.yaml", configHead+`metadata:
  name: test-cluster
spec:
  cluster:
    distribution: Talos
    provider: Hetzner
    metricsServer: Disabled
    localRegistry:
      enabled: false
    connection:
      kubeconfig: ./config
      context: test-context
  provider:
    hetzner:
      floatingIPEnabled: true
`)
	writeFile(t, dir, "token", "synthetic-token")

	config, err := clientcmd.LoadFromFile(path)
	require.NoError(t, err)

	config.AuthInfos["test"].TokenFile = "token"
	require.NoError(t, clientcmd.WriteToFile(*config, path))
}

func readOfflinePreviewConfig(t *testing.T, root *os.Root, name string) []byte {
	t.Helper()

	data, err := root.ReadFile(name)
	require.NoError(t, err)

	return data
}

// An offline tunnel address differs from the floating IP itself. A preview still needs
// the node endpoint for drift checks, and must leave the saved kubeconfig byte-for-byte
// intact on successful and failed runs.
//
//nolint:paralleltest // changes the working directory and replaces the provisioner factory
func TestUpdateDryRunKeepsKubeconfigWithOfflineTunnel(t *testing.T) {
	for name, baselineErr := range map[string]error{
		"success":         nil,
		"failed baseline": errPreviewBaseline,
	} {
		t.Run(name, func(t *testing.T) {
			path := offlineEndpointClusterCfg(t, true).Spec.Cluster.Connection.Kubeconfig
			setupOfflinePreviewProject(t, path)

			root, err := os.OpenRoot(filepath.Dir(path))
			require.NoError(t, err)
			t.Cleanup(func() { assert.NoError(t, root.Close()) })
			filename := filepath.Base(path)
			before := readOfflinePreviewConfig(t, root, filename)

			node := httptest.NewServer(http.NotFoundHandler())
			t.Cleanup(node.Close)

			updater := &updatableUpgraderFake{running: &v1alpha1.ClusterSpec{
				Distribution: v1alpha1.DistributionTalos,
				Provider:     v1alpha1.ProviderHetzner,
			}}
			provisioner := &previewFloatingIPProvisioner{
				floatingIPProvisioner: floatingIPProvisioner{t: t, address: "192.0.2.10"},
				Updater:               updater,
				node:                  node.URL,
				readBaseline: func(previewPath string) error {
					config, loadErr := clientcmd.LoadFromFile(previewPath)
					require.NoError(t, loadErr)
					assert.Equal(t, node.URL, config.Clusters["test"].Server)
					assert.Equal(t, filepath.Join(filepath.Dir(path), "token"),
						config.AuthInfos["test"].TokenFile)

					assert.Equal(t, before, readOfflinePreviewConfig(t, root, filename))

					return baselineErr
				},
			}
			t.Cleanup(cluster.SetProvisionerFactoryForTests(previewFloatingIPFactory{provisioner}))
			t.Cleanup(cluster.ExportSetUpdateUnmanagedGuard(
				func(context.Context, *lifecycle.ResolvedClusterInfo) error { return nil },
			))
			t.Cleanup(cluster.SetHcloudCCMInstallerFactoryForTests(nil))
			t.Cleanup(cluster.SetCSIInstallerFactoryForTests(nil))

			cmd := cluster.NewUpdateCmd()
			cmd.SetArgs([]string{"--dry-run"})
			require.ErrorIs(t, cmd.ExecuteContext(t.Context()), baselineErr)

			assert.Zero(t, updater.updates)
			assert.NotEmpty(t, provisioner.kubeconfig)
			assert.NoFileExists(t, provisioner.kubeconfig)

			assert.Equal(t, before, readOfflinePreviewConfig(t, root, filename))
		})
	}
}
