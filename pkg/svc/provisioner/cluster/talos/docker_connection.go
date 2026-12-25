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

// versionCheckEndpoint returns the Kubernetes API address the version check uses. The
// kubeconfig of a cluster with a floating IP names that address, and the check runs
// before an update can repair it, so the check asks the control-plane node at cpNodeIP
// instead (ksail#8890). The upgrade itself keeps the floating IP: it restarts the API
// server of every node in turn, and only the floating IP moves away from the one that
// is down.
func (p *Provisioner) versionCheckEndpoint(ctx context.Context, cpNodeIP string) string {
	if p.floatingIPEnabled() {
		return net.JoinHostPort(cpNodeIP, strconv.Itoa(kubernetesAPIPort))
	}

	return p.forcedKubernetesEndpoint(ctx)
}
