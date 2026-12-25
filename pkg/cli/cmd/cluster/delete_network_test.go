package cluster_test

import (
	"context"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/cli/cmd/cluster"
	dockerpkg "github.com/devantler-tech/ksail/v7/pkg/client/docker"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/network"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

// deleteWithNetwork deletes the cluster of the given kubeconfig context on a Docker that holds
// one network KSail created, and returns the output and the networks the delete removed.
func deleteWithNetwork(t *testing.T, contextName, networkName string) (string, []string) {
	t.Helper()

	// Registered first so it runs last, after the restore below (t.Cleanup is LIFO).
	t.Cleanup(setupContextBasedTest(t, contextName, true, nil))

	var removed []string

	client := dockerpkg.NewMockAPIClient(t)
	client.EXPECT().
		ContainerList(mock.Anything, mock.Anything).
		Return([]container.Summary{}, nil).
		Maybe()
	client.EXPECT().
		NetworkList(mock.Anything, mock.Anything).
		Return([]network.Summary{{
			ID:   networkName + "-id",
			Name: networkName,
			Labels: map[string]string{
				"talos.owned":        "true",
				"talos.cluster.name": networkName,
			},
		}}, nil).
		Maybe()
	client.EXPECT().
		NetworkRemove(mock.Anything, mock.Anything).
		Run(func(_ context.Context, id string) { removed = append(removed, id) }).
		Return(nil).
		Maybe()

	t.Cleanup(cluster.SetDockerClientInvokerForTests(
		func(_ *cobra.Command, operation func(dockerpkg.Client) error) error {
			return operation(client)
		},
	))

	output, err := runDelete(t, []string{"--force"}, "")
	require.NoError(t, err)
	require.Contains(t, output, "cluster deleted")

	return output, removed
}

// TestDelete_K3s_RemovesItsNetwork reproduces #9083: KSail creates the network of a K3s cluster
// before k3d runs, k3d then leaves it to KSail, and KSail left it behind.
//
//nolint:paralleltest // Cannot use t.Parallel() with t.Chdir() and t.Setenv() in helper
func TestDelete_K3s_RemovesItsNetwork(t *testing.T) {
	output, removed := deleteWithNetwork(t, "k3d-my-cluster", "k3d-my-cluster")

	assert.Equal(t, []string{"k3d-my-cluster-id"}, removed)
	assert.Contains(t, output, "deleting network 'k3d-my-cluster'")
}

// TestDelete_Kind_KeepsTheSharedNetwork pins that a delete never touches the "kind" network,
// which every Kind cluster uses.
//
//nolint:paralleltest // Cannot use t.Parallel() with t.Chdir() and t.Setenv() in helper
func TestDelete_Kind_KeepsTheSharedNetwork(t *testing.T) {
	_, removed := deleteWithNetwork(t, "kind-my-cluster", kindNetworkName)

	assert.Empty(t, removed)
}
