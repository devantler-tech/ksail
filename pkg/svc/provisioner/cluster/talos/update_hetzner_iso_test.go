package talosprovisioner

import (
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/clusterupdate"
	"github.com/stretchr/testify/require"
)

func TestCheckHetznerUpdateISORejectsOlderDefaultWithoutSnapshot(t *testing.T) {
	t.Parallel()

	const target = "v99.0.0"

	p := NewProvisioner(nil, nil).
		WithTalosOptions(v1alpha1.OptionsTalos{ISO: v1alpha1.DefaultTalosISO, Version: target}).
		WithHetznerOptions(v1alpha1.OptionsHetzner{WorkerServerType: "cx43"})

	err := p.checkHetznerUpdateISO(t.Context(), "test-cluster")
	require.ErrorIs(t, err, errHetznerDefaultISOTooOld)
	require.ErrorContains(t, err, v1alpha1.DefaultHetznerTalosVersion)
	require.ErrorContains(t, err, target)
}

func TestUpdateAddsTalosNodes(t *testing.T) {
	t.Parallel()

	oldSpec := &v1alpha1.ClusterSpec{}
	oldSpec.ControlPlanes, oldSpec.Workers = 1, 2

	tests := []struct {
		name    string
		workers int32
		rolling bool
		want    bool
	}{
		{name: "scale up", workers: 3, want: true},
		{name: "replace", workers: 2, rolling: true, want: true},
		{name: "scale down", workers: 1},
		{name: "no change", workers: 2},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			newSpec := &v1alpha1.ClusterSpec{}
			newSpec.ControlPlanes, newSpec.Workers = 1, test.workers
			result := &clusterupdate.UpdateResult{}
			if test.rolling {
				result.RollingRecreate = []clusterupdate.Change{{Field: workerServerTypeField}}
			}

			require.Equal(t, test.want, updateAddsTalosNodes(oldSpec, newSpec, result))
		})
	}
}
