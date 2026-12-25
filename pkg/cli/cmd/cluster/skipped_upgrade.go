package cluster

import (
	"io"

	"github.com/devantler-tech/ksail/v7/pkg/notify"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/clusterupdate"
	"github.com/devantler-tech/ksail/v7/pkg/svc/versionresolver"
)

// upgradeSkipReason says why the upgrader would skip an upgrade to a version, or returns nil when
// the upgrade would run.
func upgradeSkipReason(upgrader clusterupdate.Upgrader, label, version string) error {
	checker, ok := upgrader.(clusterupdate.UpgradeChecker)

	switch {
	case !ok:
		return nil
	case label == distributionLabel:
		return checker.CheckDistributionUpgrade(version) //nolint:wrapcheck // shown as is
	default:
		return checker.CheckKubernetesUpgrade(version) //nolint:wrapcheck // shown as is
	}
}

// reportSkippedUpgrade reports whether the upgrader would skip an upgrade to a version, and
// tells the user why.
func reportSkippedUpgrade(
	writer io.Writer,
	upgrader clusterupdate.Upgrader,
	label, version string,
) bool {
	reason := upgradeSkipReason(upgrader, label, version)
	if reason == nil {
		return false
	}

	notify.Infof(writer, "%s upgrade skipped: %v", label, reason)

	return true
}

// supportedDistributionVersions returns the filter that leaves out distribution versions the
// upgrader would skip, so that an unpinned update ends on the newest one it can reach.
func supportedDistributionVersions(
	upgrader clusterupdate.Upgrader,
) []func(versionresolver.Version) bool {
	return []func(versionresolver.Version) bool{func(version versionresolver.Version) bool {
		return upgradeSkipReason(upgrader, distributionLabel, version.Original) == nil
	}}
}
