package cluster

import (
	"fmt"
	"io"
	"reflect"
	"slices"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/devantler-tech/ksail/v7/pkg/notify"
	clusterprovisioner "github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/clusterupdate"
)

// updateConsent is what the user agreed to before the first version upgrade of the run.
type updateConsent struct {
	// changes are the changes that needed the agreement.
	changes []clusterupdate.Change
	// rolling allows replacing nodes one at a time.
	rolling bool
	// recreate allows deleting and recreating the cluster.
	recreate bool
}

// covers reports whether the user already agreed to everything in diff that needs it.
func (c *updateConsent) covers(diff *clusterupdate.UpdateResult) bool {
	return c != nil && !slices.ContainsFunc(
		changesNeedingConsent(diff),
		func(change clusterupdate.Change) bool { return !slices.Contains(c.changes, change) },
	)
}

func changesNeedingConsent(diff *clusterupdate.UpdateResult) []clusterupdate.Change {
	return slices.Concat(
		diff.NodeRemovals(), diff.RebootRequired, diff.WipeRequired, diff.RollingRecreate,
	)
}

// settleBeforeUpgrade asks and refuses before the first version upgrade, so that an update that
// stops has changed nothing (#9132). An upgrade that recreates the cluster asks for itself. It
// returns whether the update should proceed. planned holds disruptive changes that comparing the
// settings does not find.
func (o *updateOrchestrator) settleBeforeUpgrade(
	upgrader clusterupdate.Upgrader,
	recreates bool,
	planned ...clusterupdate.Change,
) (bool, error) {
	o.versionsReconciled = true

	updater, ok := upgrader.(clusterprovisioner.Updater)
	if !ok || recreates || o.baseline == nil || o.agreed != nil {
		return true, nil
	}

	currentSpec, diff, err := o.computeUpdateDiff(updater, o.baseline)
	if err != nil {
		return false, err
	}

	dropSkippedVersions(o.cmd.Context(), io.Discard, upgrader, diff)

	diff.RebootRequired = append(diff.RebootRequired, planned...)

	if !o.consent && diff.NeedsUserConfirmation() {
		o.showChanges(diff)
	}

	return o.settle(updater, currentSpec, diff)
}

// recreatesCluster reports whether an upgrade of the version deletes and recreates the cluster.
func (o *updateOrchestrator) recreatesCluster(upgrader clusterupdate.Upgrader, label string) bool {
	return versionUpgradeCategory(
		o.ctx, upgrader, label,
	) == clusterupdate.ChangeCategoryRecreateRequired
}

// settle asks for everything in diff that needs an answer, and lets the provisioner refuse what
// it would refuse later. It changes nothing.
func (o *updateOrchestrator) settle(
	updater clusterprovisioner.Updater,
	currentSpec *v1alpha1.ClusterSpec,
	diff *clusterupdate.UpdateResult,
) (bool, error) {
	if diff.HasRecreateRequired() {
		reportRecreateRequired(o.cmd, diff)

		proceed, err := o.agreeToRecreate()
		if err != nil || !proceed {
			return false, err
		}

		o.agreed = &updateConsent{recreate: true}

		return true, nil
	}

	rolling, proceed, err := o.confirmChanges(diff)
	if err != nil {
		return false, err
	}

	if !proceed {
		o.cancelled = true

		notify.Infof(o.cmd.OutOrStdout(), "Update cancelled")

		return false, nil
	}

	checker, ok := updater.(clusterprovisioner.UpdateChecker)
	if ok {
		err = checker.CheckUpdate(
			o.cmd.Context(), o.clusterName, currentSpec, &o.ctx.ClusterCfg.Spec.Cluster,
			clusterupdate.UpdateOptions{
				Force: o.forceDrain, AllowRollingRecreate: rolling, Planned: diff,
			},
		)
		if err != nil {
			return false, fmt.Errorf("check update before upgrading: %w", err)
		}
	}

	o.agreed = &updateConsent{changes: changesNeedingConsent(diff), rolling: rolling}

	return true, nil
}

// agreeToRecreate asks before the cluster is deleted, once per run.
func (o *updateOrchestrator) agreeToRecreate() (bool, error) {
	if o.agreed != nil && o.agreed.recreate {
		return true, nil
	}

	err := checkDockerHost(o.cmd, o.ctx.ClusterCfg, getLocalRegistryDeps())
	if err != nil {
		return false, err
	}

	proceed, err := confirmRecreate(o.cmd, o.clusterName, o.consent)
	if err == nil && !proceed {
		o.cancelled = true
	}

	return proceed, err
}

// showChanges shows the changes unless the same ones are shown already. A JSON run holds only one
// document.
func (o *updateOrchestrator) showChanges(diff *clusterupdate.UpdateResult) {
	if o.shown != nil &&
		(getOutputFormat(o.cmd) == outputFormatJSON || reflect.DeepEqual(o.shown, diff)) {
		return
	}

	displayChangesSummary(o.cmd, diff)

	if diff.TotalChanges() > 0 {
		o.shown = diff
	}
}
