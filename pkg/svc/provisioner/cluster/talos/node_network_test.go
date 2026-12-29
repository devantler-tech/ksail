package talosprovisioner_test

import (
	"context"
	"io"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/client/docker"
	talosconfigmanager "github.com/devantler-tech/ksail/v7/pkg/fsutil/configmanager/talos"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/clusterupdate"
	talosprovisioner "github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/talos"
	"github.com/docker/docker/api/types"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/image"
	"github.com/docker/docker/api/types/network"
	"github.com/docker/docker/api/types/system"
	"github.com/siderolabs/talos/pkg/provision"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

// expectNetworks lets the client list the given Docker networks, by name and range.
func expectNetworks(client *docker.MockAPIClient, ranges map[string]string) {
	networks := make([]network.Summary, 0, len(ranges))
	for name, subnet := range ranges {
		networks = append(networks, network.Summary{
			Name: name,
			IPAM: network.IPAM{Config: []network.IPAMConfig{{Subnet: subnet}}},
		})
	}

	client.EXPECT().NetworkList(mock.Anything, mock.Anything).Return(networks, nil)
}

// The nodes, the network and the endpoint in the machine configs all have to follow the range,
// because a node that is told another cluster's address never becomes ready.
func TestCreateGivesASecondClusterItsOwnRange(t *testing.T) {
	t.Parallel()

	client := docker.NewMockAPIClient(t)
	client.EXPECT().Ping(mock.Anything).Return(types.Ping{}, nil)
	client.EXPECT().Info(mock.Anything).Return(system.Info{KernelVersion: "6.15.0"}, nil)
	client.EXPECT().ContainerList(mock.Anything, mock.Anything).Return(nil, nil)
	client.EXPECT().ImageInspect(mock.Anything, mock.Anything).
		Return(image.InspectResponse{}, nil)
	expectNetworks(client, map[string]string{"first": talosconfigmanager.DefaultNetworkCIDR})

	created := NewMockCluster()
	created.On("Info").Return(provision.ClusterInfo{ClusterName: "second"})

	sdk := NewMockProvisioner()
	sdk.On("Create", mock.Anything, mock.MatchedBy(func(request provision.ClusterRequest) bool {
		node := request.Nodes[0]

		return request.Network.CIDRs[0].String() == "10.5.1.0/24" &&
			request.Network.GatewayAddrs[0].String() == "10.5.1.1" &&
			node.IPs[0].String() == "10.5.1.2" &&
			node.Config.K8sClusterConfig().ClusterEndpoint().Hostname() == "10.5.1.2"
	}), mock.Anything).Return(created, nil)
	sdk.On("Close").Return(nil)

	err := talosprovisioner.NewProvisioner(createTestTalosConfigs(t, "second"), nil).
		WithDockerClient(client).
		WithProvisionerFactory(func(context.Context) (provision.Provisioner, error) {
			return sdk, nil
		}).
		WithLogWriter(io.Discard).
		WithKernelModuleLoaderForTest(noopKernelModuleLoader).
		Create(t.Context(), "second")

	require.NoError(t, err)
	sdk.AssertExpectations(t)
}

func TestAnAddedNodeGetsAnAddressInItsClustersRange(t *testing.T) {
	t.Parallel()

	client := docker.NewMockAPIClient(t)
	client.EXPECT().Info(mock.Anything).
		Return(system.Info{KernelVersion: "6.15.0"}, nil).Maybe()
	client.EXPECT().ContainerList(mock.Anything, mock.Anything).Return(nil, nil)
	expectNetworks(client, map[string]string{
		"first": talosconfigmanager.DefaultNetworkCIDR, "scale-cluster": "10.5.3.0/24",
	})
	client.EXPECT().ContainerCreate(
		mock.Anything, mock.Anything, mock.Anything,
		mock.MatchedBy(func(config *network.NetworkingConfig) bool {
			return config.EndpointsConfig["scale-cluster"].IPAMConfig.IPv4Address == "10.5.3.2"
		}),
		mock.Anything, mock.Anything,
	).Return(container.CreateResponse{ID: "added"}, nil).Once()
	client.EXPECT().ContainerStart(mock.Anything, mock.Anything, mock.Anything).Return(nil)

	err := newScaleProvisioner(t, client).AddDockerNodesForTest(
		t.Context(), "scale-cluster", talosprovisioner.RoleControlPlane, 1,
		clusterupdate.NewEmptyUpdateResult(),
	)

	require.NoError(t, err)
}
