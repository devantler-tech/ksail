package registry_test

import (
	"testing"

	docker "github.com/devantler-tech/ksail/v7/pkg/client/docker"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/registry"
	"github.com/docker/docker/api/types/network"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

const firstRange = "10.5.0.0/24"

func dockerNetwork(name string, subnets ...string) network.Summary {
	summary := network.Summary{Name: name}
	for _, subnet := range subnets {
		summary.IPAM.Config = append(summary.IPAM.Config, network.IPAMConfig{Subnet: subnet})
	}

	return summary
}

func TestResolveNetworkCIDR(t *testing.T) {
	t.Parallel()

	for name, test := range map[string]struct {
		networks []network.Summary
		want     string
	}{
		"nothing in the way": {
			networks: []network.Summary{dockerNetwork("bridge", "172.17.0.0/16"), dockerNetwork("host")},
			want:     firstRange,
		},
		"another cluster has the first range": {
			networks: []network.Summary{dockerNetwork("one", firstRange)},
			want:     "10.5.1.0/24",
		},
		"a gap between two clusters": {
			networks: []network.Summary{
				dockerNetwork("three", "10.5.2.0/24"), dockerNetwork("one", firstRange),
			},
			want: "10.5.1.0/24",
		},
		"a larger network covers the first ranges": {
			networks: []network.Summary{dockerNetwork("wide", "10.5.0.0/22")},
			want:     "10.5.4.0/24",
		},
		"the cluster's own network keeps its range": {
			networks: []network.Summary{
				dockerNetwork("one", firstRange), dockerNetwork("mine", "fd00::/64", "10.5.7.0/24"),
			},
			want: "10.5.7.0/24",
		},
		"a network whose name only contains the cluster's": {
			networks: []network.Summary{dockerNetwork("mine-too", firstRange)},
			want:     "10.5.1.0/24",
		},
		"an unreadable and an IPv6 range": {
			networks: []network.Summary{dockerNetwork("odd", "nonsense", "fd00::/64")},
			want:     firstRange,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			client := docker.NewMockAPIClient(t)
			client.EXPECT().NetworkList(mock.Anything, mock.Anything).Return(test.networks, nil)

			cidr, err := registry.ResolveNetworkCIDR(t.Context(), client, "mine", firstRange)

			require.NoError(t, err)
			assert.Equal(t, test.want, cidr)
		})
	}
}

func TestResolveNetworkCIDRSaysWhatToDoWhenNoRangeIsFree(t *testing.T) {
	t.Parallel()

	client := docker.NewMockAPIClient(t)
	client.EXPECT().NetworkList(mock.Anything, mock.Anything).
		Return([]network.Summary{dockerNetwork("wide", "10.0.0.0/8")}, nil)

	_, err := registry.ResolveNetworkCIDR(t.Context(), client, "mine", firstRange)

	require.ErrorIs(t, err, registry.ErrNoFreeNetworkRange)
	assert.ErrorContains(t, err, "docker network ls")
}

func TestResolveNetworkCIDRReportsDockerErrors(t *testing.T) {
	t.Parallel()

	client := docker.NewMockAPIClient(t)
	client.EXPECT().NetworkList(mock.Anything, mock.Anything).Return(nil, errNetworkBoom)

	_, err := registry.ResolveNetworkCIDR(t.Context(), client, "mine", firstRange)

	require.ErrorIs(t, err, errNetworkBoom)
}

func TestResolveNetworkCIDRRejectsAnUnusableFirstRange(t *testing.T) {
	t.Parallel()

	for _, first := range []string{"", "10.5.0.0/16", "fd00::/24"} {
		client := docker.NewMockAPIClient(t)
		client.EXPECT().NetworkList(mock.Anything, mock.Anything).Return(nil, nil)

		_, err := registry.ResolveNetworkCIDR(t.Context(), client, "mine", first)

		require.Error(t, err, first)
	}
}
