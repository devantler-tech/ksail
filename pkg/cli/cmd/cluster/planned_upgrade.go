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
	diff.InPlaceChanges = withoutUpgradedSettings(
		diff.InPlaceChanges, o.plannedUpgrades.AllChanges(),
	)

	diff.InPlaceChanges = append(diff.InPlaceChanges, o.plannedUpgrades.InPlaceChanges...)
	diff.RebootRequired = append(diff.RebootRequired, o.plannedUpgrades.RebootRequired...)
	diff.RecreateRequired = append(diff.RecreateRequired, o.plannedUpgrades.RecreateRequired...)
}

// kubernetesVersionField is the change field of a Kubernetes version upgrade.
const kubernetesVersionField = "kubernetes.version"

// withoutUpgradedSettings leaves out the changed version settings that the upgrades carry out.
func withoutUpgradedSettings(changes, upgrades []clusterupdate.Change) []clusterupdate.Change {
	settings := map[string]string{
		"distribution.version": "cluster.talos.version",
		kubernetesVersionField: "cluster.kubernetesVersion",
	}

	changes = slices.Clone(changes)

	for _, upgrade := range upgrades {
		changes = slices.DeleteFunc(changes, func(change clusterupdate.Change) bool {
			return change.Field == settings[upgrade.Field]
		})

		if upgrade.Field == kubernetesVersionField {
			changes = withoutUpgradedMachineConfig(changes)
		}
	}

	return changes
}

// withoutUpgradedMachineConfig leaves out the machine settings that change only because of the
// Kubernetes upgrade. A patch that changes something else stays.
func withoutUpgradedMachineConfig(changes []clusterupdate.Change) []clusterupdate.Change {
	left := make([]clusterupdate.Change, 0, len(changes))

	for _, change := range changes {
		if after := change.SettingsAfterKubernetesUpgrade; after != nil {
			if len(*after) == 0 {
				continue
			}

			change.ChangedSettings = after
		}

		left = append(left, change)
	}

	return left
}

// withRestarts returns diff with the upgrades that restart servers, for the question before the
// first upgrade. diff itself stays as it is.
func withRestarts(
	diff *clusterupdate.UpdateResult,
	restarts []clusterupdate.Change,
) *clusterupdate.UpdateResult {
	if len(restarts) == 0 {
		return diff
	}

	asked := *diff
	asked.InPlaceChanges = withoutUpgradedSettings(diff.InPlaceChanges, restarts)
	asked.RebootRequired = slices.Concat(diff.RebootRequired, restarts)

	return &asked
}

// restartNotice says in the question what a Talos upgrade does to the servers.
const restartNotice = "the servers restart, and autoscaler servers may be replaced"

// restartingUpgrade describes an upgrade of the distribution that restarts the running servers. It
// is empty for every other upgrade.
func (o *updateOrchestrator) restartingUpgrade(
	upgrader clusterupdate.Upgrader,
	label, currentVersion, target string,
) []clusterupdate.Change {
	category := versionUpgradeCategory(o.ctx, upgrader, label)
	if label != distributionLabel || category != clusterupdate.ChangeCategoryRebootRequired {
		return nil
	}

	return []clusterupdate.Change{{
		Field:    "distribution.version",
		OldValue: currentVersion,
		NewValue: target,
		Category: category,
		Reason:   "Talos upgrade: " + restartNotice,
	}}
}

// restartingImage describes a new boot image that restarts the running servers. It is empty for a
// cluster whose nodes are created anew instead.
func (o *updateOrchestrator) restartingImage(
	upgrader clusterupdate.Upgrader,
) []clusterupdate.Change {
	category := versionUpgradeCategory(o.ctx, upgrader, distributionLabel)
	if category != clusterupdate.ChangeCategoryRebootRequired {
		return nil
	}

	change := distributionImageChange()
	change.Reason = "new Talos boot image: " + restartNotice

	return []clusterupdate.Change{change}
}
