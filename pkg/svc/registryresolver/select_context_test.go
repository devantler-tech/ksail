package registryresolver_test

import (
	"path/filepath"
	"testing"

	v1alpha1 "github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/devantler-tech/ksail/v7/pkg/svc/registryresolver"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
)

// The name of a context can be the user's choice, so the server decides whether two contexts lead to
// the same cluster.
func TestSelectContextComparesTheServers(t *testing.T) {
	t.Parallel()

	const (
		ownServer   = "https://127.0.0.1:6443"
		otherServer = "https://127.0.0.1:7443"
	)

	for name, test := range map[string]struct {
		selected string
		contexts map[string]string
		stops    bool
	}{
		"another cluster": {
			"admin@other", map[string]string{"kind-mine": ownServer, "admin@other": otherServer}, true,
		},
		"another cluster, custom name": {
			"prod", map[string]string{"kind-mine": ownServer, "prod": otherServer}, true,
		},
		"another cluster, same name, other distribution": {
			"admin@mine", map[string]string{"kind-mine": ownServer, "admin@mine": otherServer}, true,
		},
		"own cluster of another distribution than ksail.yaml says": {
			"k3k-mine", map[string]string{"k3k-mine": ownServer, "prod": otherServer}, false,
		},
		"another cluster, own one only known by its name": {
			"prod", map[string]string{"k3k-mine": ownServer, "prod": otherServer}, true,
		},
		"own cluster": {
			"kind-mine", map[string]string{"kind-mine": ownServer, "prod": otherServer}, false,
		},
		"own cluster, custom name": {
			"dev", map[string]string{"kind-mine": ownServer, "dev": ownServer}, false,
		},
		"own cluster not in the kubeconfig": {
			"prod", map[string]string{"prod": ownServer, "kind-third": otherServer}, false,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			path := kubeconfigWithServers(t, test.selected, test.contexts)

			got, err := registryresolver.SelectContext(
				projectMine(
					v1alpha1.DistributionVanilla,
				),
				&registryresolver.Clients{Kubeconfig: path},
			)

			if !test.stops {
				require.NoError(t, err)
				assert.Equal(t, test.selected, got)

				return
			}

			require.ErrorIs(t, err, registryresolver.ErrAnotherClusterSelected)
			require.ErrorContains(t, err, `connection.context to "`+test.selected+`"`)
		})
	}
}

// A renamed context still leads to the cluster entry that the distribution wrote.
func TestSelectContextFindsTheClusterBehindARenamedContext(t *testing.T) {
	t.Parallel()

	for name, test := range map[string]struct {
		distribution v1alpha1.Distribution
		clusterEntry string
	}{
		"Vanilla": {v1alpha1.DistributionVanilla, "kind-mine"},
		"K3s":     {v1alpha1.DistributionK3s, "k3d-mine"},
		"Talos":   {v1alpha1.DistributionTalos, "mine"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			path := kubeconfigWithServers(t, "prod", map[string]string{
				test.clusterEntry: "https://127.0.0.1:6443", "prod": "https://127.0.0.1:7443",
			})

			config, err := clientcmd.LoadFromFile(path)
			require.NoError(t, err)

			config.Contexts["dev"] = config.Contexts[test.clusterEntry]
			delete(config.Contexts, test.clusterEntry)

			project := projectMine(test.distribution)
			clients := &registryresolver.Clients{Kubeconfig: path}

			require.NoError(t, clientcmd.WriteToFile(*config, path))

			_, err = registryresolver.SelectContext(project, clients)
			require.ErrorIs(t, err, registryresolver.ErrAnotherClusterSelected)

			config.CurrentContext = "dev"
			require.NoError(t, clientcmd.WriteToFile(*config, path))

			got, err := registryresolver.SelectContext(project, clients)
			require.NoError(t, err)
			assert.Equal(t, "dev", got)
		})
	}
}

func projectMine(distribution v1alpha1.Distribution) *registryresolver.Project {
	return &registryresolver.Project{ClusterNames: []string{"mine"}, Distribution: distribution}
}

// kubeconfigWithServers writes a kubeconfig whose contexts lead to the given servers.
func kubeconfigWithServers(t *testing.T, selected string, servers map[string]string) string {
	t.Helper()

	config := clientcmdapi.NewConfig()
	config.CurrentContext = selected
	config.AuthInfos["user"] = &clientcmdapi.AuthInfo{}

	for name, server := range servers {
		config.Clusters[name] = &clientcmdapi.Cluster{Server: server}
		config.Contexts[name] = &clientcmdapi.Context{Cluster: name, AuthInfo: "user"}
	}

	path := filepath.Join(t.TempDir(), "kubeconfig")
	require.NoError(t, clientcmd.WriteToFile(*config, path))

	return path
}
