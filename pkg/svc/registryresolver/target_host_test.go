package registryresolver_test

import (
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	v1alpha1 "github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/devantler-tech/ksail/v7/pkg/svc/registryresolver"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
)

// clusterWithCredentials is a selected cluster that deploys from ghcr.io and holds a login for it. The
// kubeconfig has a second context, and none for the project's own cluster.
func clusterWithCredentials(t *testing.T) string {
	t.Helper()

	login := base64.StdEncoding.EncodeToString([]byte("someone:test"))

	server := httptest.NewServer(http.HandlerFunc(
		func(writer http.ResponseWriter, request *http.Request) {
			writer.Header().Set("Content-Type", "application/json")

			switch {
			case strings.HasSuffix(request.URL.Path, "/fluxinstances/flux"):
				_, _ = io.WriteString(writer, `{"apiVersion": "fluxcd.controlplane.io/v1",
					"kind": "FluxInstance", "spec": {"sync": {"url": "`+externalRegistry+`"}}}`)
			case strings.HasSuffix(request.URL.Path, "/secrets/ksail-registry-credentials"):
				_ = json.NewEncoder(writer).Encode(map[string]any{
					"apiVersion": "v1", "kind": "Secret",
					"data": map[string][]byte{".dockerconfigjson": []byte(
						`{"auths": {"ghcr.io": {"auth": "` + login + `"}}}`,
					)},
				})
			default:
				writer.WriteHeader(http.StatusNotFound)
			}
		},
	))
	t.Cleanup(server.Close)

	config := clientcmdapi.NewConfig()
	config.Clusters["other"] = &clientcmdapi.Cluster{Server: server.URL}
	config.Contexts["admin@other"] = &clientcmdapi.Context{Cluster: "other"}
	config.Contexts["kind-third"] = &clientcmdapi.Context{Cluster: "other"}
	config.CurrentContext = "admin@other"

	path := filepath.Join(t.TempDir(), "kubeconfig")
	require.NoError(t, clientcmd.WriteToFile(*config, path))

	return path
}

// A push to a registry that the user named does not go to the selected cluster's one. So KSail does not
// ask about that cluster, and does not send its login to another registry.
//
//nolint:paralleltest // Uses t.Setenv.
func TestResolveRegistryWithANamedTarget(t *testing.T) {
	for name, test := range map[string]struct {
		target, username string
		stops            bool
	}{
		"no target":                   {stops: true},
		"local target without a port": {target: "localhost", stops: true},
		"the same registry":           {target: "ghcr.io", username: "someone"},
		"another registry, no login":  {target: "registry.example.com"},
	} {
		t.Run(name, func(t *testing.T) {
			dockerWithRegistry(t, "third-local-registry")

			cfg := &v1alpha1.Cluster{}
			cfg.Spec.Cluster.Connection.Kubeconfig = clusterWithCredentials(t)

			info, err := registryresolver.ResolveRegistry(
				t.Context(),
				registryresolver.ResolveRegistryOptions{
					ClusterConfig: cfg,
					Project:       &registryresolver.Project{ClusterNames: []string{"mine"}},
					TargetHost:    test.target,
				},
			)

			if test.stops {
				require.ErrorIs(t, err, registryresolver.ErrSelectedClusterUnconfirmed)

				return
			}

			require.NoError(t, err)
			assert.Equal(t, test.username, info.Username)
			assert.Equal(t, test.username == "", info.Password == "")
		})
	}
}
