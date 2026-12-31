package registryresolver_test

import (
	"cmp"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/registry"
	"github.com/devantler-tech/ksail/v7/pkg/svc/registryresolver"
	"github.com/docker/docker/api/types/container"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
)

const externalRegistry = "oci://ghcr.io/acme/workloads"

// clusterWithFlux serves a cluster whose Flux deploys from the address. It returns a kubeconfig in
// which the context of that cluster is selected. The other contexts lead to a cluster that never answers,
// or to the same one with "same:" in front of the name.
func clusterWithFlux(t *testing.T, address, contextName string, others ...string) string {
	t.Helper()

	server := httptest.NewServer(http.HandlerFunc(
		func(writer http.ResponseWriter, request *http.Request) {
			writer.Header().Set("Content-Type", "application/json")

			if !strings.HasSuffix(request.URL.Path, "/fluxinstances/flux") {
				writer.WriteHeader(http.StatusNotFound)

				return
			}

			_ = json.NewEncoder(writer).Encode(map[string]any{
				"apiVersion": "fluxcd.controlplane.io/v1",
				"kind":       "FluxInstance",
				"metadata":   map[string]any{"name": "flux", "namespace": "flux-system"},
				"spec": map[string]any{
					"sync": map[string]any{"url": address, "ref": "latest"},
				},
			})
		},
	))
	t.Cleanup(server.Close)

	config := clientcmdapi.NewConfig()
	config.Clusters["cluster"] = &clientcmdapi.Cluster{Server: server.URL}
	config.Clusters["none"] = &clientcmdapi.Cluster{Server: "https://127.0.0.1:1"}
	config.AuthInfos["user"] = &clientcmdapi.AuthInfo{}
	config.Contexts[contextName] = &clientcmdapi.Context{Cluster: "cluster", AuthInfo: "user"}
	config.CurrentContext = contextName

	for _, other := range others {
		target := "none"
		if name, same := strings.CutPrefix(other, "same:"); same {
			other, target = name, "cluster"
		}

		config.Contexts[other] = &clientcmdapi.Context{Cluster: target, AuthInfo: "user"}
	}

	path := filepath.Join(t.TempDir(), "kubeconfig")
	require.NoError(t, clientcmd.WriteToFile(*config, path))

	return path
}

// dockerWithRegistry makes Docker answer with one registry that KSail created, on port 5001.
func dockerWithRegistry(t *testing.T, name string, mounts ...container.MountPoint) {
	t.Helper()

	server := httptest.NewServer(http.HandlerFunc(
		func(writer http.ResponseWriter, _ *http.Request) {
			writer.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(writer).Encode([]container.Summary{{
				ID: name, Names: []string{"/" + name}, State: "running",
				Labels: map[string]string{"io.ksail.registry": name},
				Ports:  []container.Port{{PrivatePort: 5000, PublicPort: 5001}},
				Mounts: mounts,
			}})
		},
	))
	t.Cleanup(server.Close)
	t.Setenv("DOCKER_HOST", "tcp://"+server.Listener.Addr().String())
}

type selectedClusterCase struct {
	selected, address, container string
	others                       []string
	configured                   string
	unnamed                      bool
	stops                        bool
}

func selectedClusterCases() map[string]selectedClusterCase {
	const localRegistry = "oci://localhost:5001/k8s"

	return map[string]selectedClusterCase{
		"another cluster, external": {
			selected: "admin@other", address: externalRegistry,
			others: []string{"kind-mine"}, stops: true,
		},
		"another nested cluster, external": {
			selected: "k3k-other", address: externalRegistry,
			others: []string{"kind-mine"}, stops: true,
		},
		"another cluster, local": {
			selected: "kind-other", address: localRegistry, stops: true,
		},
		"another cluster, local, custom context": {
			selected: "dev", address: localRegistry, stops: true,
		},
		"own cluster, external": {
			selected: "kind-mine", address: externalRegistry, others: []string{"admin@other"},
		},
		"own cluster, local": {
			selected: "kind-mine", address: localRegistry, container: "mine-local-registry",
		},
		// In CI there is often one context and no Docker. It can also be the project's own cluster
		// that was created with --name.
		"the only cluster, named otherwise": {selected: "admin@other", address: externalRegistry},
		"another cluster, configured": {
			selected: "admin@other", configured: "admin@other", address: externalRegistry,
			others: []string{"kind-mine"},
		},
		"another cluster, local, configured": {
			selected: "dev", configured: "dev", address: localRegistry,
		},
		"another cluster, custom context": {
			selected: "dev", address: externalRegistry,
			others: []string{"kind-mine"}, stops: true,
		},
		"another cluster, same name": {
			selected: "admin@mine", address: externalRegistry,
			others: []string{"kind-mine"}, stops: true,
		},
		"own cluster, custom context": {
			selected: "dev", address: externalRegistry,
			others: []string{"same:kind-mine", "admin@other"},
		},
		"project without a name": {
			selected: "admin@other", address: externalRegistry,
			others: []string{"kind-mine"}, unnamed: true,
		},
	}
}

// Without a context for the project's own cluster, nothing shows whether the selected one is it. It can
// be the project's under another name (--name), or a cluster of somebody else.
//
//nolint:paralleltest // Uses t.Setenv.
func TestResolveRegistryAsksWhenTheSelectedClusterIsUnknown(t *testing.T) {
	answer := func(yes bool) func(string, string) bool {
		return func(contextName, address string) bool {
			assert.Equal(t, "admin@other", contextName)
			assert.Equal(t, "ghcr.io/acme/workloads", address)

			return yes
		}
	}

	for name, test := range map[string]struct {
		confirm    func(string, string) bool
		others     []string
		configured string
		stops      bool
	}{
		"nobody to ask":    {others: []string{"kind-third"}, stops: true},
		"answered no":      {confirm: answer(false), others: []string{"kind-third"}, stops: true},
		"answered yes":     {confirm: answer(true), others: []string{"kind-third"}},
		"the only context": {},
		"configured":       {others: []string{"kind-third"}, configured: "admin@other"},
	} {
		t.Run(name, func(t *testing.T) {
			dockerWithRegistry(t, "third-local-registry")

			cfg := &v1alpha1.Cluster{}
			cfg.Spec.Cluster.Connection.Context = test.configured
			cfg.Spec.Cluster.Connection.Kubeconfig = clusterWithFlux(
				t, externalRegistry, "admin@other", test.others...,
			)

			info, err := registryresolver.ResolveRegistry(
				t.Context(),
				registryresolver.ResolveRegistryOptions{
					ClusterConfig: cfg,
					Project: &registryresolver.Project{
						ClusterNames: []string{"mine"},
					},
					ConfirmSelectedCluster: test.confirm,
				},
			)

			if !test.stops {
				require.NoError(t, err)
				assert.Equal(t, "cluster:FluxInstance", info.Source)

				return
			}

			require.ErrorIs(t, err, registryresolver.ErrSelectedClusterUnconfirmed)
			require.ErrorContains(t, err, "context: admin@other")
			require.ErrorContains(t, err, "--registry ghcr.io/acme/workloads")
		})
	}
}

// A new project names its cluster, but no registry and no context. The address then comes from the
// cluster that happens to be selected, and that can be another one.
//
//nolint:paralleltest // Uses t.Setenv.
func TestResolveRegistryStopsWhenTheSelectedClusterIsAnotherOne(t *testing.T) {
	for name, test := range selectedClusterCases() {
		t.Run(name, func(t *testing.T) {
			dockerWithRegistry(t, cmp.Or(test.container, "other-local-registry"))

			cfg := &v1alpha1.Cluster{}
			cfg.Spec.Cluster.Connection.Kubeconfig = clusterWithFlux(
				t, test.address, test.selected, test.others...,
			)
			cfg.Spec.Cluster.Connection.Context = test.configured

			if !test.unnamed {
				cfg.Name = "mine"
			}

			info, err := registryresolver.ResolveRegistry(
				t.Context(),
				registryresolver.ResolveRegistryOptions{
					ClusterConfig: cfg,
					Project:       projectMine(v1alpha1.DistributionVanilla),
				},
			)

			if !test.stops {
				require.NoError(t, err)
				assert.Equal(t, "cluster:FluxInstance", info.Source)

				return
			}

			require.ErrorIs(t, err, registryresolver.ErrRegistryOfAnotherCluster)
			require.ErrorContains(t, err, `"mine"`)
			require.ErrorContains(t, err, test.selected)
			require.ErrorContains(t, err, strings.TrimPrefix(test.address, "oci://"))
		})
	}
}

// Two clusters can come from one project, because --name gives a cluster another name. Its registry's
// volume then shows that it is the project's own.
//
//nolint:paralleltest // Uses t.Setenv.
func TestResolveRegistryAcceptsTheProjectsClusterUnderAnotherName(t *testing.T) {
	dir := t.TempDir()
	dockerWithRegistry(t, "renamed-local-registry", container.MountPoint{
		Name:        registry.BuildLocalRegistryVolumeName("renamed", dir),
		Destination: "/var/lib/registry",
	})

	cfg := &v1alpha1.Cluster{}
	cfg.Name = "mine"
	cfg.Spec.Cluster.Connection.Kubeconfig = clusterWithFlux(
		t, "oci://localhost:5001/k8s", "kind-renamed", "kind-mine",
	)

	info, err := registryresolver.ResolveRegistry(
		t.Context(),
		registryresolver.ResolveRegistryOptions{
			ClusterConfig: cfg,
			Project:       &registryresolver.Project{ClusterNames: []string{"mine"}, Dir: dir},
		},
	)
	require.NoError(t, err)
	assert.Equal(t, int32(5001), info.Port)
}
