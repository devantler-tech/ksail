package talosprovisioner_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/devantler-tech/ksail/v7/pkg/client/docker"
	configmanager "github.com/devantler-tech/ksail/v7/pkg/fsutil/configmanager"
	talosconfigmanager "github.com/devantler-tech/ksail/v7/pkg/fsutil/configmanager/talos"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/clusterupdate"
	talosprovisioner "github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/talos"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/network"
	"github.com/docker/docker/api/types/system"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

var errDockerDaemonUnavailable = errors.New("docker: connection refused")

//nolint:funlen // Keep the table-driven input, transport, and deletion assertions together.
func TestRemoveDockerNodes_ControlPlaneCleanupFailurePreservesContainers(t *testing.T) {
	t.Parallel()

	for _, testCase := range []struct {
		name    string
		address string
	}{
		{name: "missing address"},
		{name: "invalid address", address: "not-an-ip"},
		{name: "connection failure", address: "192.0.2.2"},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			mockClient := docker.NewMockAPIClient(t)
			mockClient.On("ContainerList", mock.Anything, mock.Anything).
				Return([]container.Summary{
					{ID: "cp-1", Names: []string{"/scale-cluster-control-plane-1"}},
					{
						ID: "cp-2", Names: []string{"/scale-cluster-control-plane-2"},
						NetworkSettings: &container.NetworkSettingsSummary{
							Networks: map[string]*network.EndpointSettings{
								"scale-cluster": {IPAddress: testCase.address},
							},
						},
					},
				}, nil)
			mockClient.On("ContainerInspect", mock.Anything, mock.Anything).
				Return(container.InspectResponse{}, nil).Maybe()
			mockClient.On("ContainerStop", mock.Anything, mock.Anything, mock.Anything).
				Return(nil).Maybe()
			mockClient.On("ContainerRemove", mock.Anything, mock.Anything, mock.Anything).
				Return(nil).Maybe()

			provisioner := newClientErrProvisioner(t).WithDockerClient(mockClient)

			var cleanupTargets []string

			if testCase.name != "connection failure" {
				provisioner.WithEtcdClientFactoryForTest(
					func(_ context.Context, target string) (talosprovisioner.EtcdMembershipClientForTest, error) {
						cleanupTargets = append(cleanupTargets, target)

						return &membershipClient{}, nil
					},
				)
			}

			result := clusterupdate.NewEmptyUpdateResult()
			err := provisioner.RemoveDockerNodesForTest(
				t.Context(), "scale-cluster", talosprovisioner.RoleControlPlane, 2, result,
			)

			require.Error(t, err)
			assert.Empty(t, result.AppliedChanges)
			assert.Len(t, result.FailedChanges, 1)
			assert.Empty(
				t,
				cleanupTargets,
				"invalid target must not fall back to a default endpoint",
			)
			mockClient.AssertNotCalled(
				t,
				"ContainerStop",
				mock.Anything,
				mock.Anything,
				mock.Anything,
			)
			mockClient.AssertNotCalled(
				t,
				"ContainerRemove",
				mock.Anything,
				mock.Anything,
				mock.Anything,
			)
		})
	}
}

// newScaleProvisioner builds a Provisioner wired with the given mock Docker client.
// TalosConfigs are generated fresh so every test has valid CP/worker configs.
func newScaleProvisioner(
	t *testing.T,
	mockClient *docker.MockAPIClient,
) *talosprovisioner.Provisioner {
	t.Helper()

	return newScaleProvisionerWithOptions(t, mockClient, talosprovisioner.NewOptions())
}

func newScaleProvisionerWithOptions(
	t *testing.T,
	mockClient *docker.MockAPIClient,
	options *talosprovisioner.Options,
) *talosprovisioner.Provisioner {
	t.Helper()

	configs := createTestTalosConfigs(t, "scale-cluster")

	return talosprovisioner.NewProvisioner(configs, options).
		WithDockerClient(mockClient).
		WithLogWriter(io.Discard).
		// Stub the post-create Talos API reachability wait: mock-created containers
		// get unroutable static IPs, so a real TCP dial would block until timeout.
		WithNodeReachabilityCheckForTest(func(context.Context, string) error { return nil })
}

// loadConfigs builds a TalosConfigs from a fresh temp directory.
func loadConfigs(t *testing.T) *talosconfigmanager.Configs {
	t.Helper()

	tempDir := t.TempDir()
	manager := talosconfigmanager.NewConfigManager(tempDir, "scale-cluster", "", "")
	configs, err := manager.Load(configmanager.LoadOptions{})
	require.NoError(t, err)

	return configs
}

// scaleDockerClient answers the lookups of one scale-up: the networks, the Docker
// host and the existing nodes with the image they run.
func scaleDockerClient(
	t *testing.T,
	networks map[string]string,
	nodes ...string,
) *docker.MockAPIClient {
	t.Helper()

	return scaleDockerClientWith(t, networks, func(*container.Summary) {}, nodes...)
}

// scaleDockerClientWith is scaleDockerClient with a change to every existing node.
func scaleDockerClientWith(
	t *testing.T,
	networks map[string]string,
	change func(node *container.Summary),
	nodes ...string,
) *docker.MockAPIClient {
	t.Helper()

	existing := make([]container.Summary, 0, len(nodes))
	for _, name := range nodes {
		index, err := strconv.Atoi(name[strings.LastIndexByte(name, '-')+1:])
		require.NoError(t, err)

		existing = append(existing, container.Summary{
			ID:    name,
			Names: []string{"/scale-cluster-" + name},
			Image: talosconfigmanager.DefaultTalosImage,
			NetworkSettings: &container.NetworkSettingsSummary{
				Networks: map[string]*network.EndpointSettings{
					"scale-cluster": {IPAddress: fmt.Sprintf("10.5.3.%d", index+1)},
				},
			},
		})
		change(&existing[len(existing)-1])
	}

	client := docker.NewMockAPIClient(t)
	expectNetworks(client, networks)
	client.EXPECT().
		Info(mock.Anything).
		Return(system.Info{KernelVersion: "6.15.0"}, nil).
		Maybe()
	client.EXPECT().
		ContainerList(mock.Anything, mock.Anything).
		Return(existing, nil).
		Twice()

	return client
}

func TestAddDockerNodes_ControlPlane_CreatesAllNodes(t *testing.T) {
	t.Parallel()

	mockClient := docker.NewMockAPIClient(t)
	expectNetworks(mockClient, nil)
	mockClient.EXPECT().
		Info(mock.Anything).
		Return(system.Info{KernelVersion: "6.15.0"}, nil).
		Maybe()

	// listDockerNodesByRole: no existing CP nodes
	mockClient.On("ContainerList", mock.Anything, mock.Anything).
		Return([]container.Summary{}, nil).Times(2)

	// Three parallel ContainerCreate calls (order not guaranteed)
	mockClient.On(
		"ContainerCreate",
		mock.Anything, mock.Anything, mock.Anything,
		mock.Anything, mock.Anything,
		mock.AnythingOfType("string"),
	).
		Return(container.CreateResponse{ID: "container-id"}, nil).
		Times(3)

	// Three ContainerStart calls
	mockClient.On("ContainerStart", mock.Anything, mock.Anything, mock.Anything).
		Return(nil).Times(3)

	_ = loadConfigs(t) // validates configs can be loaded

	provisioner := newScaleProvisioner(t, mockClient)
	result := clusterupdate.NewEmptyUpdateResult()

	err := provisioner.AddDockerNodesForTest(
		context.Background(),
		"scale-cluster",
		talosprovisioner.RoleControlPlane,
		3,
		result,
	)

	require.NoError(t, err)
	assert.Len(t, result.AppliedChanges, 3, "expected 3 applied changes")
	assert.Empty(t, result.FailedChanges, "expected no failed changes")
}

func dockerEtcdFixtureForNodes(t *testing.T, nodes []string) *dockerEtcdFixture {
	t.Helper()

	fixture := &dockerEtcdFixture{leader: 1}

	for i, name := range nodes {
		slot, err := strconv.Atoi(name[strings.LastIndexByte(name, '-')+1:])
		require.NoError(t, err)

		address := fmt.Sprintf("10.5.3.%d", slot+1)
		fixture.members = append(fixture.members, dockerEtcdTestMember(uint64(i+1), name, address))
	}

	return fixture
}

func TestAddDockerNodes_ControlPlane_ReclaimsMissingSlot(t *testing.T) {
	t.Parallel()

	for _, testCase := range []struct {
		name  string
		nodes []string
	}{
		{name: "creation names", nodes: []string{"control-plane-1", "control-plane-2"}},
		{name: "scale-up names", nodes: []string{"controlplane-1", "controlplane-2"}},
		{
			name:  "mixed names with a gap",
			nodes: []string{"control-plane-1", "controlplane-2", "control-plane-4"},
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			client := scaleDockerClient(
				t, map[string]string{"scale-cluster": "10.5.3.0/24"}, testCase.nodes...,
			)
			client.EXPECT().ContainerCreate(
				mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything,
			).
				Return(container.CreateResponse{ID: "replacement-id"}, nil).Once()
			client.EXPECT().
				ContainerStart(mock.Anything, "replacement-id", container.StartOptions{}).
				Return(nil).
				Once()

			fixture := dockerEtcdFixtureForNodes(t, testCase.nodes)
			result := clusterupdate.NewEmptyUpdateResult()
			provisioner := newScaleProvisioner(
				t,
				client,
			).WithDockerEtcdClientFactoryForTest(fixture.open)
			err := provisioner.AddDockerNodesForTest(
				t.Context(), "scale-cluster", talosprovisioner.RoleControlPlane, 1, result,
			)
			require.NoError(t, err)

			const replacementName = "scale-cluster-controlplane-3"

			client.AssertCalled(t, "ContainerCreate",
				mock.Anything, mock.Anything, mock.Anything,
				mock.MatchedBy(func(config *network.NetworkingConfig) bool {
					if config == nil {
						return false
					}

					endpoint := config.EndpointsConfig["scale-cluster"]

					return endpoint != nil && endpoint.IPAMConfig != nil &&
						endpoint.IPAMConfig.IPv4Address == "10.5.3.4"
				}),
				mock.Anything, replacementName,
			)
			require.Len(t, result.AppliedChanges, 1)
			assert.Equal(t, replacementName, result.AppliedChanges[0].NewValue)
			assert.Empty(t, result.FailedChanges)
		})
	}
}

func TestAddDockerNodes_Workers_CreatesAllNodes(t *testing.T) {
	t.Parallel()

	mockClient := docker.NewMockAPIClient(t)
	expectNetworks(mockClient, nil)
	mockClient.EXPECT().
		Info(mock.Anything).
		Return(system.Info{KernelVersion: "6.15.0"}, nil).
		Maybe()

	// 1 call for listDockerNodesByRole (existing workers) + 1 call for countDockerRole (CP count)
	mockClient.On("ContainerList", mock.Anything, mock.Anything).
		Return([]container.Summary{}, nil).Times(3)

	mockClient.On(
		"ContainerCreate",
		mock.Anything, mock.Anything, mock.Anything,
		mock.Anything, mock.Anything,
		mock.AnythingOfType("string"),
	).
		Return(container.CreateResponse{ID: "container-id"}, nil).
		Times(2)

	mockClient.On("ContainerStart", mock.Anything, mock.Anything, mock.Anything).
		Return(nil).Times(2)

	provisioner := newScaleProvisioner(t, mockClient)
	result := clusterupdate.NewEmptyUpdateResult()

	err := provisioner.AddDockerNodesForTest(
		context.Background(),
		"scale-cluster",
		talosprovisioner.RoleWorker,
		2,
		result,
	)

	require.NoError(t, err)
	assert.Len(t, result.AppliedChanges, 2, "expected 2 applied changes")
	assert.Empty(t, result.FailedChanges, "expected no failed changes")
}

func TestAddDockerNodes_ContainerCreateFails_ReturnsError(t *testing.T) {
	t.Parallel()

	mockClient := docker.NewMockAPIClient(t)
	expectNetworks(mockClient, nil)
	mockClient.EXPECT().
		Info(mock.Anything).
		Return(system.Info{KernelVersion: "6.15.0"}, nil).
		Maybe()

	// listDockerNodesByRole: no existing nodes
	mockClient.On("ContainerList", mock.Anything, mock.Anything).
		Return([]container.Summary{}, nil).Times(2)

	// An ID returned with a create error does not authorize removal.
	mockClient.On(
		"ContainerCreate",
		mock.Anything, mock.Anything, mock.Anything,
		mock.Anything, mock.Anything,
		mock.AnythingOfType("string"),
	).
		Return(container.CreateResponse{ID: "unconfirmed-id"}, errDockerDaemonUnavailable).
		Times(2)

	provisioner := newScaleProvisioner(t, mockClient)
	result := clusterupdate.NewEmptyUpdateResult()

	err := provisioner.AddDockerNodesForTest(
		context.Background(),
		"scale-cluster",
		talosprovisioner.RoleControlPlane,
		2,
		result,
	)

	require.ErrorIs(t, err, errDockerDaemonUnavailable)
	require.ErrorContains(t, err, "failed to create")
	assert.Len(t, result.FailedChanges, 2, "both failed changes should be recorded")
	assert.Empty(t, result.AppliedChanges, "no nodes should have been applied")
}

func TestAddDockerNodes_ContainerStartFails_CleansUp(t *testing.T) {
	t.Parallel()

	for _, testCase := range []struct {
		name       string
		cleanupErr error
	}{
		{name: "removal succeeds"},
		{name: "removal fails", cleanupErr: errDockerDaemonUnavailable},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()

			client := scaleDockerClient(t, nil)
			client.EXPECT().ContainerCreate(
				mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything,
			).
				Return(container.CreateResponse{ID: "created-id"}, nil).Once()
			client.EXPECT().ContainerStart(mock.Anything, "created-id", container.StartOptions{}).
				RunAndReturn(func(startCtx context.Context, _ string, _ container.StartOptions) error {
					cancel()

					return startCtx.Err()
				}).
				Once()

			var callerErr, cleanupContextErr error

			client.EXPECT().ContainerRemove(mock.Anything, "created-id", container.RemoveOptions{
				Force:         true,
				RemoveVolumes: true,
			}).Run(func(cleanupCtx context.Context, _ string, _ container.RemoveOptions) {
				callerErr = ctx.Err()
				cleanupContextErr = cleanupCtx.Err()

				deadline, bounded := cleanupCtx.Deadline()
				assert.True(t, bounded)
				assert.Positive(t, time.Until(deadline))
			}).Return(testCase.cleanupErr).Once()

			result := clusterupdate.NewEmptyUpdateResult()
			err := newScaleProvisioner(t, client).AddDockerNodesForTest(
				ctx, "scale-cluster", talosprovisioner.RoleControlPlane, 1, result,
			)
			require.ErrorIs(t, callerErr, context.Canceled)
			require.NoError(t, cleanupContextErr)
			require.ErrorIs(t, err, context.Canceled)
			require.ErrorContains(t, err, "failed to start container")

			if testCase.cleanupErr != nil {
				require.ErrorIs(t, err, testCase.cleanupErr)
			}

			assert.Empty(t, result.AppliedChanges)
			assert.Len(t, result.FailedChanges, 1)
		})
	}
}

func TestAddDockerNodes_ZeroCount_NoOp(t *testing.T) {
	t.Parallel()

	mockClient := docker.NewMockAPIClient(t)
	expectNetworks(mockClient, nil)
	mockClient.EXPECT().
		Info(mock.Anything).
		Return(system.Info{KernelVersion: "6.15.0"}, nil).
		Maybe()

	// listDockerNodesByRole: no existing nodes
	mockClient.On("ContainerList", mock.Anything, mock.Anything).
		Return([]container.Summary{}, nil).Times(2)

	provisioner := newScaleProvisioner(t, mockClient)
	result := clusterupdate.NewEmptyUpdateResult()

	err := provisioner.AddDockerNodesForTest(
		context.Background(),
		"scale-cluster",
		talosprovisioner.RoleControlPlane,
		0,
		result,
	)

	require.NoError(t, err)
	assert.Empty(t, result.AppliedChanges)
	assert.Empty(t, result.FailedChanges)
}

func TestAddDockerNodes_ListExistingFails_ReturnsError(t *testing.T) {
	t.Parallel()

	mockClient := docker.NewMockAPIClient(t)
	mockClient.EXPECT().
		Info(mock.Anything).
		Return(system.Info{KernelVersion: "6.15.0"}, nil).
		Maybe()

	// listDockerNodesByRole fails
	mockClient.On("ContainerList", mock.Anything, mock.Anything).
		Return([]container.Summary{}, errDockerDaemonUnavailable).Once()

	provisioner := newScaleProvisioner(t, mockClient)
	result := clusterupdate.NewEmptyUpdateResult()

	err := provisioner.AddDockerNodesForTest(
		context.Background(),
		"scale-cluster",
		talosprovisioner.RoleControlPlane,
		1,
		result,
	)

	require.Error(t, err)
	require.ErrorContains(t, err, "failed to list")
	assert.Empty(t, result.AppliedChanges)
}

// newReachabilityProvisioner builds a Provisioner that keeps the real (TCP-dial)
// node reachability check, so the wait behavior itself is exercised.
func newReachabilityProvisioner(t *testing.T) *talosprovisioner.Provisioner {
	t.Helper()

	return talosprovisioner.NewProvisioner(nil, talosprovisioner.NewOptions()).
		WithLogWriter(io.Discard)
}

func TestWaitForNewDockerNodesReachable_EmptyInput_NoOp(t *testing.T) {
	t.Parallel()

	provisioner := newReachabilityProvisioner(t)

	err := provisioner.WaitForNewDockerNodesReachableForTest(context.Background(), nil)

	require.NoError(t, err)
}

func TestWaitForNewDockerNodesReachable_CancelledContext_ReturnsError(t *testing.T) {
	t.Parallel()

	provisioner := newReachabilityProvisioner(t)

	// Cancel up front so the dial loop bails immediately instead of waiting for
	// the node to ever become reachable.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	err := provisioner.WaitForNewDockerNodesReachableForTest(ctx, []string{"10.255.255.1"})

	require.Error(t, err)
	require.ErrorContains(t, err, "10.255.255.1")
}

func TestRemoveDockerNodes_Workers_RemovesAll(t *testing.T) {
	t.Parallel()

	mockClient := docker.NewMockAPIClient(t)

	// listDockerNodesByRole: two existing worker nodes
	mockClient.On("ContainerList", mock.Anything, mock.Anything).
		Return([]container.Summary{
			{ID: "worker-1", Names: []string{"/scale-cluster-worker-1"}},
			{ID: "worker-2", Names: []string{"/scale-cluster-worker-2"}},
		}, nil).Once()

	// ContainerStop is best-effort (result ignored)
	mockClient.On("ContainerStop", mock.Anything, mock.Anything, mock.Anything).
		Return(nil).Times(2)

	// ContainerRemove succeeds for both workers
	mockClient.On("ContainerRemove", mock.Anything, mock.Anything, mock.Anything).
		Return(nil).Times(2)

	provisioner := newScaleProvisioner(t, mockClient)
	result := clusterupdate.NewEmptyUpdateResult()

	err := provisioner.RemoveDockerNodesForTest(
		context.Background(),
		"scale-cluster",
		talosprovisioner.RoleWorker,
		2,
		result,
	)

	require.NoError(t, err)
	assert.Len(t, result.AppliedChanges, 2, "expected 2 applied changes")
	assert.Empty(t, result.FailedChanges, "expected no failed changes")
}

func TestRemoveDockerNodes_Workers_ContainerRemoveFails_ReturnsError(t *testing.T) {
	t.Parallel()

	mockClient := docker.NewMockAPIClient(t)

	// listDockerNodesByRole: one existing worker node
	mockClient.On("ContainerList", mock.Anything, mock.Anything).
		Return([]container.Summary{
			{ID: "worker-1", Names: []string{"/scale-cluster-worker-1"}},
		}, nil).Once()

	// ContainerStop is best-effort
	mockClient.On("ContainerStop", mock.Anything, mock.Anything, mock.Anything).
		Return(nil).Once()

	// ContainerRemove fails
	mockClient.On("ContainerRemove", mock.Anything, mock.Anything, mock.Anything).
		Return(errDockerDaemonUnavailable).Once()

	provisioner := newScaleProvisioner(t, mockClient)
	result := clusterupdate.NewEmptyUpdateResult()

	err := provisioner.RemoveDockerNodesForTest(
		context.Background(),
		"scale-cluster",
		talosprovisioner.RoleWorker,
		1,
		result,
	)

	require.Error(t, err)
	require.ErrorContains(t, err, "failed to remove")
	assert.Len(t, result.FailedChanges, 1, "expected 1 failed change")
	assert.Empty(t, result.AppliedChanges, "no nodes should have been applied")
}

func TestRemoveDockerNodes_Workers_ZeroCount_NoOp(t *testing.T) {
	t.Parallel()

	mockClient := docker.NewMockAPIClient(t)

	// listDockerNodesByRole: one existing worker node
	mockClient.On("ContainerList", mock.Anything, mock.Anything).
		Return([]container.Summary{
			{ID: "worker-1", Names: []string{"/scale-cluster-worker-1"}},
		}, nil).Once()

	provisioner := newScaleProvisioner(t, mockClient)
	result := clusterupdate.NewEmptyUpdateResult()

	err := provisioner.RemoveDockerNodesForTest(
		context.Background(),
		"scale-cluster",
		talosprovisioner.RoleWorker,
		0,
		result,
	)

	require.NoError(t, err)
	assert.Empty(t, result.AppliedChanges)
	assert.Empty(t, result.FailedChanges)
}

func TestRemoveDockerNodes_Workers_ListFails_ReturnsError(t *testing.T) {
	t.Parallel()

	mockClient := docker.NewMockAPIClient(t)

	// listDockerNodesByRole fails
	mockClient.On("ContainerList", mock.Anything, mock.Anything).
		Return([]container.Summary{}, errDockerDaemonUnavailable).Once()

	provisioner := newScaleProvisioner(t, mockClient)
	result := clusterupdate.NewEmptyUpdateResult()

	err := provisioner.RemoveDockerNodesForTest(
		context.Background(),
		"scale-cluster",
		talosprovisioner.RoleWorker,
		1,
		result,
	)

	require.Error(t, err)
	require.ErrorContains(t, err, "listing existing")
	assert.Empty(t, result.AppliedChanges)
	assert.Empty(t, result.FailedChanges)
}
