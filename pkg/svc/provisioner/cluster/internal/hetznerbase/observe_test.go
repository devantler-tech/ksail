package hetznerbase_test

import (
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provider"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/clusterupdate"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/internal/hetznerbase"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/k3shetzner"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/kubeadmhetzner"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type listingInfra struct {
	*fakeInfra
	provider.NodeLister
}

func TestObserveNodesNativeHetzner(t *testing.T) {
	t.Parallel()

	for _, distribution := range []v1alpha1.Distribution{
		v1alpha1.DistributionVanilla, v1alpha1.DistributionK3s,
	} {
		t.Run(string(distribution), func(t *testing.T) {
			t.Parallel()

			lister := provider.NewMockProvider()
			lister.On("ListNodes", t.Context(), "default-c1").Return([]provider.NodeInfo{
				{Name: "cp", Role: "control-plane", State: "running", ServerType: "cx22"},
				{Name: "worker", Role: "worker", State: "off", ServerType: "cx32"},
			}, nil).Once()

			infra := &listingInfra{fakeInfra: &fakeInfra{}, NodeLister: lister}
			base := &hetznerbase.Base{Infra: infra, ClusterName: "c1", Agents: 2}

			observe := (&kubeadmhetzner.Provisioner{Base: base}).ObserveNodes
			if distribution == v1alpha1.DistributionK3s {
				observe = (&k3shetzner.Provisioner{Base: base}).ObserveNodes
			}

			got, err := observe(t.Context(), "default-c1", &v1alpha1.ClusterSpec{Workers: 2})
			require.NoError(t, err)
			assert.Equal(t, &clusterupdate.NodeObservation{
				ControlPlanes: 1, Workers: 1, Stopped: 1,
				ControlPlaneServerType: "cx22", WorkerServerType: "cx32",
			}, got)
			lister.AssertExpectations(t)
			assert.Equal(t, &fakeInfra{}, infra.fakeInfra)
		})
	}
}

func TestObserveNodesRequiresHetznerInventory(t *testing.T) {
	t.Parallel()

	base := &hetznerbase.Base{Infra: &fakeInfra{}, ClusterName: "c1"}
	got, err := base.ObserveNodes(t.Context(), "", nil)
	require.ErrorIs(t, err, provider.ErrProviderUnavailable)
	assert.Nil(t, got)

	lister := provider.NewMockProvider()
	lister.On("ListNodes", t.Context(), "c1").Return(nil, errBoom).Once()
	base.Infra = &listingInfra{fakeInfra: &fakeInfra{}, NodeLister: lister}
	got, err = base.ObserveNodes(t.Context(), "", nil)
	require.ErrorIs(t, err, errBoom)
	assert.Nil(t, got)
	lister.AssertExpectations(t)
}
