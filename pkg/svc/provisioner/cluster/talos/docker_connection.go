package talosprovisioner

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"strconv"

	"github.com/siderolabs/go-retry/retry"
	"github.com/siderolabs/talos/pkg/cluster"
	talosclient "github.com/siderolabs/talos/pkg/machinery/client"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
)

// nodeConnectionOptions returns the client options that reach the Talos API of a node.
//
// The own address of a Docker node only answers on Linux: on macOS and Windows it exists inside
// Docker's virtual machine. So the client also gets the port that Docker publishes for the first
// control plane, which forwards each request to the named node. It uses the addresses that answer.
func (p *Provisioner) nodeConnectionOptions(
	ctx context.Context,
	nodeIP string,
) []talosclient.OptionFunc {
	direct := []talosclient.OptionFunc{talosclient.WithEndpoints(nodeIP)}

	// An address with a port is already a published endpoint.
	_, err := netip.ParseAddr(nodeIP)
	if err != nil || !p.isDockerProvider() || p.dockerClient == nil {
		return direct
	}

	endpoint, err := p.getMappedTalosAPIEndpoint(ctx, p.resolveClusterName(""))
	if err != nil {
		return direct
	}

	return []talosclient.OptionFunc{
		talosclient.WithEndpoints(endpoint, nodeIP),
		talosclient.WithGRPCDialOptions(
			grpc.WithChainUnaryInterceptor(func(
				ctx context.Context, method string, req, reply any,
				conn *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption,
			) error {
				return invoker(withDefaultNode(ctx, nodeIP), method, req, reply, conn, opts...)
			}),
			grpc.WithChainStreamInterceptor(func(
				ctx context.Context, desc *grpc.StreamDesc, conn *grpc.ClientConn,
				method string, streamer grpc.Streamer, opts ...grpc.CallOption,
			) (grpc.ClientStream, error) {
				return streamer(withDefaultNode(ctx, nodeIP), desc, conn, method, opts...)
			}),
		),
	}
}

// withDefaultNode names the node a request is for, unless the caller already did: the Talos
// SDK upgrades every node of a cluster through one client.
func withDefaultNode(ctx context.Context, nodeIP string) context.Context {
	outgoing, _ := metadata.FromOutgoingContext(ctx)
	if len(outgoing.Get("node")) > 0 || len(outgoing.Get("nodes")) > 0 {
		return ctx
	}

	return talosclient.WithNode(ctx, nodeIP)
}

// waitForNodeTalosAPI waits until a node answers a Talos API request.
func (p *Provisioner) waitForNodeTalosAPI(ctx context.Context, nodeIP string) error {
	err := retry.Constant(talosAPIWaitTimeout, retry.WithUnits(retryInterval)).
		RetryWithContext(ctx, func(ctx context.Context) error {
			client, clientErr := p.createTalosClient(ctx, nodeIP)
			if clientErr != nil {
				return clientErr
			}

			defer client.Close() //nolint:errcheck

			_, versionErr := client.Version(ctx)
			if versionErr != nil {
				return retry.ExpectedError(versionErr)
			}

			return nil
		})
	if err != nil {
		return fmt.Errorf("waiting for the Talos API of %s: %w", nodeIP, err)
	}

	return nil
}

// newUpgradeKubernetesClient returns the Kubernetes client of the Talos upgrade SDK.
// An empty endpoint leaves the address in the cluster's own kubeconfig in place.
func (p *Provisioner) newUpgradeKubernetesClient(
	clientProvider cluster.ClientProvider,
	endpoint string,
) *cluster.KubernetesClient {
	return &cluster.KubernetesClient{
		ClientProvider: clientProvider,
		ForceEndpoint:  endpoint,
	}
}

// forcedKubernetesEndpoint returns the published Kubernetes API address of a Docker
// cluster, for the same reason as nodeConnectionOptions. It is empty for other providers,
// which leaves the address in the cluster's own kubeconfig in place.
func (p *Provisioner) forcedKubernetesEndpoint(ctx context.Context) string {
	if !p.isDockerProvider() || p.dockerClient == nil {
		return ""
	}

	endpoint, err := p.getMappedK8sAPIEndpoint(ctx, p.resolveClusterName(""))
	if err != nil {
		return ""
	}

	return endpoint
}

// kubernetesVersionEndpoints picks an alternate address for an authenticated version read.
// After a Docker control plane with the published port is removed, a reachable surviving
// node can answer directly. Keep the cluster's kubeconfig as a fallback.
func (p *Provisioner) kubernetesVersionEndpoints(ctx context.Context, nodeIP string) []string {
	endpoint := p.kubernetesEndpoint(ctx)
	if endpoint != "" || !p.isDockerProvider() || p.dockerClient == nil {
		return []string{endpoint}
	}

	if direct := p.reachableDockerKubernetesEndpoint(ctx, nodeIP); direct != "" {
		return []string{direct, endpoint}
	}

	return []string{endpoint}
}

func (p *Provisioner) reachableDockerKubernetesEndpoint(ctx context.Context, nodeIP string) string {
	_, err := netip.ParseAddr(nodeIP)
	if err != nil ||
		p.apiEndpointReachabilityCheck(ctx, nodeIP, kubernetesEndpointProbeTimeout) != nil {
		return ""
	}

	return net.JoinHostPort(nodeIP, strconv.Itoa(kubernetesAPIPort))
}

// DockerRecoveryEndpoints finds reachable Kubernetes endpoints on the cluster's Docker
// control planes. The caller must verify them with the managed kubeconfig before use.
func (p *Provisioner) DockerRecoveryEndpoints(
	ctx context.Context,
	clusterName string,
) ([]string, error) {
	nodes, err := p.getNodesByRole(ctx, clusterName)
	if err != nil {
		return nil, fmt.Errorf("list control planes for Docker recovery: %w", err)
	}

	var endpoints []string

	for _, node := range nodes {
		if node.Role != RoleControlPlane {
			continue
		}

		if endpoint := p.reachableDockerKubernetesEndpoint(ctx, node.IP); endpoint != "" {
			endpoints = append(endpoints, "https://"+endpoint)
		}
	}

	return endpoints, nil
}

// kubernetesEndpoint returns the preferred Kubernetes API address. An empty one keeps
// the cluster's kubeconfig address, which is the floating IP when present. It is preferred while
// it answers: an upgrade restarts the API server of every control plane in turn, and the
// floating IP moves away from the one that is down. Both run before an update can repair an
// offline floating IP, so they go through a control plane that answers until then
// (ksail#8890). The setting does not matter: an update that turns the floating IP off still
// finds a cluster that uses it (ksail#9236). The caller has listed the nodes, which records
// their addresses.
func (p *Provisioner) kubernetesEndpoint(ctx context.Context) string {
	if p.hetznerOpts == nil {
		return p.forcedKubernetesEndpoint(ctx)
	}

	endpoint, err := p.FloatingIPAddress(ctx, p.controlPlaneCluster)
	if err != nil {
		p.logf("  ⚠️ Cannot tell whether the floating IP answers: %v\n", err)

		return ""
	}

	if endpoint == "" {
		return ""
	}

	if p.apiEndpointReachabilityCheck(ctx, endpoint, kubernetesEndpointProbeTimeout) == nil {
		return ""
	}

	for _, address := range p.controlPlaneAddresses {
		if p.apiEndpointReachabilityCheck(ctx, address, kubernetesEndpointProbeTimeout) != nil {
			continue
		}

		p.logf("  ⚠️ Floating IP %s does not answer on port %d; using control plane %s instead\n",
			endpoint, kubernetesAPIPort, address)

		return net.JoinHostPort(address, strconv.Itoa(kubernetesAPIPort))
	}

	return ""
}
