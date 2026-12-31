package kindprovisioner_test

import (
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provider"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/clusterupdate"
	kindprovisioner "github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/kind"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func TestObserveKindNodes(t *testing.T) {
	t.Parallel()

	infra := provider.NewMockProvider()
	infra.On("ListNodes", mock.Anything, "owned").Return([]provider.NodeInfo{
		{Name: "owned-control-plane", Role: controlPlane, State: "running"},
		{Name: "owned-worker", Role: worker, State: "exited"},
	}, nil).Once()

	prov := kindprovisioner.NewProvisioner(configuredNodes(), "", nil, infra)
	spec := &v1alpha1.ClusterSpec{Workers: 2}
	got, err := prov.ObserveNodes(t.Context(), "owned", spec)
	require.NoError(t, err)
	assert.Equal(t, &clusterupdate.NodeObservation{ControlPlanes: 1, Workers: 1, Stopped: 1}, got)
	assert.Equal(t, int32(2), spec.Workers)
	infra.AssertExpectations(t)
}

func TestObserveKindFailure(t *testing.T) {
	t.Parallel()

	infra := provider.NewMockProvider()
	infra.On("ListNodes", mock.Anything, "dev").Return(nil, provider.ErrProviderUnavailable).Once()
	prov := kindprovisioner.NewProvisioner(configuredNodes(), "", nil, infra)
	got, err := prov.ObserveNodes(t.Context(), "dev", &v1alpha1.ClusterSpec{})
	require.ErrorIs(t, err, provider.ErrProviderUnavailable)
	assert.Nil(t, got)
	infra.AssertExpectations(t)
}
