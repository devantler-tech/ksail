package docker_test

import (
	"context"
	"errors"
	"testing"

	dockerclient "github.com/devantler-tech/ksail/v7/pkg/client/docker"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provider"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provider/docker"
	"github.com/docker/docker/api/types/container"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

// testClusterName is used across multiple tests.
const testClusterName = "test-cluster"

// errContainerList simulates a Docker API error.
var errContainerList = errors.New("failed to list containers")

// newKindContainers creates test containers with Kind naming convention.
func newKindContainers(_ string) []container.Summary {
	return []container.Summary{
		{
			ID:    "cp1",
			Names: []string{"/" + testClusterName + "-control-plane"},
			State: "running",
		},
		{
			ID:    "w1",
			Names: []string{"/" + testClusterName + "-worker"},
			State: "running",
		},
	}
}

// newK3dContainers creates test containers with K3d labels.
func newK3dContainers(clusterName string) []container.Summary {
	return []container.Summary{
		{
			ID:    "s1",
			Names: []string{"/" + "k3d-" + clusterName + "-server-0"},
			State: "running",
			Labels: map[string]string{
				docker.LabelK3dCluster: clusterName,
				docker.LabelK3dRole:    "server",
			},
		},
		{
			ID:    "a1",
			Names: []string{"/" + "k3d-" + clusterName + "-agent-0"},
			State: "running",
			Labels: map[string]string{
				docker.LabelK3dCluster: clusterName,
				docker.LabelK3dRole:    "agent",
			},
		},
	}
}

// newTalosContainers creates test containers with Talos labels.
func newTalosContainers(clusterName string) []container.Summary {
	return []container.Summary{
		{
			ID:    "tcp1",
			Names: []string{"/" + clusterName + "-controlplane-1"},
			State: "running",
			Labels: map[string]string{
				docker.LabelTalosOwned:       "true",
				docker.LabelTalosClusterName: clusterName,
				docker.LabelTalosType:        "controlplane",
			},
		},
	}
}

// newKWOKContainers creates test containers with KWOK naming convention.
// kwokctl prepends "kwok-" to the cluster name via config.ClusterName(), so
// containers are named kwok-<cluster-name>-<component>.
func newKWOKContainers(clusterName string) []container.Summary {
	fullName := "kwok-" + clusterName

	return []container.Summary{
		{
			ID:    "etcd1",
			Names: []string{"/" + fullName + "-etcd"},
			State: "running",
		},
		{
			ID:    "api1",
			Names: []string{"/" + fullName + "-kube-apiserver"},
			State: "running",
		},
		{
			ID:    "ctrl1",
			Names: []string{"/" + fullName + "-kwok-controller"},
			State: "running",
		},
	}
}

func TestNewProvider(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		scheme docker.LabelScheme
	}{
		{"Kind", docker.LabelSchemeKind},
		{"K3d", docker.LabelSchemeK3d},
		{"Talos", docker.LabelSchemeTalos},
		{"KWOK", docker.LabelSchemeKWOK},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			client := dockerclient.NewMockAPIClient(t)
			prov := docker.NewProvider(client, tc.scheme)

			require.NotNil(t, prov)
			assert.True(t, prov.IsAvailable())
		})
	}
}

func TestProvider_IsAvailable_NilClient(t *testing.T) {
	t.Parallel()

	prov := docker.NewProvider(nil, docker.LabelSchemeKind)

	assert.False(t, prov.IsAvailable())
}

func TestProvider_ListNodes_NilClient(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	prov := docker.NewProvider(nil, docker.LabelSchemeKind)

	nodes, err := prov.ListNodes(ctx, testClusterName)

	require.Error(t, err)
	require.ErrorIs(t, err, provider.ErrProviderUnavailable)
	assert.Nil(t, nodes)
}

func TestProvider_ListNodes_Kind(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	client := dockerclient.NewMockAPIClient(t)
	containers := newKindContainers(testClusterName)

	client.EXPECT().
		ContainerList(ctx, container.ListOptions{All: true}).
		Return(containers, nil)

	prov := docker.NewProvider(client, docker.LabelSchemeKind)

	nodes, err := prov.ListNodes(ctx, testClusterName)

	require.NoError(t, err)
	require.Len(t, nodes, 2)
	assert.Equal(t, testClusterName+"-control-plane", nodes[0].Name)
	assert.Equal(t, "control-plane", nodes[0].Role)
	assert.Equal(t, testClusterName+"-worker", nodes[1].Name)
	assert.Equal(t, "worker", nodes[1].Role)
}

func TestProvider_ListNodes_KindIgnoresMirrorHelpers(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	client := dockerclient.NewMockAPIClient(t)

	client.EXPECT().
		ContainerList(ctx, container.ListOptions{All: true}).
		Return([]container.Summary{
			{
				ID:    "cp1",
				Names: []string{"/" + testClusterName + "-control-plane"},
				State: "running",
			},
			{
				ID:    "mirror1",
				Names: []string{"/" + testClusterName + "-docker.io"},
				State: "running",
			},
			{
				ID:    "mirror2",
				Names: []string{"/" + testClusterName + "-quay.io"},
				State: "running",
			},
			{
				ID:    "w1",
				Names: []string{"/" + testClusterName + "-worker"},
				State: "running",
			},
		}, nil)

	prov := docker.NewProvider(client, docker.LabelSchemeKind)

	nodes, err := prov.ListNodes(ctx, testClusterName)

	require.NoError(t, err)
	require.Len(t, nodes, 2)
	assert.Equal(t, testClusterName+"-control-plane", nodes[0].Name)
	assert.Equal(t, "control-plane", nodes[0].Role)
	assert.Equal(t, testClusterName+"-worker", nodes[1].Name)
	assert.Equal(t, "worker", nodes[1].Role)
}

// The names of other clusters and of the cluster itself can hold "worker" or "control-plane". The
// labels that Kind sets decide, so an update does not see a node too many or too few.
func TestProvider_ListNodes_KindReadsLabels(t *testing.T) {
	t.Parallel()

	kindContainer := func(cluster, name, role string) container.Summary {
		return container.Summary{
			Names: []string{"/" + cluster + "-" + name},
			Labels: map[string]string{
				docker.LabelKindCluster: cluster, docker.LabelKindRole: role,
			},
		}
	}

	client := dockerclient.NewMockAPIClient(t)
	client.EXPECT().
		ContainerList(mock.Anything, container.ListOptions{All: true}).
		Return([]container.Summary{
			kindContainer("my", "control-plane", "control-plane"),
			kindContainer("my-worker-lab", "worker", "worker"),
			kindContainer("control-plane-lab", "control-plane", "control-plane"),
			kindContainer("control-plane-lab", "worker", "worker"),
			kindContainer("control-plane-lab", "external-load-balancer", "external-load-balancer"),
		}, nil)

	prov := docker.NewProvider(client, docker.LabelSchemeKind)

	for cluster, want := range map[string][]string{
		"my":                {"control-plane"},
		"my-worker-lab":     {"worker"},
		"control-plane-lab": {"control-plane", "worker"},
	} {
		nodes, err := prov.ListNodes(context.Background(), cluster)
		require.NoError(t, err)

		roles := make([]string, 0, len(nodes))
		for _, node := range nodes {
			roles = append(roles, node.Role)
		}

		assert.Equal(t, want, roles, cluster)
	}
}

func TestProvider_ListNodes_K3d(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	client := dockerclient.NewMockAPIClient(t)
	containers := newK3dContainers(testClusterName)

	client.EXPECT().
		ContainerList(ctx, mock.MatchedBy(func(opts container.ListOptions) bool {
			return opts.All && opts.Filters.Get("label") != nil
		})).
		Return(containers, nil)

	prov := docker.NewProvider(client, docker.LabelSchemeK3d)

	nodes, err := prov.ListNodes(ctx, testClusterName)

	require.NoError(t, err)
	require.Len(t, nodes, 2)
	assert.Equal(t, "server", nodes[0].Role)
	assert.Equal(t, "agent", nodes[1].Role)
}

func TestProvider_ListNodes_Talos(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	client := dockerclient.NewMockAPIClient(t)
	containers := newTalosContainers(testClusterName)

	client.EXPECT().
		ContainerList(ctx, mock.MatchedBy(func(opts container.ListOptions) bool {
			return opts.All && opts.Filters.Get("label") != nil
		})).
		Return(containers, nil)

	prov := docker.NewProvider(client, docker.LabelSchemeTalos)

	nodes, err := prov.ListNodes(ctx, testClusterName)

	require.NoError(t, err)
	require.Len(t, nodes, 1)
	assert.Equal(t, testClusterName+"-controlplane-1", nodes[0].Name)
	assert.Equal(t, "controlplane", nodes[0].Role)
}

func TestProvider_ListNodes_Error(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	client := dockerclient.NewMockAPIClient(t)

	client.EXPECT().
		ContainerList(ctx, container.ListOptions{All: true}).
		Return(nil, errContainerList)

	prov := docker.NewProvider(client, docker.LabelSchemeKind)

	nodes, err := prov.ListNodes(ctx, testClusterName)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to list containers")
	assert.Nil(t, nodes)
}

func TestProvider_ListNodes_EmptyResult(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	client := dockerclient.NewMockAPIClient(t)

	client.EXPECT().
		ContainerList(ctx, container.ListOptions{All: true}).
		Return([]container.Summary{}, nil)

	prov := docker.NewProvider(client, docker.LabelSchemeKind)

	nodes, err := prov.ListNodes(ctx, testClusterName)

	require.NoError(t, err)
	assert.Empty(t, nodes)
}

func TestProvider_ListAllClusters_NilClient(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	prov := docker.NewProvider(nil, docker.LabelSchemeKind)

	clusters, err := prov.ListAllClusters(ctx)

	require.Error(t, err)
	require.ErrorIs(t, err, provider.ErrProviderUnavailable)
	assert.Nil(t, clusters)
}

func TestProvider_ListAllClusters_Kind(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	client := dockerclient.NewMockAPIClient(t)

	allContainers := []container.Summary{
		{ID: "1", Names: []string{"/cluster1-control-plane"}},
		{ID: "2", Names: []string{"/cluster1-worker"}},
		{ID: "3", Names: []string{"/cluster2-control-plane"}},
		{ID: "4", Names: []string{"/other-container"}},
	}

	client.EXPECT().
		ContainerList(ctx, container.ListOptions{All: true}).
		Return(allContainers, nil)

	prov := docker.NewProvider(client, docker.LabelSchemeKind)

	clusters, err := prov.ListAllClusters(ctx)

	require.NoError(t, err)
	assert.ElementsMatch(t, []string{"cluster1", "cluster2"}, clusters)
}

func TestProvider_ListAllClusters_K3d(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	client := dockerclient.NewMockAPIClient(t)

	allContainers := []container.Summary{
		{
			ID:     "1",
			Names:  []string{"/k3d-cluster1-server"},
			Labels: map[string]string{docker.LabelK3dCluster: "cluster1"},
		},
		{
			ID:     "2",
			Names:  []string{"/k3d-cluster2-server"},
			Labels: map[string]string{docker.LabelK3dCluster: "cluster2"},
		},
	}

	client.EXPECT().
		ContainerList(ctx, container.ListOptions{All: true}).
		Return(allContainers, nil)

	prov := docker.NewProvider(client, docker.LabelSchemeK3d)

	clusters, err := prov.ListAllClusters(ctx)

	require.NoError(t, err)
	assert.ElementsMatch(t, []string{"cluster1", "cluster2"}, clusters)
}

// TestProvider_ListAllClusters_Talos_OwnedFilter verifies that the Talos List
// path only enumerates KSail-owned containers (talos.owned=true): a foreign
// Talos-in-Docker container that carries talos.cluster.name but lacks the owned
// label (e.g. created directly by talosctl) must NOT appear, matching the
// pre-decomposition List() filter and keeping List() in agreement with Exists().
func TestProvider_ListAllClusters_Talos_OwnedFilter(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	client := dockerclient.NewMockAPIClient(t)

	allContainers := []container.Summary{
		{
			ID:    "1",
			Names: []string{"/owned-cp"},
			Labels: map[string]string{
				docker.LabelTalosOwned:       "true",
				docker.LabelTalosClusterName: "owned-cluster",
			},
		},
		{
			ID:    "2",
			Names: []string{"/foreign-cp"},
			Labels: map[string]string{
				// No talos.owned label — created outside KSail (e.g. talosctl).
				docker.LabelTalosClusterName: "foreign-cluster",
			},
		},
	}

	client.EXPECT().
		ContainerList(ctx, container.ListOptions{All: true}).
		Return(allContainers, nil)

	prov := docker.NewProvider(client, docker.LabelSchemeTalos)

	clusters, err := prov.ListAllClusters(ctx)

	require.NoError(t, err)
	assert.ElementsMatch(t, []string{"owned-cluster"}, clusters)
}

func TestProvider_NodesExist_NilClient(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	prov := docker.NewProvider(nil, docker.LabelSchemeKind)

	exists, err := prov.NodesExist(ctx, testClusterName)

	require.Error(t, err)
	require.ErrorIs(t, err, provider.ErrProviderUnavailable)
	assert.False(t, exists)
}

func TestProvider_NodesExist_True(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	client := dockerclient.NewMockAPIClient(t)
	containers := newKindContainers(testClusterName)

	client.EXPECT().
		ContainerList(ctx, container.ListOptions{All: true}).
		Return(containers, nil)

	prov := docker.NewProvider(client, docker.LabelSchemeKind)

	exists, err := prov.NodesExist(ctx, testClusterName)

	require.NoError(t, err)
	assert.True(t, exists)
}

func TestProvider_NodesExist_False(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	client := dockerclient.NewMockAPIClient(t)

	client.EXPECT().
		ContainerList(ctx, container.ListOptions{All: true}).
		Return([]container.Summary{}, nil)

	prov := docker.NewProvider(client, docker.LabelSchemeKind)

	exists, err := prov.NodesExist(ctx, testClusterName)

	require.NoError(t, err)
	assert.False(t, exists)
}

func TestProvider_StartNodes_NilClient(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	prov := docker.NewProvider(nil, docker.LabelSchemeKind)

	err := prov.StartNodes(ctx, testClusterName)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "provider is not available")
}

func TestProvider_StartNodes_NoNodes(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	client := dockerclient.NewMockAPIClient(t)

	client.EXPECT().
		ContainerList(ctx, container.ListOptions{All: true}).
		Return([]container.Summary{}, nil)

	prov := docker.NewProvider(client, docker.LabelSchemeKind)

	err := prov.StartNodes(ctx, testClusterName)

	require.Error(t, err)
	require.ErrorIs(t, err, provider.ErrNoNodes)
}

func TestProvider_StartNodes_Success(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	client := dockerclient.NewMockAPIClient(t)
	containers := newKindContainers(testClusterName)

	client.EXPECT().
		ContainerList(ctx, container.ListOptions{All: true}).
		Return(containers, nil)
	client.EXPECT().
		ContainerStart(mock.Anything, testClusterName+"-control-plane", container.StartOptions{}).
		Return(nil)
	client.EXPECT().
		ContainerStart(mock.Anything, testClusterName+"-worker", container.StartOptions{}).
		Return(nil)

	prov := docker.NewProvider(client, docker.LabelSchemeKind)

	err := prov.StartNodes(ctx, testClusterName)

	require.NoError(t, err)
}

func TestProvider_StopNodes_Success(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	client := dockerclient.NewMockAPIClient(t)
	containers := newKindContainers(testClusterName)

	client.EXPECT().
		ContainerList(ctx, container.ListOptions{All: true}).
		Return(containers, nil)
	client.EXPECT().
		ContainerStop(mock.Anything, testClusterName+"-control-plane", container.StopOptions{}).
		Return(nil)
	client.EXPECT().
		ContainerStop(mock.Anything, testClusterName+"-worker", container.StopOptions{}).
		Return(nil)

	prov := docker.NewProvider(client, docker.LabelSchemeKind)

	err := prov.StopNodes(ctx, testClusterName)

	require.NoError(t, err)
}

func TestProvider_DeleteNodes_NilClient(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	prov := docker.NewProvider(nil, docker.LabelSchemeKind)

	err := prov.DeleteNodes(ctx, testClusterName)

	require.Error(t, err)
	require.ErrorIs(t, err, provider.ErrProviderUnavailable)
}

func TestProvider_DeleteNodes_Success(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	client := dockerclient.NewMockAPIClient(t)
	containers := newKindContainers(testClusterName)

	client.EXPECT().
		ContainerList(ctx, container.ListOptions{All: true}).
		Return(containers, nil)
	client.EXPECT().
		ContainerRemove(ctx, "cp1", container.RemoveOptions{Force: true, RemoveVolumes: true}).
		Return(nil)
	client.EXPECT().
		ContainerRemove(ctx, "w1", container.RemoveOptions{Force: true, RemoveVolumes: true}).
		Return(nil)

	prov := docker.NewProvider(client, docker.LabelSchemeKind)

	err := prov.DeleteNodes(ctx, testClusterName)

	require.NoError(t, err)
}

func TestLabelSchemeConstants(t *testing.T) {
	t.Parallel()

	// Test that label scheme constants are distinct
	schemes := []docker.LabelScheme{
		docker.LabelSchemeKind,
		docker.LabelSchemeK3d,
		docker.LabelSchemeTalos,
		docker.LabelSchemeKWOK,
	}

	seen := make(map[docker.LabelScheme]bool)

	for _, scheme := range schemes {
		assert.NotEmpty(t, string(scheme))
		assert.False(t, seen[scheme], "duplicate label scheme: %s", scheme)

		seen[scheme] = true
	}
}

func TestLabelConstants(t *testing.T) {
	t.Parallel()

	// Talos labels
	assert.Equal(t, "talos.owned", docker.LabelTalosOwned)
	assert.Equal(t, "talos.cluster.name", docker.LabelTalosClusterName)
	assert.Equal(t, "talos.type", docker.LabelTalosType)

	// K3d labels
	assert.Equal(t, "k3d.cluster", docker.LabelK3dCluster)
	assert.Equal(t, "k3d.role", docker.LabelK3dRole)
}

func TestProvider_ListNodes_UnknownLabelScheme(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	client := dockerclient.NewMockAPIClient(t)
	prov := docker.NewProvider(client, docker.LabelScheme("unknown"))

	// For unknown scheme, listContainers will fail, not ContainerList
	// We need to test the error path

	nodes, err := prov.ListNodes(ctx, testClusterName)

	require.Error(t, err)
	require.ErrorIs(t, err, provider.ErrUnknownLabelScheme)
	assert.Nil(t, nodes)
}

func TestProvider_ListNodes_KWOK(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		clusterName string
	}{
		// Generic cluster name: containers are "kwok-test-cluster-*".
		{"generic-cluster", testClusterName},
		// KSail's default KWOK cluster name already starts with "kwok-".
		// kwokctl's config.ClusterName("kwok-default") returns "kwok-kwok-default",
		// so containers are named "kwok-kwok-default-*" (double-prefix is intentional).
		{"kwok-prefixed-name", "kwok-default"},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			ctx := context.Background()
			client := dockerclient.NewMockAPIClient(t)
			containers := newKWOKContainers(testCase.clusterName)

			client.EXPECT().
				ContainerList(ctx, container.ListOptions{All: true}).
				Return(containers, nil)

			prov := docker.NewProvider(client, docker.LabelSchemeKWOK)

			nodes, err := prov.ListNodes(ctx, testCase.clusterName)

			require.NoError(t, err)
			assert.ElementsMatch(t, []provider.NodeInfo{
				{
					Name:        "kwok-" + testCase.clusterName + "-etcd",
					ClusterName: testCase.clusterName,
					Role:        "etcd",
					State:       "running",
				},
				{
					Name:        "kwok-" + testCase.clusterName + "-kube-apiserver",
					ClusterName: testCase.clusterName, Role: "control-plane", State: "running",
				},
				{
					Name:        "kwok-" + testCase.clusterName + "-kwok-controller",
					ClusterName: testCase.clusterName, Role: "controller", State: "running",
				},
			}, nodes)
		})
	}
}

func TestProvider_ListAllClusters_KWOK(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	client := dockerclient.NewMockAPIClient(t)

	allContainers := []container.Summary{
		{ID: "1", Names: []string{"/kwok-cluster1-etcd"}},
		{ID: "2", Names: []string{"/kwok-cluster1-preview-kube-apiserver"}},
		{ID: "3", Names: []string{"/kwok-cluster2-kwok-controller"}},
		{ID: "4", Names: []string{"/other-etcd"}},
		{ID: "5", Names: []string{"/other-kwok-controller"}},
		{ID: "6", Names: []string{"/kwok-cluster3-etcd-backup"}},
		// KSail's default KWOK cluster is "kwok-default"; kwokctl's config.ClusterName("kwok-default")
		// returns "kwok-kwok-default", so Docker containers carry the double-prefix "kwok-kwok-default-*".
		// extractKWOKClusterName strips the kwokctl-added "kwok-" prefix, returning the correct
		// KSail cluster name "kwok-default" (strings.TrimPrefix only removes one occurrence).
		{
			ID:    "7",
			Names: []string{"/kwok-kwok-default-kwok-controller"},
		}, // double-prefix: default KSail KWOK cluster
	}

	client.EXPECT().
		ContainerList(ctx, container.ListOptions{All: true}).
		Return(allContainers, nil)

	prov := docker.NewProvider(client, docker.LabelSchemeKWOK)

	clusters, err := prov.ListAllClusters(ctx)

	require.NoError(t, err)
	assert.ElementsMatch(
		t,
		[]string{"cluster1", "cluster1-preview", "cluster2", "kwok-default"},
		clusters,
	)
}
