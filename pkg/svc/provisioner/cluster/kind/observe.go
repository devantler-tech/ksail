package kindprovisioner

import (
	"context"
	"fmt"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provider"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/clusterupdate"
	"sigs.k8s.io/kind/pkg/apis/config/v1alpha4"
)

// ObserveNodes uses the same Docker inventory as DiffConfig. The host of a nested
// cluster can only list the DinD pod, so it cannot attest to the inner node counts.
func (k *Provisioner) ObserveNodes(
	ctx context.Context, name string, _ *v1alpha1.ClusterSpec,
) (*clusterupdate.NodeObservation, error) {
	if k.nested {
		return nil, nil //nolint:nilnil // Unsupported for nested Kind.
	}

	if k.infraProvider == nil {
		return nil, provider.ErrProviderUnavailable
	}

	nodes, err := k.infraProvider.ListNodes(ctx, name)
	if err != nil {
		return nil, fmt.Errorf("list Kind nodes: %w", err)
	}

	observed, err := clusterupdate.ObserveDockerNodes(
		nodes, string(v1alpha4.ControlPlaneRole), string(v1alpha4.WorkerRole),
	)
	if err != nil {
		return nil, fmt.Errorf("observe Kind nodes: %w", err)
	}

	return observed, nil
}
