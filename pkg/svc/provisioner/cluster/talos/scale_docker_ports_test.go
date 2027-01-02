package talosprovisioner_test

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/client/docker"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/clusterupdate"
	talosprovisioner "github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/talos"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/network"
	"github.com/docker/go-connections/nat"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

// createdControlPlane replaces a lost control plane of a three-node cluster and returns the
// ports that the new container publishes. Each survivor has the given state and ports.
func createdControlPlane(
	t *testing.T,
	state string,
	survivorPorts []container.Port,
	talosServer, kubernetesServer string,
) nat.PortMap {
	t.Helper()

	nodes := []string{"control-plane-2", "control-plane-3"}
	client := scaleDockerClientWith(
		t, map[string]string{"scale-cluster": "10.5.3.0/24"},
		func(node *container.Summary) { node.State, node.Ports = state, survivorPorts },
		nodes...,
	)

	var (
		bindings nat.PortMap
		exposed  nat.PortSet
	)

	client.EXPECT().ContainerCreate(
		mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything,
		"scale-cluster-controlplane-1",
	).
		Run(func(
			_ context.Context, config *container.Config, host *container.HostConfig,
			_ *network.NetworkingConfig, _ *ocispec.Platform, _ string,
		) {
			bindings, exposed = host.PortBindings, config.ExposedPorts
		}).
		Return(container.CreateResponse{ID: "replacement-id"}, nil).Once()
	client.EXPECT().
		ContainerStart(mock.Anything, "replacement-id", container.StartOptions{}).
		Return(nil).Once()

	talosconfig := filepath.Join(t.TempDir(), "talosconfig")
	require.NoError(t, os.WriteFile(talosconfig, []byte(
		"context: scale-cluster\ncontexts:\n  scale-cluster:\n    endpoints:\n      - "+talosServer+"\n",
	), 0o600))

	provisioner := newScaleProvisionerWithOptions(t, client, talosprovisioner.NewOptions().
		WithTalosconfigPath(talosconfig).
		WithExtraPortMappings([]string{"127.0.0.1:8080:30080/tcp"})).
		WithDockerEtcdClientFactoryForTest(dockerEtcdFixtureForNodes(t, nodes).open)
	provisioner.KeepDockerAPIServer(kubernetesServer)

	require.NoError(t, provisioner.AddDockerNodesForTest(
		t.Context(), "scale-cluster", talosprovisioner.RoleControlPlane, 1,
		clusterupdate.NewEmptyUpdateResult(),
	))

	assert.Len(t, exposed, len(bindings))

	return bindings
}

// freePort returns a port of the computer that nothing uses.
func freePort(t *testing.T) string {
	t.Helper()

	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	require.NoError(t, listener.Close())

	_, port, err := net.SplitHostPort(listener.Addr().String())
	require.NoError(t, err)

	return port
}

func TestReplacedDockerControlPlaneKeepsThePublishedPorts(t *testing.T) {
	t.Parallel()

	talosPort, kubernetesPort := freePort(t), freePort(t)
	ports := createdControlPlane(t, container.StateRunning, nil,
		"127.0.0.1:"+talosPort, "https://127.0.0.1:"+kubernetesPort)

	require.Len(t, ports, 3)
	assert.Equal(t, talosPort, ports["50000/tcp"][0].HostPort)
	assert.Equal(t, kubernetesPort, ports["6443/tcp"][0].HostPort)
	assert.Equal(t, "8080", ports["30080/tcp"][0].HostPort)
}

func TestReplacedDockerControlPlaneLetsDockerPickAPortItCannotKeep(t *testing.T) {
	t.Parallel()

	busy, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = busy.Close() })

	ports := createdControlPlane(t, container.StateRunning, nil,
		"10.5.3.2", "https://"+busy.Addr().String())

	require.Len(t, ports, 3)
	assert.Empty(t, ports["50000/tcp"][0].HostPort)
	assert.Empty(t, ports["6443/tcp"][0].HostPort)
}

func TestAddedDockerControlPlanePublishesNothingBesideAnother(t *testing.T) {
	t.Parallel()

	published := []container.Port{{PrivatePort: 6443, PublicPort: 43689}}

	assert.Empty(t, createdControlPlane(
		t, container.StateRunning, published, "127.0.0.1:1", "https://127.0.0.1:1",
	))
	// A stopped control plane takes its ports back when it starts.
	assert.Empty(t, createdControlPlane(
		t, container.StateExited, nil, "127.0.0.1:1", "https://127.0.0.1:1",
	))
}

func TestPublishedPortIsFoundOnAnyControlPlane(t *testing.T) {
	t.Parallel()

	client := docker.NewMockAPIClient(t)
	client.EXPECT().ContainerList(mock.Anything, mock.Anything).Return([]container.Summary{
		{ID: "survivor", Names: []string{"/demo-control-plane-2"}},
		{ID: "replacement", Names: []string{"/demo-controlplane-1"}},
	}, nil)
	client.EXPECT().ContainerInspect(mock.Anything, "survivor").Return(container.InspectResponse{
		NetworkSettings: &container.NetworkSettings{},
	}, nil)
	client.EXPECT().ContainerInspect(mock.Anything, "replacement").Return(container.InspectResponse{
		NetworkSettings: &container.NetworkSettings{Ports: publishedOn("6443/tcp", "43689")},
	}, nil)

	endpoint, err := talosprovisioner.NewProvisioner(createTestTalosConfigs(t, "demo"), nil).
		WithDockerClient(client).GetMappedK8sAPIEndpointForTest(t.Context(), "demo")
	require.NoError(t, err)
	assert.Equal(t, "127.0.0.1:43689", endpoint)
}
