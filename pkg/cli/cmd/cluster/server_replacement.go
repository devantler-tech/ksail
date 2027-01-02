package cluster

import (
	"fmt"
	"strings"

	clusterprovisioner "github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/clusterupdate"
)

// serverReplacementChange names the autoscaler servers that the update may delete although no
// setting says so.
func serverReplacementChange(servers []string) clusterupdate.Change {
	return clusterupdate.Change{
		Field:    "autoscaler.servers",
		OldValue: strings.Join(servers, ", "),
		NewValue: "new servers",
		Category: clusterupdate.ChangeCategoryRollingRecreate,
		Reason: "only new servers can take over the current setup, so those that still have " +
			"the old one are deleted",
	}
}

// addServerReplacement adds the servers to diff that the provisioner would replace beyond the
// settings that differ. The update would otherwise delete servers that nobody was asked about.
func (o *updateOrchestrator) addServerReplacement(
	updater clusterprovisioner.Updater,
	diff *clusterupdate.UpdateResult,
) error {
	o.plannedServers = nil

	planner, ok := updater.(clusterupdate.ServerReplacementPlanner)
	if !ok {
		return nil
	}

	servers, err := planner.PlannedServerReplacement(o.cmd.Context(), o.clusterName)
	if err != nil {
		return fmt.Errorf("checking which servers have to be replaced: %w", err)
	}

	if len(servers) > 0 {
		o.plannedServers = servers
		diff.RollingRecreate = append(diff.RollingRecreate, serverReplacementChange(servers))
	}

	return nil
}

// allowServerReplacement tells the provisioner which servers the user agreed to replace. Call it
// only after confirmChanges accepted the plan that names them.
func (o *updateOrchestrator) allowServerReplacement(updater clusterprovisioner.Updater) {
	planner, ok := updater.(clusterupdate.ServerReplacementPlanner)
	if ok {
		planner.AllowServerReplacement(o.plannedServers)
	}
}

// checkServerReplacementAllowed refuses to replace the named servers when nobody agreed to it.
// Without a terminal nothing is asked. A partition wipe says itself that it replaces the
// autoscaler servers, so --force-drain covers them then.
func (o *updateOrchestrator) checkServerReplacementAllowed(
	diff *clusterupdate.UpdateResult,
	allowed bool,
) error {
	if allowed || len(o.plannedServers) == 0 || (o.forceDrain && diff.HasWipeRequired()) {
		return nil
	}

	return fmt.Errorf(
		"%w: this update would delete the autoscaler servers %s to give them the current setup; "+
			"no terminal is attached to confirm, so pass --yes to proceed",
		clusterupdate.ErrRollingRecreateRequired, strings.Join(o.plannedServers, ", "),
	)
}
