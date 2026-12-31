package registry_test

import (
	"bytes"
	"context"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/client/docker"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/registry"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/network"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

const (
	ownedNetworkID   = "owned-network-id"
	ownedNetworkName = "k3d-demo"
)

// ownedNetworkSummary is the network EnsureNetwork creates for the K3s cluster "demo".
func ownedNetworkSummary() network.Summary {
	return network.Summary{
		ID:   ownedNetworkID,
		Name: ownedNetworkName,
		Labels: map[string]string{
			"talos.owned":        "true",
			"talos.cluster.name": ownedNetworkName,
		},
	}
}

func TestRemoveOwnedNetwork_Unused_RemovesIt(t *testing.T) {
	t.Parallel()

	mockClient := docker.NewMockAPIClient(t)
	ctx := context.Background()

	mockClient.EXPECT().
		NetworkList(ctx, mock.Anything).
		Return([]network.Summary{ownedNetworkSummary()}, nil).
		Once()

	var listed container.ListOptions

	mockClient.EXPECT().
		ContainerList(ctx, mock.Anything).
		Run(func(_ context.Context, options container.ListOptions) { listed = options }).
		Return(nil, nil).
		Once()
	mockClient.EXPECT().NetworkRemove(ctx, ownedNetworkID).Return(nil).Once()

	var out bytes.Buffer

	err := registry.RemoveOwnedNetwork(ctx, mockClient, ownedNetworkName, &out)
	require.NoError(t, err)

	assert.True(t, listed.All, "stopped containers must count as users of the network")
	assert.ElementsMatch(
		t,
		[]string{ownedNetworkID, ownedNetworkName},
		listed.Filters.Get("network"),
		"a container that never started is only found by the network's name",
	)
	assert.Contains(t, out.String(), "deleting network 'k3d-demo'")
}

// The mock fails the test on any call it does not expect, so NetworkRemove is never made here.
func TestRemoveOwnedNetwork_StillUsed_KeepsItAndNamesTheContainers(t *testing.T) {
	t.Parallel()

	mockClient := docker.NewMockAPIClient(t)
	ctx := context.Background()

	mockClient.EXPECT().
		NetworkList(ctx, mock.Anything).
		Return([]network.Summary{ownedNetworkSummary()}, nil).
		Once()
	mockClient.EXPECT().
		ContainerList(ctx, mock.Anything).
		Return([]container.Summary{
			{ID: "a", Names: []string{"/my-database"}, State: container.StateRunning},
			{ID: "nameless", State: container.StateExited},
		}, nil).
		Once()

	var out bytes.Buffer

	err := registry.RemoveOwnedNetwork(ctx, mockClient, ownedNetworkName, &out)
	require.NoError(t, err)

	assert.Contains(
		t,
		out.String(),
		"kept network 'k3d-demo': still used by my-database, nameless",
	)
}

func TestRemoveOwnedNetwork_NotCreatedByKSail_LeavesItAlone(t *testing.T) {
	t.Parallel()

	unlabelled := ownedNetworkSummary()
	unlabelled.Labels = nil

	madeByK3d := ownedNetworkSummary()
	madeByK3d.Labels = map[string]string{"app": "k3d"}

	labelledForAnother := ownedNetworkSummary()
	labelledForAnother.Labels["talos.cluster.name"] = "another"

	// Docker's name filter matches parts of a name, so it also returns "k3d-demo-two".
	longerName := ownedNetworkSummary()
	longerName.Name = "k3d-demo-two"
	longerName.Labels["talos.cluster.name"] = "k3d-demo-two"

	tests := map[string][]network.Summary{
		"no network":                  nil,
		"no labels":                   {unlabelled},
		"created by k3d":              {madeByK3d},
		"labelled for another name":   {labelledForAnother},
		"another cluster's long name": {longerName},
	}

	for name, networks := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			mockClient := docker.NewMockAPIClient(t)
			ctx := context.Background()

			mockClient.EXPECT().NetworkList(ctx, mock.Anything).Return(networks, nil).Once()

			var out bytes.Buffer

			err := registry.RemoveOwnedNetwork(ctx, mockClient, ownedNetworkName, &out)
			require.NoError(t, err)
			assert.Empty(t, out.String())
		})
	}
}

func TestRemoveOwnedNetwork_ReportsDockerErrors(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	tests := map[string]func(*docker.MockAPIClient){
		"listing networks": func(client *docker.MockAPIClient) {
			client.EXPECT().NetworkList(ctx, mock.Anything).Return(nil, errNetworkBoom).Once()
		},
		"listing containers": func(client *docker.MockAPIClient) {
			client.EXPECT().
				NetworkList(ctx, mock.Anything).
				Return([]network.Summary{ownedNetworkSummary()}, nil).
				Once()
			client.EXPECT().ContainerList(ctx, mock.Anything).Return(nil, errNetworkBoom).Once()
		},
		"removing the network": func(client *docker.MockAPIClient) {
			client.EXPECT().
				NetworkList(ctx, mock.Anything).
				Return([]network.Summary{ownedNetworkSummary()}, nil).
				Once()
			client.EXPECT().ContainerList(ctx, mock.Anything).Return(nil, nil).Once()
			client.EXPECT().NetworkRemove(ctx, ownedNetworkID).Return(errNetworkBoom).Once()
		},
	}

	for name, expect := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			mockClient := docker.NewMockAPIClient(t)
			expect(mockClient)

			err := registry.RemoveOwnedNetwork(
				ctx, mockClient, ownedNetworkName, &bytes.Buffer{},
			)
			require.ErrorIs(t, err, errNetworkBoom)
		})
	}
}
