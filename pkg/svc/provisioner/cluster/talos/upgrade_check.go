package talosprovisioner

import (
	"fmt"

	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/clustererr"
	talosmachineryversion "github.com/siderolabs/talos/pkg/machinery/version"
)

// CheckDistributionUpgrade says why KSail would skip an upgrade to a Talos version: Omni manages
// the versions of its clusters, and on Docker KSail recreates the cluster, which it can only do
// with a Talos version that it can generate configuration for.
func (p *Provisioner) CheckDistributionUpgrade(toVersion string) error {
	if p.omniOpts != nil {
		return fmt.Errorf(
			"talos upgrades are managed externally by Omni: %w", clustererr.ErrUpgradeSkipped,
		)
	}

	if p.hetznerOpts == nil && distributionVersionExceedsMachinerySupport(toVersion) {
		return fmt.Errorf(
			"this KSail build cannot provision Talos %s yet (it vendors Talos machinery %s); "+
				"update KSail or pin spec.cluster.talos.version to a supported version: %w",
			toVersion, talosmachineryversion.Tag, clustererr.ErrUpgradeSkipped,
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
