package cluster

import (
	"slices"

	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/clusterupdate"
)

// planUpgrade adds an upgrade that a dry run would do to the plan, in the shape that
// `cluster diff --include-version-drift` reports.
func (o *updateOrchestrator) planUpgrade(
	upgrader clusterupdate.Upgrader,
	label, currentVersion, target, reason string,
	steps int,
) {
	category := versionUpgradeCategory(o.ctx, upgrader, label)
	if category == clusterupdate.ChangeCategoryRecreateRequired {
		// The cluster is recreated once, at the last version.
		steps = 1
	}

	appendVersionChange(&o.plannedUpgrades, versionDimension{
		label: label, currentVersion: currentVersion, category: category, steps: steps,
	}, target, reason)
}

// mergePlannedUpgrades adds the upgrades of a dry run to the changes it reports. They replace
// the changed version settings, which would count the same upgrade a second time.
func (o *updateOrchestrator) mergePlannedUpgrades(diff *clusterupdate.UpdateResult) {
	settings := map[string]string{
		"distribution.version": "cluster.talos.version",
		"kubernetes.version":   "cluster.kubernetesVersion",
	}

	for _, upgrade := range o.plannedUpgrades.AllChanges() {
		diff.InPlaceChanges = slices.DeleteFunc(
			diff.InPlaceChanges,
			func(change clusterupdate.Change) bool {
				return change.Field == settings[upgrade.Field]
			},
		)
	}

	diff.InPlaceChanges = append(diff.InPlaceChanges, o.plannedUpgrades.InPlaceChanges...)
	diff.RebootRequired = append(diff.RebootRequired, o.plannedUpgrades.RebootRequired...)
	diff.RecreateRequired = append(diff.RecreateRequired, o.plannedUpgrades.RecreateRequired...)
}
