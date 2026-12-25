package registryresolver_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/devantler-tech/ksail/v7/pkg/svc/registryresolver"
	"github.com/docker/docker/api/types/container"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeDocker answers container lists with one running registry for each name, on port 5001 and up.
// It applies the name filter of the request, as Docker does.
func fakeDocker(t *testing.T, names ...string) {
	t.Helper()

	server := httptest.NewServer(http.HandlerFunc(
		func(writer http.ResponseWriter, request *http.Request) {
			if !strings.HasSuffix(request.URL.Path, "/containers/json") {
				writer.WriteHeader(http.StatusOK)

				return
			}

			var filters map[string]map[string]bool

			_ = json.Unmarshal([]byte(request.URL.Query().Get("filters")), &filters)

			found := []container.Summary{}

			for index, name := range names {
				matches := len(filters["name"]) == 0
				for pattern := range filters["name"] {
					matches = matches || regexp.MustCompile(pattern).MatchString("/"+name)
				}

				if matches {
					found = append(found, container.Summary{
						ID: name, Names: []string{"/" + name}, State: "running",
						Ports: []container.Port{{
							PrivatePort: 5000,
							PublicPort:  uint16(5001 + index),
						}},
					})
				}
			}

			writer.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(writer).Encode(found)
		},
	))
	t.Cleanup(server.Close)
	t.Setenv("DOCKER_HOST", "tcp://"+server.Listener.Addr().String())
}

// A push must reach the registry of its own cluster or fail. Another cluster would deploy it.
//
//nolint:paralleltest // Uses t.Setenv.
func TestDetectRegistryFromDockerFindsOnlyTheClustersOwnRegistry(t *testing.T) {
	fakeDocker(t, "other-local-registry", "mine-local-registry")

	for _, name := range []string{"mine", "kind-mine", "k3d-mine", "admin@mine"} {
		info, err := registryresolver.DetectRegistryFromDocker(t.Context(), name)
		require.NoError(t, err, name)
		assert.Equal(t, int32(5002), info.Port, name)
	}

	for _, name := range []string{"absent", "kind-absent"} {
		_, err := registryresolver.DetectRegistryFromDocker(t.Context(), name)
		require.ErrorIs(t, err, registryresolver.ErrNoLocalRegistry, name)
	}
}

// Without a registry of its own a push stops and says how to name one.
//
//nolint:paralleltest // Uses t.Setenv.
func TestResolveRegistryStopsWhenOnlyAnotherClusterHasOne(t *testing.T) {
	fakeDocker(t, "other-local-registry")

	_, err := registryresolver.ResolveRegistry(t.Context(), registryresolver.ResolveRegistryOptions{
		ClusterConfig: &v1alpha1.Cluster{},
		ClusterName:   "kind-mine",
		// No cluster can be reached through a file that does not exist.
		Clients: &registryresolver.Clients{Kubeconfig: filepath.Join(t.TempDir(), "none")},
	})

	require.ErrorIs(t, err, registryresolver.ErrNoRegistryFound)
	assert.Contains(t, err.Error(), "--registry")
}
