package eksprovisioner_test

import (
	"testing"

	ekstypes "github.com/aws/aws-sdk-go-v2/service/eks/types"
	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/clusterupdate"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestObserveEKSReadsOnlyTheLiveVersion(t *testing.T) {
	t.Parallel()

	api := &upgradeAPI{cluster: upgradeCluster()}
	provisioner := newUpgradeProvisioner(t, api, nil).UpdatableProvisioner
	desired := &v1alpha1.ClusterSpec{KubernetesVersion: "1.35", Workers: 2}

	got, err := provisioner.ObserveNodes(t.Context(), "demo", desired)
	require.NoError(t, err)
	assert.Equal(
		t,
		&clusterupdate.NodeObservation{SkipCounts: true, KubernetesVersion: "v1.34.0"},
		got,
	)
	assert.Equal(t, "1.35", desired.KubernetesVersion)
	assert.Equal(t, 1, api.describes)
	assert.Zero(t, api.submitted)
}

func TestObserveEKSRequiresAPinnedMinor(t *testing.T) {
	t.Parallel()

	api := &upgradeAPI{cluster: upgradeCluster()}
	provisioner := newUpgradeProvisioner(t, api, nil).UpdatableProvisioner

	for _, desired := range []*v1alpha1.ClusterSpec{nil, {}, {KubernetesVersion: "1.35.1"}} {
		got, err := provisioner.ObserveNodes(t.Context(), "demo", desired)
		require.NoError(t, err)
		assert.Nil(t, got)
	}

	assert.Zero(t, api.describes)
}

func TestObserveEKSRequiresAnActiveControlPlane(t *testing.T) {
	t.Parallel()

	api := &upgradeAPI{cluster: upgradeCluster()}
	api.cluster.Status = ekstypes.ClusterStatusUpdating
	provisioner := newUpgradeProvisioner(t, api, nil)

	got, err := provisioner.ObserveNodes(t.Context(), "demo", &v1alpha1.ClusterSpec{
		KubernetesVersion: "v1.35.0",
	})
	require.Error(t, err)
	assert.Nil(t, got)
	assert.Equal(t, 1, api.describes)
	assert.Zero(t, api.submitted)
}
