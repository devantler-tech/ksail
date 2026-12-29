package vclusterprovisioner_test

import (
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provider"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/clusterupdate"
	vclusterprovisioner "github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/vcluster"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func TestObserveVClusterStoppedOnly(t *testing.T) {
	t.Parallel()

	infra := provider.NewMockProvider()
	infra.On("ListNodes", mock.Anything, "owned").Return([]provider.NodeInfo{
		{Name: "vcluster.cp.owned", Role: "control-plane", State: "running"},
		{Name: "vcluster.node.owned.one", Role: "worker", State: "paused"},
		{Name: "vcluster.lb.owned.one", Role: "load-balancer", State: "exited"},
	}, nil).Once()

	prov := vclusterprovisioner.NewProvisioner("other", "", false, infra)
	got, err := prov.ObserveNodes(t.Context(), "owned", &v1alpha1.ClusterSpec{Workers: 9})
	require.NoError(t, err)
	assert.Equal(t, &clusterupdate.NodeObservation{
		ControlPlanes: 1, Workers: 1, Stopped: 1, SkipCounts: true,
	}, got)
	infra.AssertExpectations(t)
}

func TestObserveVClusterUnavailable(t *testing.T) {
	t.Parallel()

	infra := provider.NewMockProvider()
	infra.On("ListNodes", mock.Anything, "dev").Return(nil, provider.ErrProviderUnavailable).Once()
	prov := vclusterprovisioner.NewProvisioner("dev", "", false, infra)
	got, err := prov.ObserveNodes(t.Context(), "dev", &v1alpha1.ClusterSpec{})
	require.ErrorIs(t, err, provider.ErrProviderUnavailable)
	assert.Nil(t, got)
	infra.AssertExpectations(t)
}
