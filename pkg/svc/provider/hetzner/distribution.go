package hetzner

import (
	"context"
	"slices"
	"strings"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provider"
	"github.com/hetznercloud/hcloud-go/v2/hcloud"
)

// StockImageName is the stock OS image the K3s and Vanilla nodes boot. Talos nodes never boot it:
// they start from a Talos snapshot, or from another stock image that the Talos ISO replaces.
const StockImageName = "ubuntu-24.04"

// ClusterInfo holds the name and distribution of a cluster on Hetzner Cloud. Distribution is empty
// when the servers do not tell which one the cluster runs.
type ClusterInfo struct {
	Name         string
	Distribution v1alpha1.Distribution
}

// DistributionNodeLabels is [NodeLabels] plus the distribution the node runs, so that the cluster
// can be listed with its real distribution later.
func DistributionNodeLabels(
	clusterName string,
	distribution v1alpha1.Distribution,
	nodeType string,
	index int,
) map[string]string {
	labels := NodeLabels(clusterName, nodeType, index)
	labels[LabelDistribution] = string(distribution)

	return labels
}

// ListAllClustersWithDistribution returns every cluster managed by this provider with the
// distribution its servers show, sorted by name.
func (p *Provider) ListAllClustersWithDistribution(ctx context.Context) ([]ClusterInfo, error) {
	if p.client == nil {
		return nil, provider.ErrProviderUnavailable
	}

	servers, err := p.listServersByLabelSelector(ctx, LabelOwned+"="+LabelOwnedValue)
	if err != nil {
		return nil, err
	}

	serversByCluster := make(map[string][]*hcloud.Server)

	for _, server := range servers {
		name := server.Labels[LabelClusterName]
		if name != "" {
			serversByCluster[name] = append(serversByCluster[name], server)
		}
	}

	infos := make([]ClusterInfo, 0, len(serversByCluster))
	for name, clusterServers := range serversByCluster {
		infos = append(infos, ClusterInfo{
			Name:         name,
			Distribution: serversDistribution(clusterServers),
		})
	}

	slices.SortFunc(infos, func(a, b ClusterInfo) int { return strings.Compare(a.Name, b.Name) })

	return infos, nil
}

// serversDistribution tells which distribution one cluster's servers run. A distribution label
// decides. Without one, a server on the stock image is a K3s or Vanilla node from before the label
// existed. Those two look the same from outside, so the answer is empty. Every other cluster is
// Talos.
func serversDistribution(servers []*hcloud.Server) v1alpha1.Distribution {
	onStockImage := false

	for _, server := range servers {
		label := server.Labels[LabelDistribution]
		if label != "" {
			return parseDistribution(label)
		}

		if server.Image != nil && server.Image.Name == StockImageName {
			onStockImage = true
		}
	}

	if onStockImage {
		return ""
	}

	return v1alpha1.DistributionTalos
}

// parseDistribution returns the distribution a label names, or an empty one when this version of
// KSail does not know it.
func parseDistribution(label string) v1alpha1.Distribution {
	var distribution v1alpha1.Distribution

	err := distribution.Set(label)
	if err != nil {
		return ""
	}

	return distribution
}
