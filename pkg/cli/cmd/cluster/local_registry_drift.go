package cluster

import (
	"context"
	"errors"
	"net"
	"strconv"

	"github.com/devantler-tech/ksail/v7/pkg/cli/lifecycle"
	"github.com/devantler-tech/ksail/v7/pkg/cli/setup/localregistry"
	"github.com/devantler-tech/ksail/v7/pkg/notify"
	specdiff "github.com/devantler-tech/ksail/v7/pkg/svc/diff"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/clusterupdate"
	"github.com/spf13/cobra"
)

// errLocalRegistryUnavailable stops the GitOps setup after the registry it delivers from could not
// be created. Its first push could otherwise reach the registry of another cluster on that port.
var errLocalRegistryUnavailable = errors.New("the local registry could not be created")

// errLocalRegistryNotWired reports a reconciler that was built without the registry step.
var errLocalRegistryNotWired = errors.New("no way to create the local registry")

// checkLocalRegistryDrift reports a configured local registry that does not exist. A failed check
// is a warning, like the other drift checks.
func checkLocalRegistryDrift(
	cmd *cobra.Command,
	ctx *localregistry.Context,
	diffEngine *specdiff.Engine,
	diff *clusterupdate.UpdateResult,
) {
	missing, err := localregistry.Missing(cmd, ctx, getLocalRegistryDeps())
	if err != nil {
		notify.Warningf(cmd.ErrOrStderr(),
			"Cannot look for the local registry for drift detection: %v", err)

		return
	}

	registry := ctx.ClusterCfg.Spec.Cluster.LocalRegistry
	address := net.JoinHostPort(
		registry.ResolvedHost(), strconv.Itoa(int(registry.ResolvedPort())),
	)

	diffEngine.CheckLocalRegistry(missing, address, diff)
}

// withLocalRegistry lets the reconciler create the local registry of the cluster.
func (r *componentReconciler) withLocalRegistry(
	ctx *localregistry.Context,
	deps lifecycle.Deps,
) *componentReconciler {
	r.addLocalRegistry = func() error {
		return localregistry.AddToExistingCluster(r.cmd, ctx, deps, getLocalRegistryDeps())
	}

	return r
}

// reconcileLocalRegistry creates the local registry beside the running cluster.
func (r *componentReconciler) reconcileLocalRegistry(
	_ context.Context,
	_ clusterupdate.Change,
) error {
	if r.addLocalRegistry == nil {
		return errLocalRegistryNotWired
	}

	err := r.addLocalRegistry()
	r.localRegistryFailed = err != nil

	return err
}
