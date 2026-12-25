package cluster_test

import (
	"bytes"
	"context"
	"errors"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/devantler-tech/ksail/v7/pkg/cli/cmd/cluster"
	"github.com/devantler-tech/ksail/v7/pkg/cli/setup/localregistry"
	clusterprovisioner "github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/client-go/tools/clientcmd"
)

const nodeServer = "https://203.0.113.5:6443"

var errFloatingIPLookup = errors.New("the token was rejected")

// floatingIPProvisioner refreshes the kubeconfig the way the Talos provisioner does: with
// a control-plane node as the server.
type floatingIPProvisioner struct {
	fakeProvisioner

	t          *testing.T
	kubeconfig string
	address    string
	err        error

	// editDuringLookup is the server another process saves while the address is looked up.
	editDuringLookup string
}

func (p *floatingIPProvisioner) RefreshKubeconfig(context.Context, string) error {
	setKubeconfigServer(p.t, p.kubeconfig, nodeServer)

	return nil
}

func (p *floatingIPProvisioner) FloatingIPAddress(context.Context, string) (string, error) {
	if p.editDuringLookup != "" {
		setKubeconfigServer(p.t, p.kubeconfig, p.editDuringLookup)
	}

	return p.address, p.err
}

type floatingIPFactory struct{ provisioner *floatingIPProvisioner }

func (f floatingIPFactory) Create(
	context.Context, *v1alpha1.Cluster,
) (clusterprovisioner.Provisioner, any, error) {
	return f.provisioner, nil, nil
}

func setKubeconfigServer(t *testing.T, path, server string) {
	t.Helper()

	config, err := clientcmd.LoadFromFile(path)
	require.NoError(t, err)

	config.Clusters["test"].Server = server
	require.NoError(t, clientcmd.WriteToFile(*config, path))
}

func kubeconfigServer(t *testing.T, path string) string {
	t.Helper()

	config, err := clientcmd.LoadFromFile(path)
	require.NoError(t, err)

	return config.Clusters["test"].Server
}

// TestUpdate_PutsFloatingIPBackInKubeconfig covers the saved kubeconfig after an update that
// went through a node because the floating IP was offline. Without the floating IP it would
// name that one node for good, also after a dry run.
//
//nolint:paralleltest // replaces the shared provisioner factory
func TestUpdate_PutsFloatingIPBackInKubeconfig(t *testing.T) {
	const (
		offlineHost = "127.0.0.1"
		savedServer = "https://192.0.2.99:6443"
	)

	for name, test := range map[string]struct {
		address  string
		err      error
		saved    string
		edited   string
		wantNode bool
		want     string
	}{
		"the update left the node in place": {address: offlineHost},
		"the update saved another server":   {address: offlineHost, saved: savedServer, want: savedServer},
		"another process edits the file":    {address: offlineHost, edited: savedServer, want: savedServer},
		"it was not the floating IP":        {address: "192.0.2.10", wantNode: true},
		"the cluster has no floating IP":    {wantNode: true},
		"the lookup fails":                  {err: errFloatingIPLookup, wantNode: true},
	} {
		t.Run(name, func(t *testing.T) {
			cfg := offlineEndpointClusterCfg(t, true)
			path := cfg.Spec.Cluster.Connection.Kubeconfig
			original := kubeconfigServer(t, path)

			provisioner := &floatingIPProvisioner{
				t: t, kubeconfig: path, address: test.address, err: test.err,
				editDuringLookup: test.edited,
			}
			t.Cleanup(cluster.SetProvisionerFactoryForTests(floatingIPFactory{provisioner}))

			_, restore, err := cluster.ExportCreateProvisionerKeepingFloatingIP(
				newTestCmd(t), &localregistry.Context{ClusterCfg: cfg}, "test-cluster",
			)
			require.NoError(t, err)
			require.Equal(t, nodeServer, kubeconfigServer(t, path),
				"the update itself must go through the node")

			if test.saved != "" {
				setKubeconfigServer(t, path, test.saved)
			}

			restore()

			want := original
			if test.want != "" {
				want = test.want
			} else if test.wantNode {
				want = nodeServer
			}

			assert.Equal(t, want, kubeconfigServer(t, path))
		})
	}
}

// TestUpdate_WarnsWhenRestoredFloatingIPIsOffline covers an update that ends while the
// floating IP still does not answer. kubectl then fails, so the user needs the address of
// the node that works.
//
//nolint:paralleltest // replaces the shared provisioner factory
func TestUpdate_WarnsWhenRestoredFloatingIPIsOffline(t *testing.T) {
	cfg := offlineEndpointClusterCfg(t, true)
	provisioner := &floatingIPProvisioner{
		t: t, kubeconfig: cfg.Spec.Cluster.Connection.Kubeconfig, address: "127.0.0.1",
	}
	t.Cleanup(cluster.SetProvisionerFactoryForTests(floatingIPFactory{provisioner}))

	var output bytes.Buffer

	cmd := newTestCmd(t)
	cmd.SetErr(&output)

	_, restore, err := cluster.ExportCreateProvisionerKeepingFloatingIP(
		cmd, &localregistry.Context{ClusterCfg: cfg}, "test-cluster",
	)
	require.NoError(t, err)

	output.Reset()
	restore()

	assert.Contains(t, output.String(), "still does not answer")
	assert.Contains(t, output.String(), "--server "+nodeServer)
}
