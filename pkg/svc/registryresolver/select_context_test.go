package registryresolver_test

import (
	"path/filepath"
	"testing"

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
		"own cluster": {
			"kind-mine", map[string]string{"kind-mine": ownServer, "prod": otherServer}, false,
		},
		"own cluster, custom name": {
			"dev", map[string]string{"kind-mine": ownServer, "dev": ownServer}, false,
		},
		"own cluster, name of another one": {
			"kind-alias", map[string]string{"kind-mine": ownServer, "kind-alias": ownServer}, false,
		},
		"own cluster not in the kubeconfig": {
			"prod", map[string]string{"prod": ownServer, "kind-third": otherServer}, false,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			clients := &registryresolver.Clients{
				Kubeconfig: kubeconfigWithServers(t, test.selected, test.contexts),
			}

			got, err := registryresolver.SelectContext(
				&registryresolver.Project{ClusterNames: []string{"mine"}}, clients,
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
