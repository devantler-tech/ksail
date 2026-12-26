package cluster_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/cli/cmd/cluster"
	"github.com/devantler-tech/ksail/v7/pkg/cli/lifecycle"
	"github.com/devantler-tech/ksail/v7/pkg/cli/ui/confirm"
	"github.com/stretchr/testify/require"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
)

const localServer = "https://127.0.0.1:6443"

// kubeconfigWith writes a kubeconfig with the given context next to one of another cluster.
func kubeconfigWith(t *testing.T, contextName, server string) string {
	t.Helper()

	config := clientcmdapi.NewConfig()
	config.CurrentContext = contextName

	for name, address := range map[string]string{
		contextName: server, "kind-other-cluster": localServer,
	} {
		config.Clusters[name] = &clientcmdapi.Cluster{Server: address}
		config.AuthInfos[name] = &clientcmdapi.AuthInfo{Token: "test"}
		config.Contexts[name] = &clientcmdapi.Context{Cluster: name, AuthInfo: name}
	}

	path := filepath.Join(t.TempDir(), "kubeconfig")
	require.NoError(t, clientcmd.WriteToFile(*config, path))

	return path
}

// refuseAsUnmanaged makes the guard refuse, as it does when Docker lists no cluster with the name.
func refuseAsUnmanaged(t *testing.T) {
	t.Helper()

	t.Cleanup(cluster.ExportSetDeleteUnmanagedGuard(
		func(context.Context, *lifecycle.ResolvedClusterInfo) error {
			return cluster.ErrUnmanagedCluster
		},
	))
	t.Cleanup(cluster.ExportSetListDockerClusters(
		func(context.Context) (map[string]struct{}, bool) { return nil, true },
	))
}

// TestDelete_ClusterWithoutNodes covers a KSail cluster whose nodes were removed with Docker: its
// context and its registries are left (#9333). Every other unmanaged cluster stays refused.
//
//nolint:paralleltest // Cannot use t.Parallel() with t.Chdir() and t.Setenv() in helper
func TestDelete_ClusterWithoutNodes(t *testing.T) {
	for name, test := range map[string]struct {
		contextName, server, owner string
		removed                    bool
	}{
		"kind": {
			contextName: "kind-my-cluster", server: localServer, owner: "my-cluster", removed: true,
		},
		"k3d": {
			contextName: "k3d-my-cluster", server: "https://0.0.0.0:6443", owner: "my-cluster",
			removed: true,
		},
		"registries that KSail did not label": {
			contextName: "kind-my-cluster", server: localServer,
		},
		"registries of another cluster": {
			contextName: "kind-my-cluster", server: localServer, owner: "third-cluster",
		},
		"cluster on another computer": {
			contextName: "kind-my-cluster", server: "https://192.0.2.10:6443", owner: "my-cluster",
		},
		"context that KSail does not name": {
			contextName: "my-cluster", server: localServer, owner: "my-cluster",
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Cleanup(setupContextBasedTest(t, "unrelated", false, nil))
			refuseAsUnmanaged(t)

			docker := newMirrorRegistryDocker(t)
			docker.registries[mirrorRegistryID].owner = test.owner
			docker.registries[otherClusterRegistryID].owner = "other-cluster"

			kubeconfig := kubeconfigWith(t, test.contextName, test.server)
			before, err := os.ReadFile(kubeconfig) //nolint:gosec // The test wrote it.
			require.NoError(t, err)

			output, err := runDelete(
				t, []string{"--name", "my-cluster", "--kubeconfig", kubeconfig, "--force"}, "",
			)

			_, removed := docker.state(mirrorRegistryID)
			require.Equal(t, test.removed, removed, output)
			requireOtherClusterRegistryKept(t, docker, "delete")

			if !test.removed {
				require.ErrorIs(t, err, cluster.ErrUnmanagedCluster)

				after, readErr := os.ReadFile(kubeconfig) //nolint:gosec // The test wrote it.
				require.NoError(t, readErr)
				require.Equal(t, string(before), string(after))

				return
			}

			require.NoError(t, err)

			config, err := clientcmd.LoadFromFile(kubeconfig)
			require.NoError(t, err)
			require.NotContains(t, config.Contexts, test.contextName)
			require.Contains(t, config.Contexts, "kind-other-cluster")
		})
	}
}

// TestDelete_ClusterWithoutNodes_KeepsSharedEntries checks that a context of another cluster still works
// when it uses the same cluster or user entry.
//
//nolint:paralleltest // Cannot use t.Parallel() with t.Chdir() and t.Setenv() in helper
func TestDelete_ClusterWithoutNodes_KeepsSharedEntries(t *testing.T) {
	const own = "kind-my-cluster"

	t.Cleanup(setupContextBasedTest(t, "unrelated", false, nil))
	refuseAsUnmanaged(t)

	docker := newMirrorRegistryDocker(t)
	docker.registries[mirrorRegistryID].owner = "my-cluster"

	kubeconfig := kubeconfigWith(t, own, localServer)
	config, err := clientcmd.LoadFromFile(kubeconfig)
	require.NoError(t, err)

	config.Contexts["shares-user"] = &clientcmdapi.Context{
		Cluster: "kind-other-cluster", AuthInfo: own,
	}
	require.NoError(t, clientcmd.WriteToFile(*config, kubeconfig))

	output, err := runDelete(
		t, []string{"--name", "my-cluster", "--kubeconfig", kubeconfig, "--force"}, "",
	)
	require.NoError(t, err, output)

	config, err = clientcmd.LoadFromFile(kubeconfig)
	require.NoError(t, err)
	require.NotContains(t, config.Contexts, own)
	require.NotContains(t, config.Clusters, own, "nothing else uses the cluster entry")
	require.Contains(t, config.AuthInfos, own, "another context still uses the user entry")
}

// TestDelete_ClusterWithoutNodes_Declined checks that a no keeps the registries and the context.
//
//nolint:paralleltest // Cannot use t.Parallel() with t.Chdir() and t.Setenv() in helper
func TestDelete_ClusterWithoutNodes_Declined(t *testing.T) {
	t.Cleanup(setupContextBasedTest(t, "unrelated", false, nil))
	refuseAsUnmanaged(t)
	t.Cleanup(confirm.SetTTYCheckerForTests(func() bool { return true }))

	docker := newMirrorRegistryDocker(t)
	docker.registries[mirrorRegistryID].owner = "my-cluster"

	kubeconfig := kubeconfigWith(t, "kind-my-cluster", localServer)

	output, err := runDelete(
		t, []string{"--name", "my-cluster", "--kubeconfig", kubeconfig}, "no\n",
	)
	require.ErrorIs(t, err, confirm.ErrDeletionCancelled)
	require.Contains(t, output, mirrorRegistryName, "the prompt lists what a yes removes")

	_, removed := docker.state(mirrorRegistryID)
	require.False(t, removed)

	config, err := clientcmd.LoadFromFile(kubeconfig)
	require.NoError(t, err)
	require.Contains(t, config.Contexts, "kind-my-cluster")
}
