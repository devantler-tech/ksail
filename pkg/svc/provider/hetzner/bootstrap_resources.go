package hetzner

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"

	"github.com/devantler-tech/ksail/v7/pkg/svc/provider"
	"github.com/hetznercloud/hcloud-go/v2/hcloud"
)

// BootstrapResources names the prepared provider resources for a cold cluster creation.
type BootstrapResources struct {
	Schema    int    `json:"schema"`
	NetworkID int64  `json:"network_id"` //nolint:tagliatelle // Match the signed recovery permit.
	ImageID   int64  `json:"image_id"`   //nolint:tagliatelle // Match the signed recovery permit.
	Gateway   string `json:"gateway"`
}

// ErrBootstrapResourceMismatch reports that a prepared resource cannot be reused.
var ErrBootstrapResourceMismatch = errors.New("prepared Hetzner resource does not match bootstrap")

type bootstrapResourcesKey struct{}

// WithBootstrapResources selects prepared resources for the current create command.
func WithBootstrapResources(
	ctx context.Context,
	resources BootstrapResources,
) (context.Context, error) {
	if resources.Schema != 1 || resources.NetworkID <= 0 || resources.ImageID <= 0 ||
		net.ParseIP(resources.Gateway).To4() == nil {
		return nil, fmt.Errorf("%w: invalid IDs or gateway", ErrBootstrapResourceMismatch)
	}

	return context.WithValue(ctx, bootstrapResourcesKey{}, resources), nil
}

// BootstrapResourcesFromContext returns the prepared resources for this create command.
func BootstrapResourcesFromContext(ctx context.Context) (BootstrapResources, bool) {
	resources, ok := ctx.Value(bootstrapResourcesKey{}).(BootstrapResources)

	return resources, ok
}

// RequireBootstrapNetwork reads and checks the exact network, with no writes.
func (p *Provider) RequireBootstrapNetwork(
	ctx context.Context,
	resources BootstrapResources,
	clusterName, cidr string,
) (*hcloud.Network, error) {
	if p.client == nil {
		return nil, provider.ErrProviderUnavailable
	}

	network, _, err := p.client.Network.GetByID(ctx, resources.NetworkID)
	if err != nil {
		return nil, fmt.Errorf("get prepared Hetzner network: %w", err)
	}

	if !matchesBootstrapNetwork(network, resources, clusterName, cidr) {
		return nil, fmt.Errorf("%w: network %d", ErrBootstrapResourceMismatch, resources.NetworkID)
	}

	return network, nil
}

func matchesBootstrapNetwork(
	network *hcloud.Network, resources BootstrapResources, clusterName, cidr string,
) bool {
	if network == nil || network.ID != resources.NetworkID ||
		network.Name != clusterName+NetworkSuffix {
		return false
	}

	if network.IPRange.String() != cidr || len(network.LoadBalancers) != 0 ||
		network.ExposeRoutesToVSwitch {
		return false
	}

	if len(network.Subnets) != 1 || len(network.Routes) != 1 {
		return false
	}

	return matchesBootstrapSubnet(network.Subnets[0], cidr) &&
		matchesBootstrapRoute(network, resources.Gateway)
}

func matchesBootstrapSubnet(subnet hcloud.NetworkSubnet, cidr string) bool {
	return subnet.Type == hcloud.NetworkSubnetTypeCloud &&
		subnet.NetworkZone == hcloud.NetworkZoneEUCentral && subnet.IPRange.String() == cidr
}

func matchesBootstrapRoute(network *hcloud.Network, approvedGateway string) bool {
	route := network.Routes[0]
	gateway := net.ParseIP(approvedGateway)

	return network.IPRange != nil && network.IPRange.Contains(gateway) &&
		route.Destination.String() == "0.0.0.0/0" && route.Gateway.Equal(gateway)
}

// RequireBootstrapImage checks an existing protected snapshot by exact ID.
func (p *Provider) RequireBootstrapImage(
	ctx context.Context,
	resources BootstrapResources,
	clusterName, version, schematic string,
) (int64, error) {
	if p.client == nil {
		return 0, provider.ErrProviderUnavailable
	}

	if version == "" || schematic == "" {
		return 0, fmt.Errorf(
			"%w: Talos version and schematic are required",
			ErrBootstrapResourceMismatch,
		)
	}

	image, _, err := p.client.Image.GetByID(ctx, resources.ImageID)
	if err != nil {
		return 0, fmt.Errorf("get prepared Hetzner snapshot: %w", err)
	}

	if !matchesBootstrapImage(image, resources.ImageID, clusterName, version, schematic) {
		return 0, fmt.Errorf("%w: snapshot %d", ErrBootstrapResourceMismatch, resources.ImageID)
	}

	return image.ID, nil
}

func matchesBootstrapImage(
	image *hcloud.Image,
	id int64,
	clusterName, version, schematic string,
) bool {
	return image != nil && image.ID == id && image.Type == hcloud.ImageTypeSnapshot &&
		image.Status == hcloud.ImageStatusAvailable && image.Architecture == hcloud.ArchitectureX86 &&
		image.Protection.Delete && !image.IsDeleted() &&
		image.Labels[LabelTalosVersion] == "v"+strings.TrimPrefix(version, "v") &&
		image.Labels[LabelTalosSchematic] == SchematicLabelValue(schematic) &&
		image.Labels[LabelTalosCluster] == clusterName
}
