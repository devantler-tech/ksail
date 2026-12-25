package k3dprovisioner

import (
	"context"
	"fmt"

	k3dconfigmanager "github.com/devantler-tech/ksail/v7/pkg/fsutil/configmanager/k3d"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provider"
	dockerprovider "github.com/devantler-tech/ksail/v7/pkg/svc/provider/docker"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/clusterupdate"
	k3ddocker "github.com/k3d-io/k3d/v5/pkg/runtimes/docker"
)

// Compile-time interface compliance check.
var _ clusterupdate.Upgrader = (*Provisioner)(nil)

// newRecreationUpgrader returns the shared recreation-based Upgrader behavior for
// K3d. K3d's distribution version is the Kubernetes version (the rancher/k3s image
// bundles both), so it has no distribution image ref or pins; it uses the "k3s"
// tag suffix (e.g. "v1.35.3-k3s1"). The embed supplies
// UpgradeKubernetes/UpgradeDistribution (both recreate) and the five metadata
// accessors; GetCurrentVersions and PrepareConfigForVersion below carry the
// genuine per-distribution logic.
func newRecreationUpgrader() clusterupdate.RecreationRequiredUpgrader {
	return clusterupdate.NewRecreationRequiredUpgrader("k3d", clusterupdate.UpgraderMetadata{
		KubernetesImageRef: "rancher/k3s",
		VersionSuffix:      "k3s",
	})
}

// GetCurrentVersions returns the Kubernetes and distribution versions for the cluster.
// For K3s, both versions are the same. The version is extracted from the tag of the image
// the servers run (e.g., "v1.35.3-k3s1" from "rancher/k3s:v1.35.3-k3s1"). The configured
// image is only used when that one is not known: it may name another version, and update
// would then recreate the cluster on every run (#9283).
func (k *Provisioner) GetCurrentVersions(
	ctx context.Context, clusterName string,
) (*clusterupdate.VersionInfo, error) {
	image := ""

	if k.runningImage != nil {
		var err error

		image, err = k.runningImage(ctx, k.resolveName(clusterName))
		if err != nil {
			return nil, fmt.Errorf("read the image the K3s nodes run: %w", err)
		}
	}

	if image == "" {
		image = k3sImage(k)
	}

	// The rest of the update works from this config. A cluster that is recreated for another reason
	// must keep the version it runs, and an added agent must get the version of the servers.
	if k.simpleCfg != nil {
		k.simpleCfg.Image = image
	}

	tag := clusterupdate.ExtractTag(image)

	return &clusterupdate.VersionInfo{
		KubernetesVersion:   tag,
		DistributionVersion: tag,
	}, nil
}

// PrepareConfigForVersion updates the K3d configuration to use the specified
// version so that a subsequent cluster recreation uses the new image.
func (k *Provisioner) PrepareConfigForVersion(_ string, version string) error {
	if k.simpleCfg != nil {
		k.simpleCfg.Image = "rancher/k3s:" + version
	}

	return nil
}

// k3sImage returns the K3s image from the config, falling back to the default.
func k3sImage(k *Provisioner) string {
	if k.simpleCfg != nil && k.simpleCfg.Image != "" {
		return k.simpleCfg.Image
	}

	return k3dconfigmanager.DefaultK3sImage
}

// runningK3sImage returns the image the cluster's servers run, or "" when it is not known.
func runningK3sImage(ctx context.Context, clusterName string) (string, error) {
	dockerClient, err := k3ddocker.GetDockerClient()
	if err != nil {
		return "", fmt.Errorf("getting k3d's Docker client: %w", err)
	}

	defer func() { _ = dockerClient.Close() }()

	nodes, err := dockerprovider.NewProvider(dockerClient, dockerprovider.LabelSchemeK3d).
		ListNodes(ctx, clusterName)
	if err != nil {
		return "", fmt.Errorf("list K3s nodes: %w", err)
	}

	return provider.ControlPlaneImage(nodes), nil
}
