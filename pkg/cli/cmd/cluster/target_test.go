package cluster_test

import (
	"io"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/cli/cmd/cluster"
	vclusterprovisioner "github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/vcluster"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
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
