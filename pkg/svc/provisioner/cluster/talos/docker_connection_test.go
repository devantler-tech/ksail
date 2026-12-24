package talosprovisioner_test

import (
	"context"
	"crypto/tls"
	"net"
	"net/http/httptest"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/client/docker"
	talosprovisioner "github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/talos"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/go-connections/nat"
	"github.com/siderolabs/talos/pkg/machinery/api/machine"
	talosclient "github.com/siderolabs/talos/pkg/machinery/client"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/metadata"
	"google.golang.org/protobuf/types/known/emptypb"
)

const (
	unroutableNodeIP = "10.5.0.3"
	controlPlaneID   = "control-plane-id"
)

// nodeRecorder is a Talos API that records which node each request names.
type nodeRecorder struct {
	machine.UnimplementedMachineServiceServer

	nodes chan []string
}

func (r *nodeRecorder) Version(
	ctx context.Context,
	_ *emptypb.Empty,
) (*machine.VersionResponse, error) {
	requestMetadata, _ := metadata.FromIncomingContext(ctx)
	r.nodes <- requestMetadata.Get("node")

	return &machine.VersionResponse{}, nil
}

// startNodeRecorder serves a nodeRecorder on a local port and returns the port.
func startNodeRecorder(t *testing.T) (*nodeRecorder, string) {
	t.Helper()

	certificates := httptest.NewUnstartedServer(nil)
	certificates.StartTLS()
	t.Cleanup(certificates.Close)

	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)

	recorder := &nodeRecorder{nodes: make(chan []string, 1)}
	server := grpc.NewServer(grpc.Creds(credentials.NewServerTLSFromCert(
		&certificates.TLS.Certificates[0],
	)))
	machine.RegisterMachineServiceServer(server, recorder)

	go func() { _ = server.Serve(listener) }()

	t.Cleanup(server.Stop)

	_, port, err := net.SplitHostPort(listener.Addr().String())
	require.NoError(t, err)

	return recorder, port
}

// dockerProvisionerWithPorts returns a provisioner whose control plane publishes ports.
func dockerProvisionerWithPorts(t *testing.T, ports nat.PortMap) *talosprovisioner.Provisioner {
	t.Helper()

	client := docker.NewMockAPIClient(t)
	client.EXPECT().ContainerList(mock.Anything, mock.Anything).
		Return([]container.Summary{{ID: controlPlaneID}}, nil).Maybe()
	client.EXPECT().ContainerInspect(mock.Anything, controlPlaneID).
		Return(container.InspectResponse{
			NetworkSettings: &container.NetworkSettings{Ports: ports},
		}, nil).Maybe()

	return talosprovisioner.NewProvisioner(nil,
		talosprovisioner.NewOptions()).WithDockerClient(client)
}

func publishedOn(containerPort nat.Port, hostPort string) nat.PortMap {
	return nat.PortMap{containerPort: {{HostIP: "127.0.0.1", HostPort: hostPort}}}
}

// The node's own address cannot be reached from macOS or Windows. The request has to go to
// the published port and name the node.
func TestDockerNodeIsReachedThroughThePublishedPort(t *testing.T) {
	t.Parallel()

	recorder, port := startNodeRecorder(t)
	provisioner := dockerProvisionerWithPorts(t, publishedOn("50000/tcp", port))

	client, err := talosclient.New(t.Context(), append(
		provisioner.NodeConnectionOptionsForTest(t.Context(), unroutableNodeIP),
		//nolint:gosec // the test server has a self-signed certificate
		talosclient.WithTLSConfig(&tls.Config{InsecureSkipVerify: true}),
	)...)
	require.NoError(t, err)

	defer client.Close() //nolint:errcheck

	_, err = client.Version(t.Context())
	require.NoError(t, err)
	assert.Equal(t, []string{unroutableNodeIP}, <-recorder.nodes)
}

func TestNodeIsReachedDirectlyWhenNoPortIsPublished(t *testing.T) {
	t.Parallel()

	for name, provisioner := range map[string]*talosprovisioner.Provisioner{
		"docker without a published port": dockerProvisionerWithPorts(t, nat.PortMap{}),
		"no docker client": talosprovisioner.NewProvisioner(
			nil, talosprovisioner.NewOptions(),
		),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			client, err := talosclient.New(t.Context(), append(
				provisioner.NodeConnectionOptionsForTest(t.Context(), unroutableNodeIP),
				talosclient.WithTLSConfig(&tls.Config{MinVersion: tls.VersionTLS12}),
			)...)
			require.NoError(t, err)

			defer client.Close() //nolint:errcheck

			assert.Equal(t, []string{unroutableNodeIP}, client.GetEndpoints())
			assert.Empty(t, provisioner.ForcedKubernetesEndpointForTest(t.Context()))
		})
	}
}

func TestKubernetesUpgradeUsesThePublishedPort(t *testing.T) {
	t.Parallel()

	provisioner := dockerProvisionerWithPorts(t, publishedOn("6443/tcp", "44444"))

	assert.Equal(t, "127.0.0.1:44444", provisioner.ForcedKubernetesEndpointForTest(t.Context()))
}
