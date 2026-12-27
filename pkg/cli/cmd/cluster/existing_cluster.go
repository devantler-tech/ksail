package cluster

import (
	"context"
	"fmt"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/devantler-tech/ksail/v7/pkg/cli/setup/localregistry"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/clustererr"
)

// checkClusterIsNew refuses to create a local cluster that already exists. The creation would
// fail later anyway, after it has touched the registries and the network of that cluster.
//
// Only distributions whose own tool refuses the same clusters are checked. KWOK accepts an
// existing cluster, and vCluster accepts what an interrupted deletion left behind.
// When the check itself fails, for example because Docker is not running, the creation goes on
// and reports the problem with its own advice.
func checkClusterIsNew(
	ctx context.Context,
	regCtx *localregistry.Context,
	clusterName string,
) error {
	spec := regCtx.ClusterCfg.Spec.Cluster
	if !spec.Provider.NeedsLocalDocker() || !refusesExistingCluster(spec.Distribution) {
		return nil
	}

	if !clusterExists(ctx, regCtx, clusterName) {
		return nil
	}

	return fmt.Errorf("%w: %q", clustererr.ErrClusterExists, clusterName)
}

// reusesExistingCluster reports whether creating the cluster would only start the one that is
// already there. KWOK does that; the other distributions refuse it or make a new cluster.
func reusesExistingCluster(
	ctx context.Context,
	regCtx *localregistry.Context,
	clusterName string,
) bool {
	return regCtx.ClusterCfg.Spec.Cluster.Distribution == v1alpha1.DistributionKWOK &&
		clusterExists(ctx, regCtx, clusterName)
}

// clusterExists answers false when the check itself fails: the creation builds the same provisioner
// and reports what is wrong.
func clusterExists(
	ctx context.Context,
	regCtx *localregistry.Context,
	clusterName string,
) bool {
	provisioner, _, err := newProvisionerFactory(regCtx).Create(ctx, regCtx.ClusterCfg)
	if err != nil {
		return false
	}

	exists, err := provisioner.Exists(ctx, clusterName)

	return err == nil && exists
}

func refusesExistingCluster(distribution v1alpha1.Distribution) bool {
	switch distribution {
	case v1alpha1.DistributionVanilla, v1alpha1.DistributionK3s,
		v1alpha1.DistributionTalos:
		return true
	case v1alpha1.DistributionKWOK, v1alpha1.DistributionVCluster,
		v1alpha1.DistributionEKS, v1alpha1.DistributionGKE, v1alpha1.DistributionAKS:
		return false
	default:
		return false
	}
}
