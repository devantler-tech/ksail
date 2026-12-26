package vclusterprovisioner_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	vclusterprovisioner "github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/vcluster"
	loftlog "github.com/loft-sh/log"
	"github.com/loft-sh/vcluster/pkg/cli"
	"github.com/loft-sh/vcluster/pkg/cli/flags"
	"github.com/stretchr/testify/require"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
)

const demoContext = "vcluster-docker_demo"

var errNotReady = errors.New("timeout waiting for vcluster to become ready")

func kubeconfigWith(contextName string) clientcmdapi.Config {
	config := clientcmdapi.NewConfig()
	config.Clusters[contextName] = &clientcmdapi.Cluster{Server: "https://127.0.0.1:8443"}
	config.AuthInfos[contextName] = &clientcmdapi.AuthInfo{Token: "token"}
	config.Contexts[contextName] = &clientcmdapi.Context{
		Cluster: contextName, AuthInfo: contextName,
	}
	config.CurrentContext = contextName

	return *config
}

func writeKubeconfig(t *testing.T, path, contextName string) {
	t.Helper()
	require.NoError(t, clientcmd.WriteToFile(kubeconfigWith(contextName), path))
}

// TestConnectAddsClusterToChosenKubeconfig keeps the entries that are already in the chosen file, and
// leaves the files of KUBECONFIG alone.
func TestConnectAddsClusterToChosenKubeconfig(t *testing.T) {
	dir := t.TempDir()
	chosen := filepath.Join(dir, "chosen")
	other := filepath.Join(dir, "other")

	writeKubeconfig(t, chosen, "kind-existing")
	writeKubeconfig(t, other, "kind-other")
	t.Setenv("KUBECONFIG", other)

	attempts := 0
	connect := func(
		_ context.Context, options *cli.ConnectOptions, _ *flags.GlobalFlags,
		_ string, _ []string, _ loftlog.Logger,
	) error {
		attempts++
		if attempts == 1 {
			return errNotReady
		}

		require.False(t, options.UpdateCurrent, "the SDK would pick a file of its own")

		return clientcmd.WriteToFile(
			kubeconfigWith(options.KubeConfigContextName), options.KubeConfig,
		)
	}

	require.NoError(t, vclusterprovisioner.ConnectWithRetryForTest(
		t.Context(), &flags.GlobalFlags{}, "demo", chosen, loftlog.Discard, connect,
	))

	config, err := clientcmd.LoadFromFile(chosen)
	require.NoError(t, err)
	require.Contains(t, config.Contexts, demoContext)
	require.Contains(t, config.Contexts, "kind-existing")
	require.Equal(t, demoContext, config.CurrentContext)

	untouched, err := clientcmd.LoadFromFile(other)
	require.NoError(t, err)
	require.NotContains(t, untouched.Contexts, demoContext)
}

// TestRemoveContext covers delete: the chosen file wins, and without one the first file of
// KUBECONFIG is used, where create put the cluster.
func TestRemoveContext(t *testing.T) {
	for name, useChosen := range map[string]bool{"chosen file": true, "first of KUBECONFIG": false} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			chosen := filepath.Join(dir, "chosen")
			first := filepath.Join(dir, "first")
			second := filepath.Join(dir, "second")

			for _, path := range []string{chosen, first, second} {
				writeKubeconfig(t, path, demoContext)
			}

			t.Setenv("KUBECONFIG", first+string(os.PathListSeparator)+second)

			provisioner := vclusterprovisioner.NewProvisioner("demo", "", false, nil)
			cleaned := first

			if useChosen {
				provisioner.WithKubeconfig(chosen)

				cleaned = chosen
			}

			require.NoError(t, provisioner.RemoveContextForTest("demo"))

			for _, path := range []string{chosen, first, second} {
				config, err := clientcmd.LoadFromFile(path)
				require.NoError(t, err)

				_, found := config.Contexts[demoContext]
				require.Equal(t, path != cleaned, found, path)
			}
		})
	}
}
