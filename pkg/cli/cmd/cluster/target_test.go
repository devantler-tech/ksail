package cluster_test

import (
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/cli/cmd/cluster"
	vclusterprovisioner "github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/vcluster"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBackupAndRestoreFindTheNamedCluster(t *testing.T) {
	t.Parallel()

	const eks = "me@dev.eu-north-1.eksctl.io"

	for name, contextName := range map[string]string{
		"dev": "kind-dev", "a": "k3d-a", "b": "k3k-b", "c": "admin@c", "d": "vcluster-docker_d",
		"e": vclusterprovisioner.KubernetesContextName("e"), "f": "kwok-f", "plain": "plain",
		"prod-dev-eu": "prod-dev-eu", "g (Vanilla)": "kind-g", "prod (eu)": "prod (eu)",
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

	found, err := cluster.ExportResolveNamedContext([]string{"kind-active", eks}, "dev")
	require.NoError(t, err)
	assert.Equal(t, eks, found)
}

func TestBackupAndRestoreRefuseAContextThatOnlyContainsTheName(t *testing.T) {
	t.Parallel()

	for _, contextName := range []string{
		"kind-dev-eu", "prod-dev-eu", "org-dev-account", "me@dev-eu.eu-north-1.eksctl.io", "admin@mydev",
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
	}
}
