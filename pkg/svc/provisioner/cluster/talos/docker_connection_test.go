package talosprovisioner_test

import (
	"context"
	"crypto/tls"
	"net"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/devantler-tech/ksail/v7/pkg/client/docker"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provider"
	talosprovisioner "github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/talos"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/go-connections/nat"
	"github.com/siderolabs/talos/pkg/machinery/api/common"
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

func (r *nodeRecorder) Dmesg(
	_ *machine.DmesgRequest,
	stream grpc.ServerStreamingServer[common.Data],
) error {
	requestMetadata, _ := metadata.FromIncomingContext(stream.Context())
	r.nodes <- requestMetadata.Get("node")

	return nil
}

// startNodeRecorder serves a nodeRecorder on a local port and returns the port.
func startNodeRecorder(t *testing.T) (*nodeRecorder, string) {
	t.Helper()

	certificates := httptest.NewUnstartedServer(nil)
	certificates.StartTLS()
	t.Cleanup(certificates.Close)

	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)

	recorder := &nodeRecorder{nodes: make(chan []string, 2)}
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
func dockerProvisionerWithPorts(
	t *testing.T,
	ports nat.PortMap,
	talosconfigPath string,
) *talosprovisioner.Provisioner {
	t.Helper()

	client := docker.NewMockAPIClient(t)
	client.EXPECT().ContainerList(mock.Anything, mock.Anything).
		Return([]container.Summary{{ID: controlPlaneID}}, nil).Maybe()
	client.EXPECT().ContainerInspect(mock.Anything, controlPlaneID).
		Return(container.InspectResponse{
			NetworkSettings: &container.NetworkSettings{Ports: ports},
		}, nil).Maybe()

	return talosprovisioner.NewProvisioner(
		createTestTalosConfigs(t, "docker-ports"),
		talosprovisioner.NewOptions().WithTalosconfigPath(talosconfigPath),
	).WithDockerClient(client)
}

func publishedOn(containerPort nat.Port, hostPort string) nat.PortMap {
	return nat.PortMap{containerPort: {{HostIP: "127.0.0.1", HostPort: hostPort}}}
}

// The node's own address cannot be reached from macOS or Windows. The request has to go to
// the published port and name the node.
func TestDockerNodeIsReachedThroughThePublishedPort(t *testing.T) {
	t.Parallel()

	recorder, port := startNodeRecorder(t)
	provisioner := dockerProvisionerWithPorts(t, publishedOn("50000/tcp", port), "")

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

	// The Talos SDK upgrades every node through one client and names the node itself.
	_, err = client.Version(talosclient.WithNode(t.Context(), "10.5.0.4"))
	require.NoError(t, err)
	assert.Equal(t, []string{"10.5.0.4"}, <-recorder.nodes)

	for _, node := range []string{"10.5.0.4", unroutableNodeIP} {
		ctx := t.Context()
		if node != unroutableNodeIP {
			ctx = talosclient.WithNode(ctx, node)
		}

		streamCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()

		stream, err := client.Dmesg(streamCtx, false, false)
		require.NoError(t, err)

		_, err = stream.Recv()
		require.Error(t, err)
		require.NoError(t, streamCtx.Err(), "the stream did not end")

		select {
		case nodes := <-recorder.nodes:
			assert.Equal(t, []string{node}, nodes)
		case <-time.After(10 * time.Second):
			t.Fatalf("no stream reached the test server for %s", node)
		}
	}
}

func TestNodeIsReachedDirectlyWhenNoPortIsPublished(t *testing.T) {
	t.Parallel()

	for name, provisioner := range map[string]*talosprovisioner.Provisioner{
		"docker without a published port": dockerProvisionerWithPorts(t, nat.PortMap{}, ""),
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
			assert.Empty(t, provisioner.UpgradeKubernetesEndpointForTest(t.Context()))
		})
	}
}

func TestKubernetesUpgradeUsesThePublishedPort(t *testing.T) {
	t.Parallel()

	provisioner := dockerProvisionerWithPorts(t, publishedOn("6443/tcp", "44444"), "")

	assert.Equal(t, "127.0.0.1:44444", provisioner.UpgradeKubernetesEndpointForTest(t.Context()))
}

func TestKubernetesVersionEndpoints(t *testing.T) {
	t.Parallel()

	ports := publishedOn("6443/tcp", "44444")

	for name, test := range map[string]struct {
		ports     nat.PortMap
		nonDocker bool
		probeErr  error
		endpoints []string
		probes    []string
	}{
		"published port": {
			ports:     ports,
			endpoints: []string{"127.0.0.1:44444"},
		},
		"direct address reachable": {
			endpoints: []string{unroutableNodeIP + ":6443", ""},
			probes:    []string{unroutableNodeIP},
		},
		"direct address unreachable": {
			probeErr:  errEndpointProbeFailed,
			endpoints: []string{""},
			probes:    []string{unroutableNodeIP},
		},
		"non-Docker provider": {
			ports:     ports,
			nonDocker: true,
			endpoints: []string{""},
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			provisioner := dockerProvisionerWithPorts(t, test.ports, "")
			if test.nonDocker {
				provisioner.WithInfraProvider(provider.NewMockProvider())
			}

			var probes []string

			provisioner.WithAPIEndpointReachabilityCheckForTest(
				func(_ context.Context, address string, _ time.Duration) error {
					probes = append(probes, address)

					return test.probeErr
				},
			)

			assert.Equal(t, test.endpoints, provisioner.KubernetesVersionEndpointsForTest(
				t.Context(), unroutableNodeIP,
			))
			assert.Equal(t, test.probes, probes)
		})
	}
}

// Both ways to create a client, from the saved talosconfig and from memory, have to use the
// published port.
func TestTalosClientsUseThePublishedPort(t *testing.T) {
	t.Parallel()

	saved := filepath.Join(t.TempDir(), "talosconfig")
	require.NoError(t, createTestTalosConfigs(t, "docker-ports").Bundle().TalosConfig().Save(saved))

	for name, talosconfigPath := range map[string]string{"saved": saved, "in memory": ""} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			provisioner := dockerProvisionerWithPorts(
				t, publishedOn("50000/tcp", "55555"), talosconfigPath,
			)

			client, err := provisioner.CreateTalosClientForTest(t.Context(), unroutableNodeIP)
			require.NoError(t, err)

			defer client.Close() //nolint:errcheck

			assert.Equal(t, []string{"127.0.0.1:55555", unroutableNodeIP}, client.GetEndpoints())
		})
	}
}

// The published port belongs to the first control plane. On Linux the other nodes stay
// reachable while it is down.
func TestDockerNodeIsReachedDirectlyWhenThePublishedPortDoesNotAnswer(t *testing.T) {
	t.Parallel()

	recorder, port := startNodeRecorder(t)
	provisioner := dockerProvisionerWithPorts(t, publishedOn("50000/tcp", "1"), "")

	client, err := talosclient.New(t.Context(), append(
		provisioner.NodeConnectionOptionsForTest(t.Context(), unroutableNodeIP),
		//nolint:gosec // the test server has a self-signed certificate
		talosclient.WithTLSConfig(&tls.Config{InsecureSkipVerify: true}),
		talosclient.WithGRPCDialOptions(grpc.WithContextDialer(
			func(ctx context.Context, address string) (net.Conn, error) {
				if address == net.JoinHostPort(unroutableNodeIP, "50000") {
					address = net.JoinHostPort("127.0.0.1", port)
				}

				return (&net.Dialer{}).DialContext(ctx, "tcp", address)
			},
		)),
	)...)
	require.NoError(t, err)

	defer client.Close() //nolint:errcheck

	_, err = client.Version(t.Context())
	require.NoError(t, err)
	assert.Equal(t, []string{unroutableNodeIP}, <-recorder.nodes)
}
