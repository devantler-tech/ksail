package cluster

import (
	"io"
	"strings"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/devantler-tech/ksail/v7/pkg/cli/setup/localregistry"
	talosconfigmanager "github.com/devantler-tech/ksail/v7/pkg/fsutil/configmanager/talos"
	"github.com/devantler-tech/ksail/v7/pkg/notify"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/clusterupdate"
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

// recreatedKubernetesVersion returns the Kubernetes version a Talos cluster gets when a new Talos
// version recreates it, or "" when the upgrade keeps the cluster or the configuration sets the
// Kubernetes version. Create picks that version, not the running cluster.
func recreatedKubernetesVersion(
	ctx *localregistry.Context,
	upgrader clusterupdate.Upgrader,
) string {
	spec := ctx.ClusterCfg.Spec.Cluster
	if spec.Distribution != v1alpha1.DistributionTalos ||
		strings.TrimSpace(spec.KubernetesVersion) != "" ||
		versionUpgradeCategory(ctx, upgrader, distributionLabel) !=
			clusterupdate.ChangeCategoryRecreateRequired {
		return ""
	}

	return normalizeVersionTag(talosconfigmanager.ResolveClusterKubernetesVersion(ctx.ClusterCfg))
}
