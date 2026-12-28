package talosprovisioner_test

import (
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/clusterupdate"
	talosprovisioner "github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/talos"
	"github.com/stretchr/testify/require"
)

func TestCheckHetznerUpdateISORejectsOlderDefaultWithoutSnapshot(t *testing.T) {
	t.Parallel()

	const target = "v99.0.0"

	p := talosprovisioner.NewProvisioner(nil, nil).
		WithTalosOptions(v1alpha1.OptionsTalos{ISO: v1alpha1.DefaultTalosISO, Version: target}).
		WithHetznerOptions(v1alpha1.OptionsHetzner{WorkerServerType: "cx43"})

	err := p.CheckHetznerUpdateISOForTest(t.Context(), "test-cluster")
	require.ErrorIs(t, err, talosprovisioner.ErrHetznerDefaultISOTooOldForTest)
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
				result.RollingRecreate = []clusterupdate.Change{
					{Field: "provider.hetzner.workerServerType"},
				}
			}

			require.Equal(t, test.want,
				talosprovisioner.UpdateAddsTalosNodesForTest(oldSpec, newSpec, result))
		})
	}
}
