package kindprovisioner

import (
	"context"
	"fmt"

	kindconfigmanager "github.com/devantler-tech/ksail/v7/pkg/fsutil/configmanager/kind"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provider"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/clusterupdate"
)

// Compile-time interface compliance check.
var _ clusterupdate.Upgrader = (*Provisioner)(nil)

// newRecreationUpgrader returns the shared recreation-based Upgrader behavior for
// Kind. Kind has no distribution version separate from its Kubernetes version, so
// its pins and distribution image ref are empty and it uses plain semver tags.
// The embed supplies UpgradeKubernetes/UpgradeDistribution (both recreate) and the
// five metadata accessors; GetCurrentVersions and PrepareConfigForVersion below
// carry the genuine per-distribution logic.
func newRecreationUpgrader() clusterupdate.RecreationRequiredUpgrader {
	return clusterupdate.NewRecreationRequiredUpgrader("kind", clusterupdate.UpgraderMetadata{
		KubernetesImageRef: "kindest/node",
	})
}

// GetCurrentVersions returns the Kubernetes and distribution versions for the cluster.
// It extracts the version tag from the image the nodes run. The configured image is only used when
// that one is not known: it may name another version, and update would then recreate the cluster on
// every run (#9283).
func (k *Provisioner) GetCurrentVersions(
	ctx context.Context, clusterName string,
) (*clusterupdate.VersionInfo, error) {
	image := ""

	if k.infraProvider != nil {
		nodes, err := k.infraProvider.ListNodes(ctx, clusterName)
		if err != nil {
			return nil, fmt.Errorf("list Kind nodes: %w", err)
		}

		image = provider.ControlPlaneImage(nodes)
	}

	if image == "" {
		image = nodeImage(k)
	}

	return k.useVersionOf(image), nil
}

// GetCurrentVersions returns the versions of a nested cluster. They come from the config: the pods
// on the host cluster do not tell which image the nodes inside them run.
func (p *KubernetesProvisioner) GetCurrentVersions(
	_ context.Context, _ string,
) (*clusterupdate.VersionInfo, error) {
	return p.useVersionOf(nodeImage(p.Provisioner)), nil
}

// PrepareConfigForVersion updates the Kind configuration to use the specified
// version so that a subsequent cluster recreation uses the new image.
func (k *Provisioner) PrepareConfigForVersion(_ string, version string) error {
	k.setNodeImage("kindest/node:" + version)

	return nil
}

// useVersionOf returns the versions of the image the cluster runs, and sets that image in the config.
func (k *Provisioner) useVersionOf(image string) *clusterupdate.VersionInfo {
	// The rest of the update works from this config. A cluster that is recreated for another reason
	// must keep the version it runs.
	k.setNodeImage(image)

	tag := clusterupdate.ExtractTag(image)

	return &clusterupdate.VersionInfo{
		KubernetesVersion:   tag,
		DistributionVersion: tag,
	}
}

// setNodeImage sets the image of every node in the config.
func (k *Provisioner) setNodeImage(image string) {
	if k.kindConfig == nil {
		return
	}

	for i := range k.kindConfig.Nodes {
		k.kindConfig.Nodes[i].Image = image
	}
}

// nodeImage returns the Kind node image from the config, falling back to the default.
func nodeImage(k *Provisioner) string {
	if k.kindConfig != nil && len(k.kindConfig.Nodes) > 0 && k.kindConfig.Nodes[0].Image != "" {
		return k.kindConfig.Nodes[0].Image
	}

	return kindconfigmanager.DefaultKindNodeImage
}
