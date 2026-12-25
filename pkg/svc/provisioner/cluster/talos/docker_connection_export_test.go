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

// UpgradeKubernetesEndpointForTest returns the endpoint given to the Talos upgrade SDK.
func (p *Provisioner) UpgradeKubernetesEndpointForTest(ctx context.Context) string {
	return p.newUpgradeKubernetesClient(nil, p.forcedKubernetesEndpoint(ctx)).ForceEndpoint
}

// VersionCheckEndpointForTest returns the endpoint of the running-version check.
func (p *Provisioner) VersionCheckEndpointForTest(ctx context.Context, cpNodeIP string) string {
	return p.versionCheckEndpoint(ctx, cpNodeIP)
}

// CreateTalosClientForTest exposes createTalosClient for unit testing.
func (p *Provisioner) CreateTalosClientForTest(
	ctx context.Context,
	nodeIP string,
) (*talosclient.Client, error) {
	return p.createTalosClient(ctx, nodeIP)
}
