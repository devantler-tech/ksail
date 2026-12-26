package cluster_test

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/cli/cmd/cluster"
	vclusterprovisioner "github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/vcluster"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
)

func TestBackupAndRestoreFindTheNamedCluster(t *testing.T) {
	t.Parallel()

	for name, contextName := range map[string]string{
		"dev": "kind-dev", "a": "k3d-a", "b": "k3k-b", "c": "admin@c", "d": "vcluster-docker_d",
		"e": vclusterprovisioner.KubernetesContextName("e"), "f": "kwok-f", "plain": "plain",
		"prod-dev-eu": "prod-dev-eu", "g (Vanilla)": "g (Vanilla)", "prod (eu)": "prod (eu)",
		"mine (unmanaged)": "mine",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			contexts := []string{"kind-active", "prod-other-eu", "kind-prod", contextName}

			found, err := cluster.ExportResolveNamedContext(contexts, name)
			require.NoError(t, err)
			assert.Equal(t, contextName, found)
		})
	}

	for _, contextName := range []string{
		"me@dev.eu-north-1.eksctl.io", "arn:aws:eks:eu-north-1:123456789012:cluster/dev", "gke_project_europe-north1_dev",
	} {
		found, err := cluster.ExportResolveNamedContext([]string{"kind-active", contextName}, "dev")
		require.NoError(t, err)
		assert.Equal(t, contextName, found)
	}
}

func TestBackupAndRestoreRefuseAContextThatOnlyContainsTheName(t *testing.T) {
	t.Parallel()

	for _, contextName := range []string{
		"kind-dev-eu", "prod-dev-eu", "org-dev-account", "me@dev-eu.eu-north-1.eksctl.io", "admin@mydev",
		"gke_dev_europe-north1_other", "arn:aws:eks:eu-north-1:123456789012:cluster/my-dev",
	} {
		_, err := cluster.ExportResolveNamedContext([]string{"kind-active", contextName}, "dev")
		require.ErrorIs(t, err, cluster.ErrContextNotFound)
		require.ErrorContains(t, err, contextName)
	}
}

func TestBackupAndRestoreRefuseANameWithTwoClusters(t *testing.T) {
	t.Parallel()

	for _, second := range []string{"k3d-dev", "vcluster-dev", "dev"} {
		_, err := cluster.ExportResolveNamedContext([]string{"kind-dev", second}, "dev")
		require.ErrorIs(t, err, cluster.ErrAmbiguousCluster)
		require.ErrorContains(t, err, "full name")
	}
}

func TestTextInParenthesesBelongsToTheName(t *testing.T) {
	t.Parallel()

	for _, name := range []string{"prod (eu)", "prod (Vanilla)"} {
		for _, contextName := range []string{"kind-prod", "k3d-prod", "prod"} {
			_, err := cluster.ExportResolveNamedContext([]string{"kind-active", contextName}, name)
			require.ErrorIs(t, err, cluster.ErrContextNotFound)
		}
	}
}

func TestAnUnmanagedClusterCanBeChosen(t *testing.T) {
	t.Parallel()

	contexts := []string{"kind-dev", "dev"}

	_, err := cluster.ExportResolveNamedContext(contexts, "dev")
	require.ErrorContains(t, err, "dev (unmanaged)")

	found, err := cluster.ExportResolveNamedContext(contexts, "dev (unmanaged)")
	require.NoError(t, err)
	assert.Equal(t, "dev", found)
}

func TestAnEmptyNameIsRefused(t *testing.T) {
	t.Parallel()

	for _, command := range []*cobra.Command{cluster.NewBackupCmd(), cluster.NewRestoreCmd()} {
		command.SetArgs([]string{"archive.tar.gz", "--name", " "})
		command.SetOut(io.Discard)
		command.SetErr(io.Discard)
		require.ErrorContains(t, command.Execute(), "--name is empty")
	}
}

// TestBackupAndRestoreFollowTheProject reproduces #9346: a restore went into the selected cluster,
// although ksail.yaml named another one.
//

func TestBackupAndRestoreFollowTheProject(t *testing.T) {
	for name, test := range map[string]struct {
		connection string
		args       []string
		want       string
	}{
		"context in ksail.yaml":    {connection: "\n      context: kind-mine", want: "kind-mine"},
		"no context in ksail.yaml": {want: "kind-other"},
		"--name wins": {
			connection: "\n      context: kind-mine", args: []string{"--name", "third"},
			want: "kind-third",
		},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			t.Chdir(dir)
			t.Setenv("KUBECONFIG", "")

			config := clientcmdapi.NewConfig()
			config.CurrentContext = "kind-other"

			for _, contextName := range []string{"kind-mine", "kind-other", "kind-third"} {
				config.Clusters[contextName] = &clientcmdapi.Cluster{Server: "https://127.0.0.1:1"}
				config.Contexts[contextName] = &clientcmdapi.Context{Cluster: contextName}
			}

			require.NoError(t, clientcmd.WriteToFile(*config, "kubeconfig"))
			require.NoError(t, os.WriteFile("ksail.yaml", []byte(`apiVersion: ksail.io/v1alpha1
kind: Cluster
metadata:
  name: mine
spec:
  cluster:
    connection:
      kubeconfig: `+filepath.Join(dir, "kubeconfig")+test.connection+"\n"), 0o600))

			for _, command := range []*cobra.Command{cluster.NewBackupCmd(), cluster.NewRestoreCmd()} {
				var output bytes.Buffer

				command.SetArgs(append([]string{"archive.tar.gz"}, test.args...))
				command.SetOut(&output)
				command.SetErr(&output)

				// No cluster answers here, so only the context that they show matters.
				_ = command.Execute()

				assert.Contains(t, output.String(), "Context: "+test.want+"\n", command.Name())
			}
		})
	}
}
