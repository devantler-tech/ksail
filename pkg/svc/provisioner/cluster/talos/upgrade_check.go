package talosprovisioner

import (
	"fmt"

	talosconfigmanager "github.com/devantler-tech/ksail/v7/pkg/fsutil/configmanager/talos"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/clustererr"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/clusterupdate"
	"github.com/devantler-tech/ksail/v7/pkg/svc/versionresolver"
	talosmachineryversion "github.com/siderolabs/talos/pkg/machinery/version"
)

// CheckDistributionUpgrade says why KSail would skip an upgrade to a Talos version: Omni manages
// the versions of its clusters, and on Docker KSail recreates the cluster, which it can only do
// up to a certain Talos version.
func (p *Provisioner) CheckDistributionUpgrade(toVersion string) error {
	if p.omniOpts != nil {
		return fmt.Errorf(
			"talos upgrades are managed externally by Omni: %w", clustererr.ErrUpgradeSkipped,
		)
	}

	if p.hetznerOpts == nil && !canProvisionTalos(toVersion) {
		return fmt.Errorf(
			"this KSail build cannot provision Talos %s yet (the newest it supports is %s); "+
				"update KSail or pin spec.cluster.talos.version to a supported version: %w",
			toVersion, newestTalosVersion(), clustererr.ErrUpgradeSkipped,
		)
	}

	return nil
}

// CheckKubernetesUpgrade says why KSail would skip a Kubernetes upgrade: Omni manages the
// versions of its clusters.
func (p *Provisioner) CheckKubernetesUpgrade(string) error {
	if p.omniOpts != nil {
		return fmt.Errorf(
			"kubernetes upgrades are managed externally by Omni: %w", clustererr.ErrUpgradeSkipped,
		)
	}

	return nil
}

// newestTalosVersion returns the newest Talos version this build can create a Docker cluster
// with: the version of the image it ships, or of the library that generates its machine
// configuration. A dependency update can move either of them first.
func newestTalosVersion() string {
	shipped := clusterupdate.ExtractTag(talosconfigmanager.DefaultTalosImage)
	if isOlderVersion(shipped, talosmachineryversion.Tag) {
		return talosmachineryversion.Tag
	}

	return shipped
}

// canProvisionTalos accepts a version it cannot parse: getting its image then fails
// with the reason, before the running cluster is deleted.
func canProvisionTalos(version string) bool {
	return !isOlderVersion(newestTalosVersion(), version)
}

func isOlderVersion(version, than string) bool {
	left, leftErr := versionresolver.ParseVersion(version)
	right, rightErr := versionresolver.ParseVersion(than)

	return leftErr == nil && rightErr == nil && left.Less(right)
}
