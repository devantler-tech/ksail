package hetzner_test

import (
	"context"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provider"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provider/hetzner"
	"github.com/hetznercloud/hcloud-go/v2/hcloud"
	"github.com/hetznercloud/hcloud-go/v2/hcloud/schema"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// namedImage is a stock image as the Hetzner API returns it. A snapshot has no name.
func namedImage(name string) *schema.Image {
	return &schema.Image{ID: 1, Name: &name}
}

// ownedServer is a KSail server of the named cluster. An empty distribution leaves the label out,
// as on servers made before it existed.
func ownedServer(cluster, distribution string, image *schema.Image) schema.Server {
	labels := hetzner.NodeLabels(cluster, hetzner.NodeTypeControlPlane, 0)
	if distribution != "" {
		labels[hetzner.LabelDistribution] = distribution
	}

	return schema.Server{Name: cluster, Status: "running", Labels: labels, Image: image}
}

func TestListAllClustersWithDistribution(t *testing.T) {
	t.Parallel()

	stock := namedImage(hetzner.StockImageName)
	srv := newAutoscalerSelectorTestServer(t, map[string][]schema.Server{
		hetzner.LabelOwned + "=true": {
			ownedServer("vanilla", "Vanilla", stock),
			ownedServer("k3s", "K3s", stock),
			ownedServer("grown", "", stock),
			ownedServer("grown", "K3s", stock),
			ownedServer("old", "", stock),
			ownedServer("future", "NotADistribution", stock),
			ownedServer("talos-iso", "", namedImage("debian-13")),
			ownedServer("talos-snapshot", "", &schema.Image{ID: 2}),
			ownedServer("talos-no-image", "", nil),
			ownedServer("", "", stock),
		},
	}, &selectorLog{})

	prov := hetzner.NewProvider(
		hcloud.NewClient(hcloud.WithEndpoint(srv.URL), hcloud.WithToken("test-token")),
	)

	infos, err := prov.ListAllClustersWithDistribution(context.Background())

	require.NoError(t, err)
	assert.Equal(t, []hetzner.ClusterInfo{
		{Name: "future", Distribution: ""},
		{Name: "grown", Distribution: v1alpha1.DistributionK3s},
		{Name: "k3s", Distribution: v1alpha1.DistributionK3s},
		{Name: "old", Distribution: ""},
		{Name: "talos-iso", Distribution: v1alpha1.DistributionTalos},
		{Name: "talos-no-image", Distribution: v1alpha1.DistributionTalos},
		{Name: "talos-snapshot", Distribution: v1alpha1.DistributionTalos},
		{Name: "vanilla", Distribution: v1alpha1.DistributionVanilla},
	}, infos)
}

func TestListAllClustersWithDistribution_WithoutClient(t *testing.T) {
	t.Parallel()

	_, err := hetzner.NewProvider(nil).ListAllClustersWithDistribution(context.Background())

	require.ErrorIs(t, err, provider.ErrProviderUnavailable)
}
