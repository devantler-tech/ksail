package cluster_test

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/cli/cmd/cluster"
	"github.com/devantler-tech/ksail/v7/pkg/cli/setup/mirrorregistry"
	"github.com/devantler-tech/ksail/v7/pkg/cli/ui/confirm"
	dockerpkg "github.com/devantler-tech/ksail/v7/pkg/client/docker"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/clustererr"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/network"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

const (
	mirrorRegistryID        = "mirror-registry-id"
	mirrorRegistryName      = "my-cluster-docker.io"
	otherClusterRegistryID  = "other-cluster-registry-id"
	otherClusterRegistryRef = "other-cluster-docker.io"
	kindNetworkName         = "kind"
)

var errDockerBusy = errors.New("docker is busy")

// registryState is what Docker knows about one registry container.
type registryState struct {
	name      string
	owner     string // the cluster KSail labelled it for, if any
	connected bool
	removed   bool
	stuck     bool // Docker fails to remove it
}

// mirrorRegistryDocker is a Docker mock holding two mirror registries on the shared "kind"
// network: one of the Kind cluster "my-cluster" and one of another cluster. It remembers
// whether each registry is still attached and whether it was removed, as Docker would.
type mirrorRegistryDocker struct {
	mu         sync.Mutex
	registries map[string]*registryState
	order      []string
	nodes      []string // names of cluster nodes, seen only by a listing without filters
	network    string   // the network the registries are attached to
	// ownsNetwork says that KSail created the network.
	ownsNetwork bool
	client      *dockerpkg.MockAPIClient
	lists       int // how often the containers were listed
	failList    int // which of those listings fails, counted from 1
}

func newMirrorRegistryDocker(t *testing.T) *mirrorRegistryDocker {
	t.Helper()

	docker := &mirrorRegistryDocker{
		registries: map[string]*registryState{
			mirrorRegistryID:       {name: mirrorRegistryName, connected: true},
			otherClusterRegistryID: {name: otherClusterRegistryRef, connected: true},
		},
		order:   []string{mirrorRegistryID, otherClusterRegistryID},
		network: kindNetworkName,
		client:  dockerpkg.NewMockAPIClient(t),
	}

	docker.client.EXPECT().
		ContainerList(mock.Anything, mock.Anything).
		RunAndReturn(docker.listContainers).
		Maybe()
	docker.client.EXPECT().
		ContainerInspect(mock.Anything, mock.Anything).
		RunAndReturn(docker.inspectRegistry).
		Maybe()
	docker.client.EXPECT().
		NetworkDisconnect(mock.Anything, mock.Anything, mock.Anything, mock.Anything).
		RunAndReturn(docker.disconnectRegistry).
		Maybe()
	docker.client.EXPECT().
		ContainerStop(mock.Anything, mock.Anything, mock.Anything).
		Return(nil).
		Maybe()
	docker.client.EXPECT().
		ContainerRemove(mock.Anything, mock.Anything, mock.Anything).
		RunAndReturn(docker.removeRegistry).
		Maybe()
	docker.client.EXPECT().
		VolumeRemove(mock.Anything, mock.Anything, mock.Anything).
		Return(nil).
		Maybe()
	docker.client.EXPECT().
		NetworkList(mock.Anything, mock.Anything).
		RunAndReturn(docker.listNetworks).
		Maybe()
	docker.client.EXPECT().
		NetworkRemove(mock.Anything, mock.Anything).
		Return(nil).
		Maybe()
	docker.client.EXPECT().Close().Return(nil).Maybe()

	t.Cleanup(cluster.SetDockerClientInvokerForTests(
		func(_ *cobra.Command, operation func(dockerpkg.Client) error) error {
			return operation(docker.client)
		},
	))

	return docker
}

// listContainers lists every registry that has not been removed and that matches the request's
// name filters, so a lookup by name finds only that registry, as it would in Docker.
func (d *mirrorRegistryDocker) listContainers(
	_ context.Context,
	options container.ListOptions,
) ([]container.Summary, error) {
	d.mu.Lock()
	defer d.mu.Unlock()

	d.lists++
	if d.lists == d.failList {
		return nil, errDockerBusy
	}

	nameFilters := options.Filters.Get("name")
	summaries := make([]container.Summary, 0, len(d.order))

	for _, containerID := range d.order {
		registry := d.registries[containerID]
		if registry.removed || !matchesNameFilters("/"+registry.name, nameFilters) {
			continue
		}

		labels := map[string]string{dockerpkg.RegistryLabelKey: registry.name}
		if registry.owner != "" {
			labels[dockerpkg.RegistryClusterLabelKey] = registry.owner
		}

		summaries = append(summaries, container.Summary{
			ID:     containerID,
			Names:  []string{"/" + registry.name},
			Image:  dockerpkg.RegistryImageName,
			State:  container.StateRunning,
			Labels: labels,
		})
	}

	if options.Filters.Len() == 0 {
		for _, node := range d.nodes {
			summaries = append(summaries, container.Summary{ID: node, Names: []string{"/" + node}})
		}
	}

	return summaries, nil
}

// listNetworks lists the network when KSail created it, with the labels KSail puts on it.
func (d *mirrorRegistryDocker) listNetworks(
	context.Context,
	network.ListOptions,
) ([]network.Summary, error) {
	if !d.ownsNetwork {
		return []network.Summary{}, nil
	}

	return []network.Summary{{
		ID:   d.network + "-id",
		Name: d.network,
		Labels: map[string]string{
			"talos.owned":        "true",
			"talos.cluster.name": d.network,
		},
	}}, nil
}

// matchesNameFilters reports whether a container name matches any of Docker's name filters, each
// a regular expression matched against the name with its leading slash. No filter matches all.
func matchesNameFilters(name string, patterns []string) bool {
	if len(patterns) == 0 {
		return true
	}

	for _, pattern := range patterns {
		matched, err := regexp.MatchString(pattern, name)
		if err == nil && matched {
			return true
		}
	}

	return false
}

// inspectRegistry shows the registry on its network while it is attached.
func (d *mirrorRegistryDocker) inspectRegistry(
	_ context.Context,
	containerID string,
) (container.InspectResponse, error) {
	d.mu.Lock()
	defer d.mu.Unlock()

	registry := d.registries[containerID]

	networks := map[string]*network.EndpointSettings{}
	if registry.connected {
		networks[d.network] = &network.EndpointSettings{}
	}

	return container.InspectResponse{
		ContainerJSONBase: &container.ContainerJSONBase{
			ID:    containerID,
			Name:  "/" + registry.name,
			State: &container.State{Status: container.StateRunning, Running: true},
		},
		Config:          &container.Config{Labels: map[string]string{}},
		NetworkSettings: &container.NetworkSettings{Networks: networks},
	}, nil
}

// disconnectRegistry detaches the registry from the network.
func (d *mirrorRegistryDocker) disconnectRegistry(
	_ context.Context,
	_, containerID string,
	_ bool,
) error {
	d.mu.Lock()
	defer d.mu.Unlock()

	d.registries[containerID].connected = false

	return nil
}

// removeRegistry removes the registry container.
func (d *mirrorRegistryDocker) removeRegistry(
	_ context.Context,
	containerID string,
	_ container.RemoveOptions,
) error {
	d.mu.Lock()
	defer d.mu.Unlock()

	if d.registries[containerID].stuck {
		return errDockerBusy
	}

	d.registries[containerID].removed = true

	return nil
}

func (d *mirrorRegistryDocker) state(containerID string) (bool, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()

	return d.registries[containerID].connected, d.registries[containerID].removed
}

func runDelete(t *testing.T, args []string, stdin string) (string, error) {
	t.Helper()

	if stdin != "" {
		t.Cleanup(confirm.SetStdinReaderForTests(strings.NewReader(stdin)))
	}

	cmd := cluster.NewDeleteCmd()
	cmd.SetArgs(args)

	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetContext(context.Background())

	err := cmd.Execute()

	return out.String(), err
}

// requireOtherClusterRegistryKept checks that the other cluster's registry on the shared
// network is still attached and was not removed.
func requireOtherClusterRegistryKept(t *testing.T, docker *mirrorRegistryDocker, step string) {
	t.Helper()

	connected, removed := docker.state(otherClusterRegistryID)
	require.True(t, connected, "%s must leave another cluster's registry on the network", step)
	require.False(t, removed, "%s must not remove another cluster's registry", step)
}

// TestDelete_DeclinedThenForced_RemovesMirrorRegistries reproduces #8353: a delete that the
// user declined detached the cluster's mirror registries from its network before asking, so a
// later forced delete, which finds registries on that network, missed them and left them
// running. A declined delete must change nothing, the forced delete must remove them, and
// neither may touch another cluster's registry on the same network.
//
//nolint:paralleltest // Cannot use t.Parallel() with t.Chdir() and t.Setenv() in helper
func TestDelete_DeclinedThenForced_RemovesMirrorRegistries(t *testing.T) {
	// Registered first so it runs last, after the restores below (t.Cleanup is LIFO).
	t.Cleanup(setupContextBasedTest(t, "kind-my-cluster", true, nil))

	docker := newMirrorRegistryDocker(t)

	t.Cleanup(confirm.SetTTYCheckerForTests(func() bool { return true }))

	output, err := runDelete(t, nil, "no\n")
	require.ErrorIs(t, err, confirm.ErrDeletionCancelled)
	require.Contains(t, output, mirrorRegistryName, "the prompt lists the mirror registry")

	connected, removed := docker.state(mirrorRegistryID)
	require.True(t, connected, "a declined delete must leave the registry on the cluster network")
	require.False(t, removed, "a declined delete must not remove the registry")
	requireOtherClusterRegistryKept(t, docker, "a declined delete")

	output, err = runDelete(t, []string{"--force"}, "")
	require.NoError(t, err)
	require.Contains(t, output, "cluster deleted")
	require.Contains(
		t,
		output,
		"registries deleted",
		"the forced delete must say it removed the registries",
	)

	_, removed = docker.state(mirrorRegistryID)
	require.True(t, removed, "the forced delete must remove the mirror registry:\n%s", output)
	requireOtherClusterRegistryKept(t, docker, "the forced delete")
}

// TestDelete_AfterFailedDelete_RemovesMirrorRegistries reproduces #9235: a delete that failed had
// already taken the registries off the cluster's network, so the next delete did not find them.
//
//nolint:paralleltest // Cannot use t.Parallel() with t.Chdir() and t.Setenv() in helper
func TestDelete_AfterFailedDelete_RemovesMirrorRegistries(t *testing.T) {
	t.Cleanup(setupContextBasedTest(t, "kind-my-cluster", true, errDockerBusy))

	docker := newMirrorRegistryDocker(t)
	docker.registries[mirrorRegistryID].owner = "my-cluster"
	docker.registries[otherClusterRegistryID].owner = "other-cluster"

	_, err := runDelete(t, []string{"--force"}, "")
	require.ErrorIs(t, err, errDockerBusy)

	connected, removed := docker.state(mirrorRegistryID)
	require.False(t, connected, "the failed delete detached the registry")
	require.False(t, removed)

	t.Cleanup(cluster.SetProvisionerFactoryForTests(fakeDeleteFactory{existsResult: true}))

	// A cluster of another distribution with the same name is left: the registry may be its own.
	restoreList := cluster.ExportSetListDockerClusters(
		func(context.Context) (map[string]struct{}, bool) {
			return map[string]struct{}{"my-cluster": {}}, true
		},
	)
	output, err := runDelete(t, []string{"--force"}, "")

	restoreList()
	require.NoError(t, err)
	require.Contains(t, output, "kept registries")

	_, removed = docker.state(mirrorRegistryID)
	require.False(t, removed, "a cluster with the same name may use the registry:\n%s", output)

	t.Cleanup(cluster.ExportSetListDockerClusters(
		func(context.Context) (map[string]struct{}, bool) { return nil, true },
	))

	output, err = runDelete(t, []string{"--force"}, "")
	require.NoError(t, err)

	_, removed = docker.state(mirrorRegistryID)
	require.True(t, removed, "the next delete must remove the registry:\n%s", output)
	requireOtherClusterRegistryKept(t, docker, "the next delete")
}

// TestDelete_KWOKDetachesOnlyAfterPresenceCheck covers a KWOK cluster whose Docker containers
// outlive its visibility to the current user's provisioner.
//
//nolint:paralleltest // Cannot use t.Parallel() with t.Chdir() and t.Setenv() in helper
func TestDelete_KWOKDetachesOnlyAfterPresenceCheck(t *testing.T) {
	for _, testCase := range []struct {
		name      string
		exists    bool
		deleteErr error
		wantErr   error
	}{
		{name: "elsewhere", wantErr: clustererr.ErrClusterNotFound},
		{name: "visible to provisioner", exists: true, deleteErr: errDockerBusy, wantErr: errDockerBusy},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			t.Cleanup(setupContextBasedTest(t, "kwok-my-cluster", testCase.exists, testCase.deleteErr))
			t.Cleanup(cluster.ExportSetListDockerClusters(
				func(context.Context) (map[string]struct{}, bool) {
					return map[string]struct{}{"my-cluster": {}}, true
				},
			))

			docker := newMirrorRegistryDocker(t)
			docker.network = "kwok-my-cluster"
			docker.registries[mirrorRegistryID].owner = "my-cluster"
			docker.registries[otherClusterRegistryID].owner = "other-cluster"

			output, err := runDelete(t, []string{"--force"}, "")
			require.ErrorIs(t, err, testCase.wantErr)

			if !testCase.exists {
				require.Contains(t, output, "kept registries")
			}

			connected, removed := docker.state(mirrorRegistryID)
			require.Equal(t, !testCase.exists, connected, output)
			require.False(t, removed, output)
			requireOtherClusterRegistryKept(t, docker, "KWOK delete")
		})
	}
}

// TestDelete_MissingCluster_RemovesOnlyItsLeftovers covers a create that failed after its registry
// stage (#8360): no cluster exists, but its registries still run.
//
//nolint:paralleltest // Cannot use t.Parallel() with t.Chdir() and t.Setenv() in helper
func TestDelete_MissingCluster_RemovesOnlyItsLeftovers(t *testing.T) {
	testCases := []struct {
		name     string
		owner    string
		existing map[string]struct{}
		complete bool
		removed  bool
	}{
		{name: "labelled for the cluster", owner: "my-cluster", complete: true, removed: true},
		{name: "without a label", complete: true},
		{
			name:     "a cluster with that name exists after all",
			owner:    "my-cluster",
			existing: map[string]struct{}{"my-cluster": {}},
			complete: true,
		},
		{name: "Docker cannot list the clusters", owner: "my-cluster"},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Cleanup(setupContextBasedTest(t, "unrelated", false, nil))
			t.Cleanup(cluster.ExportSetListDockerClusters(
				func(context.Context) (map[string]struct{}, bool) {
					return testCase.existing, testCase.complete
				},
			))

			docker := newMirrorRegistryDocker(t)
			docker.registries[mirrorRegistryID].owner = testCase.owner
			docker.registries[otherClusterRegistryID].owner = "other-cluster"

			output, err := runDelete(t, []string{"--name", "my-cluster", "--force"}, "")
			if testCase.removed {
				require.NoError(t, err)
				require.Contains(t, output, "does not exist, but its registries do")
			} else {
				require.ErrorIs(t, err, clustererr.ErrClusterNotFound)
			}

			if testCase.owner != "" && !testCase.removed {
				require.Contains(t, output, "kept registries", "delete says what it left")
				require.Contains(t, output, mirrorRegistryName)
			}

			_, removed := docker.state(mirrorRegistryID)
			require.Equal(t, testCase.removed, removed, output)
			requireOtherClusterRegistryKept(t, docker, "delete")
		})
	}
}

// TestDelete_MissingCluster_ListsLeftoversBeforeAsking checks that the prompt names what a yes
// removes, and that a no keeps it.
//
//nolint:paralleltest // Cannot use t.Parallel() with t.Chdir() and t.Setenv() in helper
func TestDelete_MissingCluster_ListsLeftoversBeforeAsking(t *testing.T) {
	t.Cleanup(setupContextBasedTest(t, "unrelated", false, nil))

	docker := newMirrorRegistryDocker(t)
	docker.registries[mirrorRegistryID].owner = "my-cluster"

	t.Cleanup(confirm.SetTTYCheckerForTests(func() bool { return true }))

	output, err := runDelete(t, []string{"--name", "my-cluster"}, "no\n")
	require.ErrorIs(t, err, confirm.ErrDeletionCancelled)
	require.Contains(t, output, mirrorRegistryName)

	_, removed := docker.state(mirrorRegistryID)
	require.False(t, removed)
}

// TestDelete_MissingCluster_ReportsWhatDockerKept checks that delete does not report success while a
// leftover registry still runs.
//
//nolint:paralleltest // Cannot use t.Parallel() with t.Chdir() and t.Setenv() in helper
func TestDelete_MissingCluster_ReportsWhatDockerKept(t *testing.T) {
	t.Cleanup(setupContextBasedTest(t, "unrelated", false, nil))
	t.Cleanup(cluster.ExportSetListDockerClusters(
		func(context.Context) (map[string]struct{}, bool) { return nil, true },
	))

	docker := newMirrorRegistryDocker(t)
	docker.registries[mirrorRegistryID].owner = "my-cluster"
	docker.registries[mirrorRegistryID].stuck = true

	_, err := runDelete(t, []string{"--name", "my-cluster", "--force"}, "")
	require.ErrorIs(t, err, mirrorregistry.ErrRegistriesNotDeleted)
	require.ErrorContains(t, err, mirrorRegistryName)
}

// TestDiscoverDockerClusters_UnreachableDockerIsIncomplete checks that a Docker that does not answer
// never reads as "no clusters", because delete removes registries on that answer.
func TestDiscoverDockerClusters_UnreachableDockerIsIncomplete(t *testing.T) {
	t.Setenv("DOCKER_HOST", "unix:///no-docker/docker.sock")

	existing, complete := cluster.ExportDiscoverDockerClusters(context.Background())
	require.Empty(t, existing)
	require.False(t, complete)
}

// TestDelete_FailedLabelLookup_KeepsWhatTheNetworkShowed checks that the prompt still names the
// registries on the cluster's network when the second lookup, by label, fails.
//
//nolint:paralleltest // Cannot use t.Parallel() with t.Chdir() and t.Setenv() in helper
func TestDelete_FailedLabelLookup_KeepsWhatTheNetworkShowed(t *testing.T) {
	t.Cleanup(setupContextBasedTest(t, "kind-my-cluster", true, nil))

	docker := newMirrorRegistryDocker(t)
	docker.failList = 2

	t.Cleanup(confirm.SetTTYCheckerForTests(func() bool { return true }))

	output, err := runDelete(t, nil, "no\n")
	require.ErrorIs(t, err, confirm.ErrDeletionCancelled)
	require.Contains(t, output, "failed to discover registries", "the second lookup failed")
	require.Contains(t, output, mirrorRegistryName)
}

// TestDiscoverDockerClusters_FindsKWOKClustersOfAnotherUser checks KWOK containers outside the
// current user's KWOK folder, even when both cluster controllers are gone.
func TestDiscoverDockerClusters_FindsKWOKClustersOfAnotherUser(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(
		func(writer http.ResponseWriter, request *http.Request) {
			writer.Header().Set("Content-Type", "application/json")

			if !strings.HasSuffix(request.URL.Path, "/containers/json") {
				_, _ = writer.Write([]byte("{}"))

				return
			}

			// The other distributions ask for containers with their own labels, and there are none.
			if strings.Contains(request.URL.Query().Get("filters"), "label") {
				_, _ = writer.Write([]byte("[]"))

				return
			}

			_, _ = writer.Write(
				[]byte(`[
				  {"Id": "1", "Names": ["/kwok-of-another-user-kube-apiserver"]},
				  {"Id": "2", "Names": ["/kwok-of-another-user-preview-etcd"]}
				]`),
			)
		},
	))
	t.Cleanup(server.Close)
	t.Setenv("DOCKER_HOST", "tcp://"+server.Listener.Addr().String())

	existing, _ := cluster.ExportDiscoverDockerClusters(t.Context())
	require.Contains(t, existing, "of-another-user")
	require.Contains(t, existing, "of-another-user-preview")
	require.NotContains(t, existing, "of-another")
}
