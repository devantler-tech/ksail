package talosprovisioner

import (
	"context"

	talosclient "github.com/siderolabs/talos/pkg/machinery/client"
)

// NodeConnectionOptionsForTest exposes nodeConnectionOptions for unit testing.
func (p *Provisioner) NodeConnectionOptionsForTest(
	ctx context.Context,
	nodeIP string,
) []talosclient.OptionFunc {
	return p.nodeConnectionOptions(ctx, nodeIP)
}

// ForcedKubernetesEndpointForTest exposes forcedKubernetesEndpoint for unit testing.
func (p *Provisioner) ForcedKubernetesEndpointForTest(ctx context.Context) string {
	return p.forcedKubernetesEndpoint(ctx)
}
