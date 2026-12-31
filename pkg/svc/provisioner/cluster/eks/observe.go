package eksprovisioner

import (
	"context"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	eksclient "github.com/devantler-tech/ksail/v7/pkg/client/eks"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/clusterupdate"
)

// ObserveNodes reads the active EKS control plane when the spec pins a managed
// minor version. The operator has no eksctl node groups to compare.
func (u *UpdatableProvisioner) ObserveNodes(
	ctx context.Context, name string, desired *v1alpha1.ClusterSpec,
) (*clusterupdate.NodeObservation, error) {
	if desired == nil || !pinnedMinor(desired.KubernetesVersion) {
		return nil, nil //nolint:nilnil // Only explicit EKS minor versions are supported.
	}

	// Reuse the read without enabling upgrades on the operator's provisioner.
	current, err := NewUpgradableProvisioner(u).GetCurrentVersions(ctx, name)
	if err != nil {
		return nil, err
	}

	return &clusterupdate.NodeObservation{
		SkipCounts:        true,
		KubernetesVersion: current.KubernetesVersion,
	}, nil
}

func pinnedMinor(version string) bool {
	_, err := eksclient.NormalizeControlPlaneVersion(version)

	return err == nil
}
