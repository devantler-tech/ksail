package controller

import (
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/clusterupdate"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCompareLiveProjectsOnlyMeasuredFields(t *testing.T) {
	t.Parallel()

	cluster := &v1alpha1.Cluster{}
	spec := &cluster.Spec.Cluster
	spec.Distribution = v1alpha1.DistributionTalos
	spec.Talos.Version = " v1.14.6 "
	spec.KubernetesVersion = "1.34.0"
	spec.CNI = v1alpha1.CNICalico
	spec.Workers = 2
	nodes := &clusterupdate.NodeObservation{ControlPlanes: 1, TalosVersion: "1.14.6"}
	original := cluster.DeepCopy()

	result := compareLive(cluster, nodes)
	require.Len(t, result.changes, 1)
	assert.Equal(t, workerField, result.changes[0].Field)
	assert.Equal(t, "2", result.changes[0].NewValue)
	assert.Equal(t, "0", result.changes[0].OldValue)
	assert.NotContains(t, result.fields, "cluster.kubernetesVersion")
	assert.Empty(t, result.unknown)
	assert.Equal(t, original, cluster)

	spec.Autoscaler.Node.Enabled = v1alpha1.NodeAutoscalerEnabledEnabled
	nodes.TalosVersion = ""
	result = compareLive(cluster, nodes)
	assert.Empty(t, result.changes)
	assert.NotContains(t, result.fields, workerField)
	assert.Equal(t, []string{"cluster.talos.version"}, result.unknown)
}

func TestNoFallbackForUnobservedServerTypes(t *testing.T) {
	t.Parallel()

	cluster := &v1alpha1.Cluster{}
	cluster.Spec.Cluster.Provider = v1alpha1.ProviderHetzner
	cluster.Spec.Cluster.Distribution = v1alpha1.DistributionTalos
	cluster.Spec.Provider.Hetzner.ControlPlaneServerType = "cx33"

	result := compareLive(cluster, &clusterupdate.NodeObservation{ControlPlanes: 1})
	assert.Empty(t, result.changes)
	assert.Equal(t, []string{"provider.hetzner.controlPlaneServerType"}, result.unknown)
}

func TestAnnotationComparisonNormalizesDefaults(t *testing.T) {
	t.Parallel()

	old := v1alpha1.ClusterSpec{
		Distribution:       v1alpha1.DistributionVanilla,
		Provider:           v1alpha1.ProviderDocker,
		ControlPlanes:      1,
		CNI:                v1alpha1.CNIDefault,
		DistributionConfig: v1alpha1.ExpectedDistributionConfigName(v1alpha1.DistributionVanilla),
	}
	want := v1alpha1.ClusterSpec{ExperimentalLiveDrift: true}

	applied, err := comparableSpec(old)
	require.NoError(t, err)
	requested, err := comparableSpec(want)
	require.NoError(t, err)
	assert.Equal(t, applied, requested)

	want.KubernetesVersion = "v1.35.0"
	requested, err = comparableSpec(want)
	require.NoError(t, err)
	assert.NotEqual(t, applied, requested)

	old = v1alpha1.ClusterSpec{
		Distribution: v1alpha1.DistributionEKS,
		Provider:     v1alpha1.ProviderAWS,
	}
	want = v1alpha1.ClusterSpec{Distribution: v1alpha1.DistributionEKS}
	applied, err = comparableSpec(old)
	require.NoError(t, err)
	requested, err = comparableSpec(want)
	require.NoError(t, err)
	assert.Equal(t, applied, requested)
}
