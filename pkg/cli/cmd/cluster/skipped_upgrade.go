package cluster

import (
	"context"
	"io"
	"slices"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/devantler-tech/ksail/v7/pkg/cli/setup/localregistry"
	talosconfigmanager "github.com/devantler-tech/ksail/v7/pkg/fsutil/configmanager/talos"
	"github.com/devantler-tech/ksail/v7/pkg/notify"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/clusterupdate"
)

// upgradeSkipReason says why the upgrader would skip an upgrade to a version, or returns nil when
// the upgrade would run.
func upgradeSkipReason(
	ctx context.Context,
	upgrader clusterupdate.Upgrader,
	label, version string,
) error {
	checker, ok := upgrader.(clusterupdate.UpgradeChecker)

	switch {
	case !ok:
		return nil
	case label == distributionLabel:
		return checker.CheckDistributionUpgrade(ctx, version) //nolint:wrapcheck // shown as is
	default:
		return checker.CheckKubernetesUpgrade(ctx, version) //nolint:wrapcheck // shown as is
	}
}

// reportSkippedUpgrade reports whether the upgrader would skip an upgrade to a version, and
// tells the user why.
func reportSkippedUpgrade(
	ctx context.Context,
	writer io.Writer,
	upgrader clusterupdate.Upgrader,
	label, version string,
) bool {
	reason := upgradeSkipReason(ctx, upgrader, label, version)
	if reason == nil {
		return false
	}

	notify.Infof(writer, "%s upgrade skipped: %v", label, reason)

	return true
}

// recreatedKubernetesVersion returns the Kubernetes version a Talos cluster gets when a new Talos
// version recreates it, or "" when the upgrade keeps the cluster. The configuration or the default
// of create decides that version, not the running cluster, so it can also be an older one.
func recreatedKubernetesVersion(
	ctx *localregistry.Context,
	upgrader clusterupdate.Upgrader,
) string {
	category := versionUpgradeCategory(ctx, upgrader, distributionLabel)
	if ctx.ClusterCfg.Spec.Cluster.Distribution != v1alpha1.DistributionTalos ||
		category != clusterupdate.ChangeCategoryRecreateRequired {
		return ""
	}

	return normalizeVersionTag(talosconfigmanager.ResolveClusterKubernetesVersion(ctx.ClusterCfg))
}

// dropSkippedVersions removes the configured versions that the upgrader skips from the changes:
// the cluster keeps the version it runs, also when that version is unknown. It says why on writer.
func dropSkippedVersions(
	ctx context.Context,
	writer io.Writer,
	upgrader clusterupdate.Upgrader,
	diff *clusterupdate.UpdateResult,
) {
	labels := map[string]string{
		"cluster.talos.version":     distributionLabel,
		"cluster.kubernetesVersion": kubernetesLabel,
	}

	skipped := func(change clusterupdate.Change) bool {
		label, ok := labels[change.Field]

		return ok && reportSkippedUpgrade(
			ctx, writer, upgrader, label, normalizeVersionTag(change.NewValue),
		)
	}

	diff.InPlaceChanges = slices.DeleteFunc(diff.InPlaceChanges, skipped)
	diff.UnknownBaseline = slices.DeleteFunc(diff.UnknownBaseline, skipped)
}
