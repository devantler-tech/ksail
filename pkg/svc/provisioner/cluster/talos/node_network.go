package talosprovisioner

import (
	"context"
	"fmt"
	"net/netip"

	dockerclient "github.com/devantler-tech/ksail/v7/pkg/client/docker"
	talosconfigmanager "github.com/devantler-tech/ksail/v7/pkg/fsutil/configmanager/talos"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/registry"
)

// ResolveNodeNetwork returns configs whose nodes run on a Docker network range the cluster can
// have: the range of its own network when that exists, else the first one no other Docker network
// uses. Two clusters on one Docker host then never ask for the same addresses. The range has to be
// settled before mirror registries are applied and before the cluster is created, because every
// machine config holds the first node's address.
func ResolveNodeNetwork(
	ctx context.Context,
	dockerClient dockerclient.Client,
	configs *talosconfigmanager.Configs,
	clusterName string,
) (*talosconfigmanager.Configs, error) {
	cidr, err := registry.ResolveNetworkCIDR(
		ctx, dockerClient, clusterName, talosconfigmanager.DefaultNetworkCIDR,
	)
	if err != nil {
		return nil, fmt.Errorf("choose a network range for %q: %w", clusterName, err)
	}

	resolved, err := configs.WithNodeNetworkCIDR(cidr)
	if err != nil {
		return nil, fmt.Errorf("use network range %s: %w", cidr, err)
	}

	return resolved, nil
}

// useNodeNetwork settles the range for a new cluster. It changes nothing when the caller already
// did, as the CLI does before it applies mirror registries.
func (p *Provisioner) useNodeNetwork(ctx context.Context, clusterName string) error {
	configs, err := ResolveNodeNetwork(ctx, p.dockerClient, p.talosConfigs, clusterName)
	if err != nil {
		return err
	}

	p.talosConfigs = configs
	p.options.WithNetworkCIDR(configs.NodeNetworkCIDR())

	return nil
}

// nodeNetworkPrefix returns the range an added node gets its address from. It is the running
// cluster's own network, which need not be the range a new cluster would get.
func (p *Provisioner) nodeNetworkPrefix(
	ctx context.Context,
	clusterName string,
) (netip.Prefix, error) {
	cidr, err := registry.ResolveNetworkCIDR(
		ctx, p.dockerClient, clusterName, p.options.NetworkCIDR,
	)
	if err != nil {
		return netip.Prefix{}, fmt.Errorf("find the network range of %q: %w", clusterName, err)
	}

	prefix, err := netip.ParsePrefix(cidr)
	if err != nil {
		return netip.Prefix{}, fmt.Errorf("invalid network CIDR: %w", err)
	}

	return prefix, nil
}
