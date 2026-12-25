package cluster

import (
	"fmt"
	"slices"

	clusterprovisioner "github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/clusterupdate"
)

// serverReplacementChange describes servers that an earlier update left to be replaced.
func serverReplacementChange() clusterupdate.Change {
	return clusterupdate.Change{
		Field:    "autoscaler.servers",
		OldValue: "earlier setup",
		NewValue: "current setup",
		Category: clusterupdate.ChangeCategoryRollingRecreate,
		Reason:   "an earlier update did not replace every autoscaler server; the old ones are deleted",
	}
}

// addServerReplacement adds unfinished server replacement to diff. No setting differs then, so
// the update would otherwise delete servers that nobody was asked about.
func (o *updateOrchestrator) addServerReplacement(
	updater clusterprovisioner.Updater,
	diff *clusterupdate.UpdateResult,
) error {
	planner, ok := updater.(clusterupdate.ServerReplacementPlanner)
	if !ok {
		return nil
	}

	pending, err := planner.PendingServerReplacement(o.cmd.Context(), o.clusterName)
	if err != nil {
		return fmt.Errorf("checking for unfinished server replacement: %w", err)
	}

	if pending {
		diff.RollingRecreate = append(diff.RollingRecreate, serverReplacementChange())
	}

	return nil
}

// checkServerReplacementAllowed refuses unfinished server replacement that nobody agreed to.
// Without a terminal nothing is asked, and the provisioner does not see this change in its own
// comparison.
func checkServerReplacementAllowed(diff *clusterupdate.UpdateResult, allowed bool) error {
	if allowed || !slices.Contains(diff.RollingRecreate, serverReplacementChange()) {
		return nil
	}

	return fmt.Errorf(
		"%w: an earlier update did not replace every autoscaler server, and this one would delete "+
			"the old ones; no terminal is attached to confirm, so pass --yes to proceed",
		clusterupdate.ErrRollingRecreateRequired,
	)
}
