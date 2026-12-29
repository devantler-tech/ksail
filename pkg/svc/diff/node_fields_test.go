package diff_test

import (
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/devantler-tech/ksail/v7/pkg/svc/diff"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/clusterupdate"
	"github.com/stretchr/testify/require"
)

// talosSpec describes a Talos cluster with pinned versions.
func talosSpec(controlPlanes, workers int32, talos, kubernetes string) *v1alpha1.ClusterSpec {
	spec := clusterupdate.DefaultCurrentSpec(
		v1alpha1.DistributionTalos, v1alpha1.ProviderDocker,
	)
	spec.ControlPlanes = controlPlanes
	spec.Workers = workers
	spec.Talos.Version = talos
	spec.KubernetesVersion = kubernetes

	return spec
}

// unreadNodes compares the desired spec with a cluster whose nodes have not been read.
func unreadNodes(
	engine *diff.Engine,
	desired *v1alpha1.ClusterSpec,
) *clusterupdate.UpdateResult {
	unread := clusterupdate.DefaultCurrentSpec(
		v1alpha1.DistributionTalos, v1alpha1.ProviderDocker,
	)
	result := engine.ComputeDiff(unread, desired, nil, nil)
	engine.MarkNodeFieldsUnknown(result)

	return result
}

func TestEngine_NodeFieldsAreUnknownUntilTheyAreRead(t *testing.T) {
	t.Parallel()

	engine := diff.NewEngine(v1alpha1.DistributionTalos, v1alpha1.ProviderDocker)
	result := unreadNodes(engine, talosSpec(1, 2, "v1.14.9", "v1.37.4"))

	require.Zero(t, result.TotalChanges())
	require.Len(t, result.UnknownBaseline, 4)

	for _, change := range result.UnknownBaseline {
		require.Equal(t, clusterupdate.UnknownBaselineValue, change.OldValue, change.Field)
	}
}

func TestEngine_CompareNodeFields(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		name    string
		live    *v1alpha1.ClusterSpec
		desired *v1alpha1.ClusterSpec
		want    map[string]string
		unknown []string
	}{
		{
			name:    "a healthy cluster has no drift",
			live:    talosSpec(1, 2, "v1.14.9", "1.37.4"),
			desired: talosSpec(1, 2, "v1.14.9", "v1.37.4"),
		},
		{
			name:    "a missing worker is reported with the real number",
			live:    talosSpec(1, 1, "", ""),
			desired: talosSpec(1, 2, "", ""),
			want:    map[string]string{"cluster.workers": "1"},
		},
		{
			name:    "workers that nobody asked for are reported",
			live:    talosSpec(1, 2, "", ""),
			desired: talosSpec(1, 0, "", ""),
			want:    map[string]string{"cluster.workers": "2"},
		},
		{
			name:    "another version is reported",
			live:    talosSpec(1, 0, "v1.14.8", "1.37.4"),
			desired: talosSpec(1, 0, "v1.14.9", "v1.37.4"),
			want:    map[string]string{"cluster.talos.version": "v1.14.8"},
		},
		{
			name:    "a version that could not be read stays unknown",
			live:    talosSpec(1, 0, "", "1.37.4"),
			desired: talosSpec(1, 0, "v1.14.9", "v1.37.4"),
			unknown: []string{"cluster.talos.version"},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			engine := diff.NewEngine(v1alpha1.DistributionTalos, v1alpha1.ProviderDocker)
			result := unreadNodes(engine, test.desired)
			engine.CompareNodeFields(test.live, test.desired, result)

			require.Len(t, result.InPlaceChanges, len(test.want))

			for _, change := range result.InPlaceChanges {
				require.Equal(t, test.want[change.Field], change.OldValue, change.Field)
			}

			unknown := make([]string, 0, len(result.UnknownBaseline))
			for _, change := range result.UnknownBaseline {
				unknown = append(unknown, change.Field)
			}

			require.ElementsMatch(t, test.unknown, unknown)
		})
	}
}

func TestEngine_NodeFieldsOfOtherDistributionsStay(t *testing.T) {
	t.Parallel()

	engine := diff.NewEngine(v1alpha1.DistributionVanilla, v1alpha1.ProviderDocker)
	change := clusterupdate.Change{Field: "cluster.workers", OldValue: "1", NewValue: "2"}
	result := &clusterupdate.UpdateResult{InPlaceChanges: []clusterupdate.Change{change}}

	engine.MarkNodeFieldsUnknown(result)
	engine.CompareNodeFields(&v1alpha1.ClusterSpec{}, &v1alpha1.ClusterSpec{}, result)

	require.Equal(t, []clusterupdate.Change{change}, result.InPlaceChanges)
	require.Empty(t, result.UnknownBaseline)
}
