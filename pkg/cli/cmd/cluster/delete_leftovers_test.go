package cluster_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/devantler-tech/ksail/v7/pkg/cli/cmd/cluster"
	"github.com/devantler-tech/ksail/v7/pkg/cli/lifecycle"
	"github.com/devantler-tech/ksail/v7/pkg/cli/ui/confirm"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/clustererr"
	"github.com/devantler-tech/ksail/v7/pkg/svc/state"
	"github.com/stretchr/testify/require"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
)

// localServer is an address on this computer where nothing listens.
const localServer = "https://127.0.0.1:1"

// listeningServer is an address on this computer that answers, like the forwarded port of a cluster
// that runs inside another one.
func listeningServer(t *testing.T) string {
	t.Helper()

	server := httptest.NewTLSServer(http.NotFoundHandler())
	t.Cleanup(server.Close)

	return server.URL
}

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

func contentOf(t *testing.T, path string) string {
	t.Helper()

	content, err := os.ReadFile(path) //nolint:gosec // The test wrote it.
	require.NoError(t, err)

	return string(content)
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

type leftoverCase struct {
	contextName, server, owner string
	removed                    bool
}

func leftoverCases(t *testing.T) map[string]leftoverCase {
	t.Helper()

	return map[string]leftoverCase{
		"kind": {
			contextName: "kind-my-cluster", server: localServer, owner: "my-cluster", removed: true,
		},
		"k3d": {
			contextName: "k3d-my-cluster", server: "https://0.0.0.0:1", owner: "my-cluster",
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
		"cluster inside another Kubernetes cluster": {
			contextName: "k3k-my-cluster", server: localServer, owner: "my-cluster",
		},
		"cluster that still answers": {
			contextName: "kwok-my-cluster", server: listeningServer(t), owner: "my-cluster",
		},
		"context that KSail does not name": {
			contextName: "my-cluster", server: localServer, owner: "my-cluster",
		},
	}
}

// TestDelete_ClusterWithoutNodes covers a KSail cluster whose nodes were removed with Docker: its
// context and its registries are left (#9333). Every other unmanaged cluster stays refused.
//
//nolint:paralleltest // Cannot use t.Parallel() with t.Chdir() and t.Setenv() in helper
func TestDelete_ClusterWithoutNodes(t *testing.T) {
	for name, test := range leftoverCases(t) {
		t.Run(name, func(t *testing.T) {
			t.Cleanup(setupContextBasedTest(t, "unrelated", false, nil))
			refuseAsUnmanaged(t)

			docker := newMirrorRegistryDocker(t)
			docker.registries[mirrorRegistryID].owner = test.owner
			docker.registries[otherClusterRegistryID].owner = "other-cluster"

			kubeconfig := kubeconfigWith(t, test.contextName, test.server)
			before := contentOf(t, kubeconfig)

			output, err := runDelete(
				t, []string{"--name", "my-cluster", "--kubeconfig", kubeconfig, "--force"}, "",
			)

			_, removed := docker.state(mirrorRegistryID)
			require.Equal(t, test.removed, removed, output)
			requireOtherClusterRegistryKept(t, docker, "delete")

			if !test.removed {
				require.ErrorIs(t, err, cluster.ErrUnmanagedCluster)

				require.Equal(t, before, contentOf(t, kubeconfig))

				return
			}

			require.NoError(t, err)

			after := contentOf(t, kubeconfig)
			require.NotContains(t, after, test.contextName)
			require.Contains(t, after, "kind-other-cluster")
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

// TestDelete_MissingCluster_RemovesOnlyItsSavedState covers a cluster that was removed without KSail.
// What KSail saved about it must not wait for a new cluster with the same name (#8501).
//
//nolint:paralleltest // Cannot use t.Parallel() with t.Chdir() and t.Setenv() in helper
func TestDelete_MissingCluster_RemovesOnlyItsSavedState(t *testing.T) {
	const name = "gone-cluster"

	testCases := []struct {
		name     string
		provider v1alpha1.Provider
		existing map[string]struct{}
		complete bool
		removed  bool
	}{
		{
			name:     "saved for Docker",
			provider: v1alpha1.ProviderDocker,
			complete: true,
			removed:  true,
		},
		{name: "saved without a provider", complete: true, removed: true},
		{name: "saved for another provider", provider: v1alpha1.ProviderHetzner, complete: true},
		{
			name:     "a cluster with that name exists after all",
			provider: v1alpha1.ProviderDocker,
			existing: map[string]struct{}{name: {}},
			complete: true,
		},
		{name: "Docker cannot list the clusters", provider: v1alpha1.ProviderDocker},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Cleanup(setupContextBasedTest(t, "unrelated", false, nil))
			t.Cleanup(cluster.ExportSetListDockerClusters(
				func(context.Context) (map[string]struct{}, bool) {
					return testCase.existing, testCase.complete
				},
			))
			t.Cleanup(func() { _ = state.DeleteClusterState(name) })

			require.NoError(t, state.SaveClusterSpec(name, &v1alpha1.ClusterSpec{
				Distribution: v1alpha1.DistributionVanilla,
				Provider:     testCase.provider,
			}))

			output, err := runDelete(t, []string{"--name", name, "--force"}, "")
			require.ErrorIs(t, err, clustererr.ErrClusterNotFound)

			_, err = state.LoadClusterSpec(name)
			if testCase.removed {
				require.ErrorIs(t, err, state.ErrStateNotFound)
				require.Contains(t, output, "its saved state was removed")
			} else {
				require.NoError(t, err)
				require.NotContains(t, output, "saved state")
			}
		})
	}
}
